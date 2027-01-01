package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/bluesky-social/diderot/internal/events"
	"github.com/bluesky-social/diderot/internal/settings"
	"github.com/bluesky-social/diderot/internal/source"
	"github.com/bluesky-social/diderot/internal/testdb"
)

func TestConnectorValidate(t *testing.T) {
	t.Parallel()
	c := Connector{}

	vals := settings.Values{
		FieldRepos:          []string{"Bluesky-Social/Diderot/", "bluesky-social/diderot", "  "},
		FieldExcludeAuthors: []string{"@CodeRabbitAI", "coderabbitai"},
		FieldSyncInterval:   "5m",
		FieldLookbackDays:   90,
	}
	require.NoError(t, c.Validate(vals))
	require.Equal(t, []string{"bluesky-social/diderot"}, vals[FieldRepos])
	require.Equal(t, []string{"coderabbitai"}, vals[FieldExcludeAuthors])

	bad := settings.Values{
		FieldRepos:        []string{"not-a-repo"},
		FieldSyncInterval: "10s",
		FieldLookbackDays: 0,
	}
	err := c.Validate(bad)
	var fieldErrs settings.FieldErrors
	require.ErrorAs(t, err, &fieldErrs)
	require.Contains(t, fieldErrs, FieldRepos)
	require.Contains(t, fieldErrs, FieldSyncInterval)
	require.Contains(t, fieldErrs, FieldLookbackDays)
}

func TestRenderBotFilteringAndStructure(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	opts := filterOptions{ExcludeBots: true, ExcludeAuthors: []string{"noisy-ci"}}

	// Bot-authored PR is skipped.
	_, ok := RenderPullRequest("org/repo", false, PullRequest{
		Number: 1, Title: "Bump foo", Author: &Actor{TypeName: "Bot", Login: "dependabot[bot]"},
		UpdatedAt: now,
	}, opts)
	require.False(t, ok)

	// Human PR keeps human review comments and drops bot comments.
	ev, ok := RenderPullRequest("org/repo", true, PullRequest{
		Number: 68, Title: "Add hybrid retrieval", URL: "https://github.com/org/repo/pull/68",
		State: "MERGED", CreatedAt: now.Add(-time.Hour), UpdatedAt: now, MergedAt: &now,
		Author:   &Actor{TypeName: "User", Login: "Alice", Name: "Alice Dev", Email: "alice@example.com"},
		MergedBy: &Actor{Login: "bob"},
		Labels:   []string{"retrieval"},
		Files:    []FileChange{{Path: "internal/retrieve/lexical.go", Additions: 100, Deletions: 5}},
		Body:     "Adds Postgres tsvector + RRF fusion.",
		Reviews: []Review{
			{
				Author: &Actor{TypeName: "User", Login: "bob"}, State: "APPROVED", Body: "Looks great!", SubmittedAt: now,
				Comments: []Comment{
					{Author: &Actor{TypeName: "User", Login: "bob"}, Path: "internal/retrieve/lexical.go", Body: "Nice pairwise fallback.", CreatedAt: now},
				},
			},
			{
				Author: &Actor{TypeName: "Bot", Login: "github-actions[bot]"}, State: "COMMENTED", Body: "Coverage 88%", SubmittedAt: now,
			},
			{
				Author: &Actor{TypeName: "User", Login: "alice"}, State: "PENDING", Body: "Private unsubmitted draft note", SubmittedAt: time.Time{},
				Comments: []Comment{{Author: &Actor{TypeName: "User", Login: "alice"}, Path: "a.go", Body: "Draft inline comment"}},
			},
		},
		Comments: []Comment{
			{Author: &Actor{TypeName: "User", Login: "noisy-ci"}, Body: "Preview deployed", CreatedAt: now},
			{Author: &Actor{TypeName: "User", Login: "carol"}, Body: "Verified latency < 5ms.", CreatedAt: now},
		},
	}, opts)
	require.True(t, ok)
	require.Equal(t, "github", ev.Source)
	require.Equal(t, "org/repo/pull/68", ev.ExternalID)
	require.Equal(t, events.ScopeInternal, ev.Scope)
	require.Equal(t, "alice@example.com", ev.ActorCanonical)
	require.Equal(t, "alice", ev.ActorID)
	require.Contains(t, ev.Body, "## Description")
	require.Contains(t, ev.Body, "## Reviews & Comments")
	require.Contains(t, ev.Body, "Nice pairwise fallback.")
	require.Contains(t, ev.Body, "Verified latency < 5ms.")
	require.NotContains(t, ev.Body, "Coverage 88%")
	require.NotContains(t, ev.Body, "Preview deployed")
	require.NotContains(t, ev.Body, "Private unsubmitted draft note")
	require.NotContains(t, ev.Body, "Draft inline comment")
}

type fakeGitHubServer struct {
	mu               sync.Mutex
	isPrivate        bool
	hasDiscussions   bool
	prCalls          int
	issueCalls       int
	discussionCalls  int
	now              time.Time
}

func (f *fakeGitHubServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer ghp_test_token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/rate_limit" {
		_, _ = w.Write([]byte(`{"resources":{"graphql":{"remaining":4999,"limit":5000}}}`))
		return
	}
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	f.mu.Lock()
	isPrivate := f.isPrivate
	hasDisc := f.hasDiscussions
	now := f.now
	f.mu.Unlock()

	switch {
	case strings.Contains(req.Query, "hasDiscussionsEnabled"):
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"nameWithOwner":         "bluesky-social/diderot",
					"isPrivate":             isPrivate,
					"hasDiscussionsEnabled": hasDisc,
					"url":                   "https://github.com/bluesky-social/diderot",
				},
			},
		})
	case strings.Contains(req.Query, "pullRequests(first: 1)"):
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequests": map[string]any{"nodes": []any{}},
					"issues":       map[string]any{"nodes": []any{}},
					"discussions":  map[string]any{"nodes": []any{}},
				},
			},
		})
	case strings.Contains(req.Query, "issue(number: $number)"):
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"issue": map[string]any{
						"comments": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes": []map[string]any{
								{"body": "Comment #51 paged from page 2!", "createdAt": now.Add(-15 * time.Minute), "author": map[string]any{"__typename": "User", "login": "carol"}},
							},
						},
					},
				},
			},
		})
	case strings.Contains(req.Query, "pullRequests("):
		f.mu.Lock()
		f.prCalls++
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequests": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"nodes": []map[string]any{
							{
								"number": 68, "title": "Hybrid retrieval", "body": "Adds RRF fusion.",
								"url": "https://github.com/bluesky-social/diderot/pull/68", "state": "MERGED",
								"createdAt": now.Add(-2 * time.Hour), "updatedAt": now.Add(-time.Hour), "mergedAt": now.Add(-time.Hour),
								"author":   map[string]any{"__typename": "User", "login": "sarah", "name": "Sarah"},
								"mergedBy": map[string]any{"login": "sarah"},
								"labels":   map[string]any{"nodes": []map[string]any{{"name": "retrieval"}}},
								"files":    map[string]any{"totalCount": 1, "nodes": []map[string]any{{"path": "internal/retrieve/lexical.go", "additions": 200, "deletions": 0}}},
								"comments": map[string]any{"nodes": []any{}},
								"reviews":  map[string]any{"nodes": []any{}},
							},
							{
								"number": 69, "title": "Bump deps", "body": "Automated bump",
								"url": "https://github.com/bluesky-social/diderot/pull/69", "state": "MERGED",
								"createdAt": now.Add(-2 * time.Hour), "updatedAt": now.Add(-time.Hour),
								"author":   map[string]any{"__typename": "Bot", "login": "renovate[bot]"},
								"labels":   map[string]any{"nodes": []any{}},
								"files":    map[string]any{"totalCount": 0, "nodes": []any{}},
								"comments": map[string]any{"nodes": []any{}},
								"reviews":  map[string]any{"nodes": []any{}},
							},
						},
					},
				},
			},
		})
	case strings.Contains(req.Query, "issues("):
		f.mu.Lock()
		f.issueCalls++
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"issues": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"nodes": []map[string]any{
							{
								"number": 42, "title": "Support channel filtering", "body": "Allow channels on retrieve.",
								"url": "https://github.com/bluesky-social/diderot/issues/42", "state": "CLOSED",
								"createdAt": now.Add(-3 * time.Hour), "updatedAt": now.Add(-30 * time.Minute),
								"author":    map[string]any{"__typename": "User", "login": "alice"},
								"assignees": map[string]any{"nodes": []map[string]any{{"login": "sarah"}}},
								"labels":    map[string]any{"nodes": []map[string]any{{"name": "enhancement"}}},
								"comments": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c50"},
									"nodes":    []map[string]any{{"body": "Shipped in PR #68!", "createdAt": now.Add(-30 * time.Minute), "author": map[string]any{"__typename": "User", "login": "sarah"}}},
								},
							},
						},
					},
				},
			},
		})
	case strings.Contains(req.Query, "discussions("):
		f.mu.Lock()
		f.discussionCalls++
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"discussions": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"nodes": []map[string]any{
							{
								"number": 7, "title": "Hybrid vs dense only", "body": "Let's compare RRF strategies.",
								"url": "https://github.com/bluesky-social/diderot/discussions/7",
								"createdAt": now.Add(-4 * time.Hour), "updatedAt": now.Add(-20 * time.Minute),
								"category": map[string]any{"name": "Architecture"},
								"author":   map[string]any{"__typename": "User", "login": "bob"},
								"answer":   map[string]any{"body": "Postgres tsvector + Qdrant RRF wins.", "createdAt": now.Add(-20 * time.Minute), "author": map[string]any{"__typename": "User", "login": "sarah"}},
								"comments": map[string]any{"nodes": []any{}},
							},
						},
					},
				},
			},
		})
	default:
		http.Error(w, "unexpected query", http.StatusBadRequest)
	}
}

func TestSyncPassEndToEnd(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.URL(t, "connector_github"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `TRUNCATE events, source_state RESTART IDENTITY CASCADE`)
	require.NoError(t, err)

	fake := &fakeGitHubServer{isPrivate: false, hasDiscussions: true, now: time.Now().UTC()}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	sink := events.NewDBSink(pool, prometheus.NewRegistry())
	deps := (source.Deps{Pool: pool, Sink: sink}).For(ConnectorName)
	c := Connector{HTTP: srv.Client(), BaseURL: srv.URL}

	// 1. Pre-flight Test passes against fake GitHub.
	resolved := settings.NewResolved(ConnectorName, settings.Values{
		FieldRepos:              []string{"bluesky-social/diderot"},
		FieldIncludeDiscussions: true,
		FieldExcludeBots:        true,
		FieldSyncInterval:       "5m",
		FieldLookbackDays:       int64(30),
	}, map[string]string{FieldToken: "ghp_test_token"})
	report := c.Test(ctx, resolved)
	require.True(t, report.Passed(), "Test report failed: %+v", report.Checks)

	// 2. First sync indexes 1 human PR (skips bot PR #69), 1 issue, 1 discussion, all ScopePublic.
	cli, err := c.NewClient(resolved)
	require.NoError(t, err)
	cfg := syncConfig{
		Repos:              []string{"bluesky-social/diderot"},
		IncludeDiscussions: true,
		LookbackDays:       30,
		Filter:             filterOptions{ExcludeBots: true},
	}
	require.NoError(t, syncPass(ctx, deps, cli, cfg))

	prID, err := sink.GitHubEventID(ctx, "bluesky-social/diderot/pull/68")
	require.NoError(t, err)
	_, err = sink.GitHubEventID(ctx, "bluesky-social/diderot/pull/69")
	require.ErrorIs(t, err, events.ErrEventNotFound, "bot PR #69 should be skipped")
	issID, err := sink.GitHubEventID(ctx, "bluesky-social/diderot/issues/42")
	require.NoError(t, err)
	discID, err := sink.GitHubEventID(ctx, "bluesky-social/diderot/discussions/7")
	require.NoError(t, err)

	// Verify ScopePublic and Expand.
	scope, err := sink.EventScope(ctx, prID)
	require.NoError(t, err)
	require.Equal(t, events.ScopePublic, scope)
	expanded, err := c.Expand(ctx, deps, discID, []string{events.ScopePublic})
	require.NoError(t, err)
	require.Contains(t, expanded.Content, "Postgres tsvector + Qdrant RRF wins.")

	// Verify issue comment pagination beyond page 1 (>50 comments) landed in stored body.
	expIss, err := c.Expand(ctx, deps, issID, []string{events.ScopePublic})
	require.NoError(t, err)
	require.Contains(t, expIss.Content, "Shipped in PR #68!")
	require.Contains(t, expIss.Content, "Comment #51 paged from page 2!")

	// Verify StatusReporter output.
	st, err := c.Status(ctx, deps)
	require.NoError(t, err)
	require.Empty(t, st.Note)
	require.NotEmpty(t, st.Rows)

	// 3. Flipping repository visibility public -> private rescopes existing events automatically!
	fake.mu.Lock()
	fake.isPrivate = true
	fake.mu.Unlock()
	require.NoError(t, syncPass(ctx, deps, cli, cfg))
	scope, err = sink.EventScope(ctx, issID)
	require.NoError(t, err)
	require.Equal(t, events.ScopeInternal, scope)

	// 4. RequestBackfill clears watermarks and re-syncs cleanly.
	_, err = c.RequestBackfill(ctx, deps, settings.Values{"repo": "bluesky-social/diderot", "lookback_days": "60"})
	require.NoError(t, err)
	require.NoError(t, syncPass(ctx, deps, cli, cfg))

	// 5. Removing repository from settings tombstones all of its events.
	cfg.Repos = nil
	require.NoError(t, syncPass(ctx, deps, cli, cfg))
	_, err = sink.GitHubEventID(ctx, "bluesky-social/diderot/pull/68")
	require.ErrorIs(t, err, events.ErrEventNotFound)
}

func TestSyncPassMultiTickCursorResumption(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.URL(t, "connector_github"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `TRUNCATE events, source_state RESTART IDENTITY CASCADE`)
	require.NoError(t, err)

	origCap := maxPagesPerStream
	maxPagesPerStream = 1
	t.Cleanup(func() { maxPagesPerStream = origCap })

	now := time.Now().UTC().Truncate(time.Second)
	tNewest := now.Add(-10 * time.Minute)
	tOlder := now.Add(-40 * time.Minute)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "hasDiscussionsEnabled"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{"isPrivate": false, "hasDiscussionsEnabled": false},
				},
			})
		case strings.Contains(req.Query, "pullRequests("):
			after, _ := req.Variables["after"].(string)
			if after == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"repository": map[string]any{
							"pullRequests": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "page2-cursor"},
								"nodes": []map[string]any{{
									"number": 101, "title": "Newest PR", "body": "Page 1 PR body.",
									"url": "https://github.com/org/big/pull/101", "state": "MERGED",
									"createdAt": tNewest.Add(-time.Hour), "updatedAt": tNewest,
									"author": map[string]any{"__typename": "User", "login": "alice"},
									"labels": map[string]any{"nodes": []any{}}, "files": map[string]any{"nodes": []any{}},
									"comments": map[string]any{"nodes": []any{}}, "reviews": map[string]any{"nodes": []any{}},
								}},
							},
						},
					},
				})
				return
			}
			require.Equal(t, "page2-cursor", after)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequests": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes": []map[string]any{{
								"number": 100, "title": "Older PR", "body": "Page 2 PR body.",
								"url": "https://github.com/org/big/pull/100", "state": "MERGED",
								"createdAt": tOlder.Add(-time.Hour), "updatedAt": tOlder,
								"author": map[string]any{"__typename": "User", "login": "bob"},
								"labels": map[string]any{"nodes": []any{}}, "files": map[string]any{"nodes": []any{}},
								"comments": map[string]any{"nodes": []any{}}, "reviews": map[string]any{"nodes": []any{}},
							}},
						},
					},
				},
			})
		case strings.Contains(req.Query, "issues("):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"issues": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes":    []any{},
						},
					},
				},
			})
		default:
			http.Error(w, "unexpected query", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	sink := events.NewDBSink(pool, prometheus.NewRegistry())
	deps := (source.Deps{Pool: pool, Sink: sink}).For(ConnectorName)
	c := Connector{HTTP: srv.Client(), BaseURL: srv.URL}
	resolved := settings.NewResolved(ConnectorName, settings.Values{
		FieldRepos: []string{"org/big"},
	}, map[string]string{FieldToken: "ghp_test_token"})
	cli, err := c.NewClient(resolved)
	require.NoError(t, err)
	cfg := syncConfig{Repos: []string{"org/big"}, LookbackDays: 30}

	// Tick 1: hits page cap after page 1, saves cursor & PendingMax, does not advance watermark.
	require.NoError(t, syncPass(ctx, deps, cli, cfg))
	_, err = sink.GitHubEventID(ctx, "org/big/pull/101")
	require.NoError(t, err)
	_, err = sink.GitHubEventID(ctx, "org/big/pull/100")
	require.ErrorIs(t, err, events.ErrEventNotFound)

	var st syncState
	found, err := deps.State.Get(ctx, syncStateKey, &st)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "page2-cursor", st.Repos["org/big"].PRResume.Cursor)
	require.True(t, st.Repos["org/big"].PRWatermark.IsZero())
	require.True(t, st.Repos["org/big"].PRResume.PendingMax.Equal(tNewest))

	// Status surfaces catch-up progress cleanly.
	status, err := c.Status(ctx, deps)
	require.NoError(t, err)
	var sawCatchUp bool
	for _, row := range status.Rows {
		if row.Label == "Catch-up in progress" && strings.Contains(fmt.Sprint(row.Value), "org/big") {
			sawCatchUp = true
		}
	}
	require.True(t, sawCatchUp, "expected Catch-up in progress status row, got %+v", status.Rows)

	// Tick 2: resumes at page2-cursor, indexes PR #100, promotes watermark to PendingMax (tNewest), clears resume.
	require.NoError(t, syncPass(ctx, deps, cli, cfg))
	_, err = sink.GitHubEventID(ctx, "org/big/pull/100")
	require.NoError(t, err)

	found, err = deps.State.Get(ctx, syncStateKey, &st)
	require.NoError(t, err)
	require.True(t, found)
	require.Empty(t, st.Repos["org/big"].PRResume.Cursor)
	require.True(t, st.Repos["org/big"].PRWatermark.Equal(tNewest))
}

func TestSyncPassBackfillConsumedUpFrontEvenIfOneRepoFails(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.URL(t, "connector_github"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `TRUNCATE events, source_state RESTART IDENTITY CASCADE`)
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Second)
	var goodPRCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		name, _ := req.Variables["name"].(string)
		if name == "broken" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{{"message": "Could not resolve to a Repository"}},
			})
			return
		}
		switch {
		case strings.Contains(req.Query, "hasDiscussionsEnabled"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{"isPrivate": false, "hasDiscussionsEnabled": false},
				},
			})
		case strings.Contains(req.Query, "pullRequests("):
			goodPRCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequests": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes": []map[string]any{{
								"number": 5, "title": "Good PR", "body": "Healthy repo content.",
								"url": "https://github.com/org/good/pull/5", "state": "OPEN",
								"createdAt": now.Add(-2 * time.Hour), "updatedAt": now.Add(-time.Hour),
								"author": map[string]any{"__typename": "User", "login": "alice"},
								"labels": map[string]any{"nodes": []any{}}, "files": map[string]any{"nodes": []any{}},
								"comments": map[string]any{"nodes": []any{}}, "reviews": map[string]any{"nodes": []any{}},
							}},
						},
					},
				},
			})
		case strings.Contains(req.Query, "issues("):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"issues": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes":    []any{},
						},
					},
				},
			})
		}
	}))
	t.Cleanup(srv.Close)

	sink := events.NewDBSink(pool, prometheus.NewRegistry())
	deps := (source.Deps{Pool: pool, Sink: sink}).For(ConnectorName)
	c := Connector{HTTP: srv.Client(), BaseURL: srv.URL}
	resolved := settings.NewResolved(ConnectorName, settings.Values{
		FieldRepos: []string{"org/good", "org/broken"},
	}, map[string]string{FieldToken: "ghp_test_token"})
	cli, err := c.NewClient(resolved)
	require.NoError(t, err)
	cfg := syncConfig{Repos: []string{"org/good", "org/broken"}, LookbackDays: 30}

	// Request a backfill across all repos.
	_, err = c.RequestBackfill(ctx, deps, settings.Values{"lookback_days": "365"})
	require.NoError(t, err)

	// Pass 1 fails on org/broken, but succeeds on org/good and consumes backfill_request.
	err = syncPass(ctx, deps, cli, cfg)
	require.Error(t, err)
	require.Equal(t, 1, goodPRCalls)

	var bf backfillRequest
	_, err = deps.State.Get(ctx, backfillRequestKey, &bf)
	require.NoError(t, err)
	require.True(t, bf.RequestedAt.IsZero(), "backfill_request should be cleared up front so broken repo does not force repeated backfills")

	var st syncState
	_, err = deps.State.Get(ctx, syncStateKey, &st)
	require.NoError(t, err)
	require.False(t, st.Repos["org/good"].PRWatermark.IsZero(), "healthy repo should retain its watermark")
	require.True(t, st.Repos["org/good"].BackfillCutoff.IsZero(), "healthy repo should clear its BackfillCutoff once caught up")
	require.False(t, st.Repos["org/broken"].BackfillCutoff.IsZero(), "broken repo should keep its BackfillCutoff until it succeeds")
}
