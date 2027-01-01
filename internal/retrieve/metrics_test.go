package retrieve

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/bluesky-social/diderot/internal/events"
)

func TestRetrieveMetricsDuplicateRegistrationAndFTSBackfill(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testDBURL(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `TRUNCATE events RESTART IDENTITY CASCADE`)
	require.NoError(t, err)

	sink := events.NewDBSink(pool, nil)
	_, err = sink.Upsert(ctx, events.Event{
		Source:     "slack",
		ExternalID: "C1:1700000001.000100",
		OccurredAt: time.Now().UTC(),
		Scope:      events.ScopePublic,
		Title:      "metrics test",
		Body:       "Hybrid retrieval FTS backfill metrics verification event.",
	})
	require.NoError(t, err)
	// Force search_tsv NULL so RunFTSBackfill populates it.
	_, err = pool.Exec(ctx, `UPDATE event_chunks SET search_tsv = NULL`)
	require.NoError(t, err)

	reg := prometheus.NewRegistry()
	m1 := NewMetrics(reg)
	m2 := NewMetrics(reg) // idempotent duplicate registration

	runCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	require.NoError(t, RunFTSBackfill(runCtx, pool, nil, m1))

	require.Equal(t, float64(0), testutil.ToFloat64(m2.ftsPending))
	require.GreaterOrEqual(t, testutil.ToFloat64(m2.ftsPopulated), float64(1))
	require.GreaterOrEqual(t, testutil.ToFloat64(m2.ftsBatches.WithLabelValues("ok")), float64(1))
	require.GreaterOrEqual(t, testutil.CollectAndCount(m2.ftsBatchDuration), 1)

	// Verify retrieve observation helpers record bounded stage/outcome series.
	m2.observeRetrieve("ok", 40*time.Millisecond, 10*time.Millisecond, 12*time.Millisecond, 8*time.Millisecond, 5*time.Millisecond, "ok", 20, 15, 10)
	require.Equal(t, float64(1), testutil.ToFloat64(m1.requests.WithLabelValues("ok")))
	require.Equal(t, float64(1), testutil.ToFloat64(m1.lexicalOutcomes.WithLabelValues("ok")))
	require.Equal(t, float64(20), testutil.ToFloat64(m1.candidates.WithLabelValues("dense")))
	require.Equal(t, float64(15), testutil.ToFloat64(m1.candidates.WithLabelValues("lexical")))
	require.Equal(t, float64(10), testutil.ToFloat64(m1.candidates.WithLabelValues("fused")))
}
