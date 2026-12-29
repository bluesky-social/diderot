package events

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// SourcesWithEvents returns which of sources hold at least one event that
// is not deleted.
func SourcesWithEvents(ctx context.Context, pool *pgxpool.Pool, sources []string) (map[string]bool, error) {
	rows, err := pool.Query(ctx, `SELECT s FROM unnest($1::text[]) AS s
		WHERE EXISTS (SELECT 1 FROM events e WHERE e.source = s AND NOT e.deleted)`, sources)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[string]bool{}
	for rows.Next() {
		var source string
		if err := rows.Scan(&source); err != nil {
			return nil, err
		}
		held[source] = true
	}
	return held, rows.Err()
}
