package retrieve

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	ftsBackfillBatchSize          = 200
	ftsBackfillIdlePoll           = 30 * time.Second
	ftsBackfillErrDelay           = 5 * time.Second
	ftsBackfillPendingRefreshStep = 10
)

// RunFTSBackfill populates event_chunks.search_tsv for existing chunks left
// NULL when the column was added online. Runs on the leader in bounded
// event-locked batches (locking events in ascending id order before updating
// child event_chunks rows so it never deadlocks against live ingest or
// attachment workers). Returns nil when ctx is cancelled.
func RunFTSBackfill(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger, metrics *Metrics) error {
	if logger == nil {
		logger = slog.Default()
	}
	refreshPending := func() {
		if metrics == nil {
			return
		}
		var pending int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM event_chunks WHERE search_tsv IS NULL`).Scan(&pending); err == nil {
			metrics.setFTSPending(pending)
		}
	}
	refreshPending()

	var total int64
	batchesSinceRefresh := 0
	for {
		start := time.Now()
		n, err := backfillFTSBatch(ctx, pool, ftsBackfillBatchSize)
		dur := time.Since(start)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			metrics.observeFTSBatch("error", 0, dur)
			logger.Warn("fts backfill batch failed", "err", err)
			if !sleepCtx(ctx, ftsBackfillErrDelay) {
				return nil
			}
			continue
		}
		if n > 0 {
			metrics.observeFTSBatch("ok", n, dur)
			total += n
			batchesSinceRefresh++
			if batchesSinceRefresh >= ftsBackfillPendingRefreshStep {
				refreshPending()
				batchesSinceRefresh = 0
			}
			if total%10000 < n {
				logger.Info("fts backfill progress", "chunks_populated", total)
			}
			continue
		}
		metrics.setFTSPending(0)
		batchesSinceRefresh = 0
		if total > 0 {
			logger.Info("fts backfill caught up", "chunks_populated", total)
			total = 0
		}
		if !sleepCtx(ctx, ftsBackfillIdlePoll) {
			return nil
		}
		refreshPending()
	}
}

// backfillFTSBatch fills search_tsv for up to batchSize pending events in one
// transaction, locking parent events in ascending id order first.
func backfillFTSBatch(ctx context.Context, pool *pgxpool.Pool, batchSize int) (int64, error) {
	rows, err := pool.Query(ctx, `
		SELECT DISTINCT event_id
		  FROM (
			SELECT event_id
			  FROM event_chunks
			 WHERE search_tsv IS NULL
			 ORDER BY id
			 LIMIT $1
		  ) pending
	`, batchSize*3)
	if err != nil {
		return 0, fmt.Errorf("fts backfill select pending: %w", err)
	}
	var eventIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("fts backfill scan: %w", err)
		}
		eventIDs = append(eventIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if len(eventIDs) == 0 {
		return 0, nil
	}
	sort.Slice(eventIDs, func(i, j int) bool { return eventIDs[i] < eventIDs[j] })
	if len(eventIDs) > batchSize {
		eventIDs = eventIDs[:batchSize]
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("fts backfill begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock parent event rows in ascending id order first, then lock the
	// target event_chunks rows in ascending id order so concurrent embedder
	// chunk commits (which lock event_chunks ORDER BY id) never deadlock.
	if _, err := tx.Exec(ctx, `
		SELECT id FROM events WHERE id = ANY($1) ORDER BY id FOR UPDATE
	`, eventIDs); err != nil {
		return 0, fmt.Errorf("fts backfill lock events: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		SELECT id FROM event_chunks
		 WHERE event_id = ANY($1) AND search_tsv IS NULL
		 ORDER BY id FOR UPDATE
	`, eventIDs); err != nil {
		return 0, fmt.Errorf("fts backfill lock chunks: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE event_chunks c
		   SET search_tsv = diderot_chunk_tsv(e.title, c.context_prefix, c.content)
		  FROM events e
		 WHERE e.id = c.event_id
		   AND c.event_id = ANY($1)
		   AND c.search_tsv IS NULL
	`, eventIDs)
	if err != nil {
		return 0, fmt.Errorf("fts backfill update: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("fts backfill commit: %w", err)
	}
	return tag.RowsAffected(), nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
