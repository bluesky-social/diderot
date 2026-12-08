package events

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestSourcesWithEventsSkipsEmptyAndDeletedSources(t *testing.T) {
	ctx := context.Background()
	pool := setupPool(t)
	sink := NewDBSink(pool, prometheus.NewRegistry())
	for _, source := range []string{"held_live", "held_gone"} {
		_, err := sink.Upsert(ctx, Event{
			Source: source, ExternalID: "e1", Scope: ScopeInternal, Body: "text", OccurredAt: time.Now(),
		})
		require.NoError(t, err)
	}
	_, err := sink.Delete(ctx, "held_gone", "e1")
	require.NoError(t, err)

	held, err := SourcesWithEvents(ctx, pool, []string{"held_live", "held_gone", "held_none"})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"held_live": true}, held)
}
