package retrieve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bluesky-social/diderot/internal/events"
)

func TestBuildLexicalPlan(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		question       string
		wantIDs        bool
		wantPrimarySub string
		wantFallback   bool
		wantEmpty      bool
	}{
		{
			name:           "linear_key",
			question:       "PLA-1337",
			wantIDs:        true,
			wantPrimarySub: "('pla' <-> '1337')",
		},
		{
			name:           "conversational_with_linear_key",
			question:       "why did PLA-1337 fail during rolling restart?",
			wantIDs:        true,
			wantPrimarySub: "('pla' <-> '1337')",
		},
		{
			name:           "env_var_upper_snake",
			question:       "DIDEROT_AUTH_MODE",
			wantIDs:        true,
			wantPrimarySub: "('diderot' <-> 'auth' <-> 'mode')",
		},
		{
			name:           "camel_case_symbol",
			question:       "handleExpandChunk",
			wantIDs:        true,
			wantPrimarySub: "'handleexpandchunk'",
		},
		{
			name:           "short_acronyms_are_prose",
			question:       "how web OIDC login verifies HTTP tokens",
			wantIDs:        false,
			wantPrimarySub: "'oidc'",
			wantFallback:   true,
		},
		{
			name:           "quoted_phrase",
			question:       `find "advisory lock" timeout`,
			wantIDs:        true,
			wantPrimarySub: "('advisory' <-> 'lock')",
		},
		{
			name:      "only_stopwords",
			question:  "the and or of in",
			wantEmpty: true,
		},
		{
			name:      "punctuation_only",
			question:  "!!! ??? --- ''' () & | !",
			wantEmpty: true,
		},
		{
			name:           "adversarial_tsquery_chars",
			question:       "foo' & !bar | (baz:1A*)",
			wantIDs:        true,
			wantPrimarySub: "'baz'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := buildLexicalPlan(tc.question)
			if tc.wantEmpty {
				if p.primaryTSQuery != "" {
					t.Fatalf("got primaryTSQuery=%q, want empty", p.primaryTSQuery)
				}
				return
			}
			if p.hasIdentifiers != tc.wantIDs {
				t.Fatalf("hasIdentifiers=%v, want %v (plan=%+v)", p.hasIdentifiers, tc.wantIDs, p)
			}
			if tc.wantPrimarySub != "" && !strings.Contains(p.primaryTSQuery, tc.wantPrimarySub) {
				t.Fatalf("primaryTSQuery=%q does not contain %q", p.primaryTSQuery, tc.wantPrimarySub)
			}
			if tc.wantFallback && p.fallbackTSQuery == "" {
				t.Fatalf("expected non-empty fallbackTSQuery (plan=%+v)", p)
			}
		})
	}
}

func TestRetrieveAdversarialQuestionsNeverErrorInPostgres(t *testing.T) {
	pool, store, emb := setupWorld(t)
	r := NewRetriever(pool, emb, store, nil)
	ctx := context.Background()

	seedEvent(t, pool, store, emb, events.Event{
		Source: "slack", ExternalID: "C0ADV1:1.0", OccurredAt: time.Now(),
		Body: "Normal message with SQLSTATE 40P01 and PLA-1337.", Scope: events.ScopePublic,
		Raw: json.RawMessage(`{}`),
	})

	adversarial := []string{
		"the and or",
		"!!! ??? ---",
		`foo' & !bar | (baz\qux)`,
		`"unclosed quote with PLA-1337`,
		`"""empty"""`,
		`a:b:c:*<->!()`,
	}
	for _, q := range adversarial {
		if _, err := r.Retrieve(ctx, Request{
			Question: q,
			Filters:  Filters{AllowedScopes: []string{events.ScopePublic}},
		}); err != nil {
			t.Fatalf("adversarial question %q errored: %v", q, err)
		}
	}
}

func TestRetrieveChannelsACLAndSourceInference(t *testing.T) {
	pool, store, emb := setupWorld(t)
	r := NewRetriever(pool, emb, store, nil)
	ctx := context.Background()

	for _, ch := range []struct {
		id, name string
		priv     bool
	}{
		{"C0PUBCH1", "eng-infra", false},
		{"C0PUBCH2", "general", false},
		{"G0PRIV01", "secret-legal", true},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO slack_channel_info (channel_id, name, is_private) VALUES ($1, $2, $3)`,
			ch.id, ch.name, ch.priv); err != nil {
			t.Fatal(err)
		}
	}

	seedSlack := func(chID, ext, body string) int64 {
		id := seedEvent(t, pool, store, emb, events.Event{
			Source: "slack", ExternalID: ext, OccurredAt: time.Now(),
			Body: body, Scope: events.ScopeChannel(chID), Raw: json.RawMessage(`{}`),
		})
		if _, err := pool.Exec(ctx, `
			INSERT INTO slack_message_details (event_id, channel_id, thread_ts, is_edit, occurred_at)
			VALUES ($1, $2, NULL, false, now())`, id, chID); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Seed 8 messages in #eng-infra to verify default top_k=20 (not EachSourceDefault=5).
	for i := 0; i < 8; i++ {
		seedSlack("C0PUBCH1", fmt.Sprintf("C0PUBCH1:17000000%02d.000100", i),
			fmt.Sprintf("Qdrant shard configuration note %d in eng-infra", i))
	}
	otherID := seedSlack("C0PUBCH2", "C0PUBCH2:1700000001.000100", "Qdrant shard note in general")
	secretID := seedSlack("G0PRIV01", "G0PRIV01:1700000001.000100", "Qdrant shard secret legal note")
	_ = otherID
	_ = secretID

	// Caller can read C0PUBCH1 and C0PUBCH2, NOT G0PRIV01.
	callerScopes := []string{events.ScopePublic, events.ScopeChannel("C0PUBCH1"), events.ScopeChannel("C0PUBCH2")}

	res, err := r.Retrieve(ctx, Request{
		Question: "Qdrant shard",
		Filters: Filters{
			Channels:      []string{"#eng-infra"},
			AllowedScopes: callerScopes,
		},
	})
	if err != nil {
		t.Fatalf("retrieve #eng-infra: %v", err)
	}
	if len(res.Hits) != 8 {
		t.Fatalf("got %d hits from #eng-infra, want all 8 (single-source inference should not cap at EachSourceDefault=5)", len(res.Hits))
	}
	for _, h := range res.Hits {
		if h.ChannelName != "eng-infra" {
			t.Fatalf("channel leak: got hit from channel %q", h.ChannelName)
		}
	}

	// Archive URL form works too.
	resURL, err := r.Retrieve(ctx, Request{
		Question: "Qdrant shard",
		Filters: Filters{
			Channels:      []string{"https://example.slack.com/archives/C0PUBCH2/p1700000001000100"},
			AllowedScopes: callerScopes,
		},
	})
	if err != nil {
		t.Fatalf("retrieve archive URL: %v", err)
	}
	if len(resURL.Hits) != 1 || resURL.Hits[0].EventID != otherID {
		t.Fatalf("archive URL hits = %+v, want only %d", resURL.Hits, otherID)
	}

	// Hidden private channel fails identically to an unknown channel.
	for _, bad := range []string{"secret-legal", "#secret-legal", "G0PRIV01", "does-not-exist"} {
		_, err := r.Retrieve(ctx, Request{
			Question: "Qdrant shard",
			Filters: Filters{
				Channels:      []string{bad},
				AllowedScopes: callerScopes,
			},
		})
		if !errors.Is(err, ErrListChannelNotFound) {
			t.Fatalf("channel %q: err=%v, want ErrListChannelNotFound", bad, err)
		}
	}

	// Explicit disjoint source filter (notion + Slack channel) returns empty cleanly.
	resEmpty, err := r.Retrieve(ctx, Request{
		Question: "Qdrant shard",
		Filters: Filters{
			Sources:       []string{"notion"},
			Channels:      []string{"#eng-infra"},
			AllowedScopes: callerScopes,
		},
	})
	if err != nil {
		t.Fatalf("disjoint source+channel: %v", err)
	}
	if len(resEmpty.Hits) != 0 {
		t.Fatalf("disjoint source+channel returned %d hits, want 0", len(resEmpty.Hits))
	}
}

func TestFTSBackfillDrainsNullRows(t *testing.T) {
	pool, store, emb := setupWorld(t)
	ctx := context.Background()
	sink := events.NewDBSink(pool, nil)

	res, err := sink.Upsert(ctx, events.Event{
		Source: "linear", ExternalID: "lin-bf-1", OccurredAt: time.Now(),
		Title: "PLAT-5555 Backfill target", Body: "Unique token ZYXW-9876 inside legacy chunk.",
		Scope: events.ScopePublic, Raw: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate pre-migration row with search_tsv = NULL (bypassing trigger via direct update on search_tsv).
	if _, err := pool.Exec(ctx, `UPDATE event_chunks SET search_tsv = NULL WHERE event_id = $1`, res.EventID); err != nil {
		t.Fatal(err)
	}

	n, err := backfillFTSBatch(ctx, pool, 50)
	if err != nil {
		t.Fatalf("backfillFTSBatch: %v", err)
	}
	if n != 1 {
		t.Fatalf("backfillFTSBatch affected %d rows, want 1", n)
	}

	r := NewRetriever(pool, emb, store, nil)
	got, err := r.Retrieve(ctx, Request{
		Question: "ZYXW-9876",
		Filters:  Filters{AllowedScopes: []string{events.ScopePublic}},
	})
	if err != nil {
		t.Fatalf("retrieve after backfill: %v", err)
	}
	if len(got.Hits) != 1 || got.Hits[0].EventID != res.EventID {
		t.Fatalf("hits after backfill = %+v, want event %d", got.Hits, res.EventID)
	}
}

func TestLexicalQueryUsesGINIndexUnderGenericPlan(t *testing.T) {
	pool, _, _ := setupWorld(t)
	ctx := context.Background()

	// Seed 10,000 events + chunks so Postgres prefers the GIN index over Seq Scan.
	if _, err := pool.Exec(ctx, `
		WITH ins AS (
			INSERT INTO events (source, external_id, occurred_at, body, raw, scope)
			SELECT 'slack', 'C0GIN:' || i, now(), 'ordinary chatter message number ' || i, '{}'::jsonb, 'public'
			  FROM generate_series(1, 10000) AS i
			RETURNING id, body, occurred_at
		)
		INSERT INTO event_chunks (event_id, chunk_idx, content, occurred_at, search_tsv)
		SELECT id, 0, body, occurred_at, diderot_chunk_tsv('', '', body) FROM ins;
		ANALYZE events;
		ANALYZE event_chunks;
	`); err != nil {
		t.Fatal(err)
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Prepare(ctx, "fts_gin_plan", `
		SELECT c.id, c.event_id, e.source
		  FROM event_chunks c
		  JOIN events e ON e.id = c.event_id
		 WHERE c.search_tsv IS NOT NULL
		   AND c.search_tsv @@ to_tsquery('english', $1)
		   AND e.deleted = false
		   AND e.scope = ANY($2)
		 LIMIT 100
	`); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Conn().Deallocate(ctx, "fts_gin_plan") }()

	var planJSON string
	if err := tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) EXECUTE fts_gin_plan('''pla'' <-> ''1337''', ARRAY['public'])`).Scan(&planJSON); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(planJSON, "idx_event_chunks_search_tsv") {
		t.Fatalf("lexical query did not use idx_event_chunks_search_tsv under generic plan:\n%s", planJSON)
	}
}
