package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/bluesky-social/diderot/internal/events"
	"github.com/bluesky-social/diderot/internal/ratelimit"
	"github.com/bluesky-social/diderot/internal/settings"
	"github.com/bluesky-social/diderot/internal/source"
	"github.com/bluesky-social/diderot/internal/testdb"
)

func generateTestRSAKey(t *testing.T) (*rsa.PrivateKey, string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	pkcs1PEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	pkcs8PEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: pkcs8Bytes,
	}))
	return key, pkcs1PEM, pkcs8PEM
}

func verifyJWT(t *testing.T, authHeader string, pub *rsa.PublicKey, wantAppID string) {
	t.Helper()
	require.True(t, strings.HasPrefix(authHeader, "Bearer "), "expected Bearer JWT, got %q", authHeader)
	tok := strings.TrimPrefix(authHeader, "Bearer ")
	parts := strings.Split(tok, ".")
	require.Len(t, parts, 3, "JWT must have 3 dot-separated segments")

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	var header map[string]string
	require.NoError(t, json.Unmarshal(headerBytes, &header))
	require.Equal(t, "RS256", header["alg"])
	require.Equal(t, "JWT", header["typ"])

	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims struct {
		ISS string `json:"iss"`
		IAT int64  `json:"iat"`
		EXP int64  `json:"exp"`
	}
	require.NoError(t, json.Unmarshal(claimsBytes, &claims))
	require.Equal(t, wantAppID, claims.ISS)
	require.Greater(t, claims.EXP, claims.IAT)
	require.LessOrEqual(t, claims.EXP-claims.IAT, int64(600))

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	require.NoError(t, err)
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	require.NoError(t, rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sigBytes))
}

func TestParseRSAPrivateKeyPEMFormats(t *testing.T) {
	t.Parallel()
	_, pkcs1PEM, pkcs8PEM := generateTestRSAKey(t)

	// PKCS#1 (GitHub default download)
	k1, err := parseRSAPrivateKeyPEM(pkcs1PEM)
	require.NoError(t, err)
	require.NotNil(t, k1)

	// PKCS#8
	k2, err := parseRSAPrivateKeyPEM(pkcs8PEM)
	require.NoError(t, err)
	require.NotNil(t, k2)

	// Single-line env var with literal \n escapes
	singleLine := strings.ReplaceAll(strings.TrimSpace(pkcs1PEM), "\n", `\n`)
	k3, err := parseRSAPrivateKeyPEM(singleLine)
	require.NoError(t, err)
	require.NotNil(t, k3)

	// Newline-stripped PEM (e.g. pasted into browser <input type="password">)
	stripped := strings.ReplaceAll(pkcs1PEM, "\n", "")
	k4, err := parseRSAPrivateKeyPEM(stripped)
	require.NoError(t, err)
	require.NotNil(t, k4)

	// Space-joined PKCS#8 PEM (browsers/clipboards that replace newlines with spaces)
	spaceJoined := strings.ReplaceAll(strings.TrimSpace(pkcs8PEM), "\n", " ")
	k5, err := parseRSAPrivateKeyPEM(spaceJoined)
	require.NoError(t, err)
	require.NotNil(t, k5)

	// Invalid PEM rejected cleanly
	_, err = parseRSAPrivateKeyPEM("not-a-pem")
	require.Error(t, err)
}

func TestGitHubAppAuthLifecycleAnd401Recovery(t *testing.T) {
	t.Parallel()
	key, pkcs1PEM, _ := generateTestRSAKey(t)

	var (
		mu             sync.Mutex
		now            = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
		mintCount      int
		rejectFirst401 = false
		rejectedOnce   = false
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/app/installations/987654/access_tokens" {
			verifyJWT(t, r.Header.Get("Authorization"), &key.PublicKey, "123456")
			mu.Lock()
			mintCount++
			n := mintCount
			exp := now.Add(time.Hour)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "ghs_install_tok_" + string(rune('0'+n)),
				"expires_at": exp.Format(time.RFC3339),
			})
			return
		}
		if r.URL.Path == "/rate_limit" {
			mu.Lock()
			wantTok := "Bearer ghs_install_tok_" + string(rune('0'+mintCount))
			should401 := rejectFirst401 && !rejectedOnce
			if should401 {
				rejectedOnce = true
			}
			mu.Unlock()
			if should401 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			require.Equal(t, wantTok, r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resources": map[string]any{
					"graphql": map[string]any{"remaining": 14999, "limit": 15000},
				},
			})
			return
		}
		if r.URL.Path == "/graphql" {
			var req struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch {
			case strings.Contains(req.Query, "hasDiscussionsEnabled"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"nameWithOwner": "bluesky-social/diderot", "isPrivate": true, "hasDiscussionsEnabled": false,
					}},
				})
			case strings.Contains(req.Query, "pullRequests(first: 1)"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"pullRequests": map[string]any{"nodes": []any{}},
						"issues":       map[string]any{"nodes": []any{}},
					}},
				})
			}
			return
		}
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	cli, err := NewClientWithApp(ClientConfig{
		BaseURL: srv.URL,
		HTTP:    srv.Client(),
		Limiter: ratelimit.New(100, 100),
	}, "123456", "987654", pkcs1PEM)
	require.NoError(t, err)
	appSrc := cli.tokens.(*appTokenSource)
	appSrc.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	// 1. Concurrent callers coalesce onto a single installation token mint.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rem, lim, err := cli.CheckRateLimit(context.Background())
			require.NoError(t, err)
			require.Equal(t, 14999, rem)
			require.Equal(t, 15000, lim)
		}()
	}
	wg.Wait()
	mu.Lock()
	require.Equal(t, 1, mintCount, "expected single cached token mint across concurrent callers")
	// 2. Advancing clock within early-refresh window (56m into 60m TTL) triggers automatic refresh.
	now = now.Add(56 * time.Minute)
	mu.Unlock()

	_, _, err = cli.CheckRateLimit(context.Background())
	require.NoError(t, err)
	mu.Lock()
	require.Equal(t, 2, mintCount, "expected automatic early refresh before expiry")
	// 3. Simulated early 401 invalidates cached token, re-mints once, and succeeds transparently.
	rejectFirst401 = true
	mu.Unlock()

	_, _, err = cli.CheckRateLimit(context.Background())
	require.NoError(t, err)
	mu.Lock()
	require.Equal(t, 3, mintCount, "expected 401 to invalidate cached token and re-mint once")
	mu.Unlock()

	// 4. Connector.Test() passes end-to-end in GitHub App mode.
	c := Connector{HTTP: srv.Client(), BaseURL: srv.URL}
	resolved := settings.NewResolved(ConnectorName, settings.Values{
		FieldAppID:              "123456",
		FieldInstallationID:     "987654",
		FieldRepos:              []string{"bluesky-social/diderot"},
		FieldIncludeDiscussions: false,
	}, map[string]string{FieldPrivateKey: pkcs1PEM})
	report := c.Test(context.Background(), resolved)
	require.True(t, report.Passed(), "Test report failed: %+v", report.Checks)
	require.Contains(t, report.Checks[0].Detail, "GitHub App 123456 (installation 987654)")
}

func TestValidateGitHubAppFields(t *testing.T) {
	t.Parallel()
	c := Connector{}

	// Missing installation_id when app_id is set fails validation.
	err := c.Validate(settings.Values{
		FieldRepos: []string{"org/repo"},
		FieldAppID: "123456",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "installation_id")

	// Non-numeric app_id fails validation.
	err = c.Validate(settings.Values{
		FieldRepos:          []string{"org/repo"},
		FieldAppID:          "abc",
		FieldInstallationID: "987654",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "app_id")

	// Valid numeric pair passes.
	err = c.Validate(settings.Values{
		FieldRepos:          []string{"org/repo"},
		FieldAppID:          " 123456 ",
		FieldInstallationID: " 987654 ",
	})
	require.NoError(t, err)

	// Partial App settings while a PAT is still set fall back to the PAT so
	// operators can stage DIDEROT_GITHUB_PRIVATE_KEY or App IDs without downtime.
	partialWithPAT := settings.NewResolved(ConnectorName, settings.Values{
		FieldAppID: "123456",
		FieldRepos: []string{"org/repo"},
	}, map[string]string{FieldToken: "ghp_active"})
	cli, err := c.NewClient(partialWithPAT)
	require.NoError(t, err)
	require.Equal(t, "access token", cli.AuthMode())

	// Partial App settings with no PAT return a specific App configuration error.
	partialNoPAT := settings.NewResolved(ConnectorName, settings.Values{
		FieldAppID: "123456",
		FieldRepos: []string{"org/repo"},
	}, nil)
	_, err = c.NewClient(partialNoPAT)
	require.Error(t, err)
	require.Contains(t, err.Error(), "DIDEROT_GITHUB_PRIVATE_KEY")
}

func TestSecondaryRateLimit403WithRetryAfter(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			// Secondary rate limit: HTTP 403 with Retry-After and non-zero remaining!
			w.Header().Set("X-RateLimit-Remaining", "4999")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resources": map[string]any{
				"graphql": map[string]any{"remaining": 4998, "limit": 5000},
			},
		})
	}))
	t.Cleanup(srv.Close)

	cli := NewClient(ClientConfig{
		BaseURL: srv.URL,
		Token:   "ghp_test",
		HTTP:    srv.Client(),
		Limiter: ratelimit.New(100, 100),
	})
	rem, lim, err := cli.CheckRateLimit(context.Background())
	require.NoError(t, err)
	require.Equal(t, 4998, rem)
	require.Equal(t, 5000, lim)
	require.Equal(t, int32(2), attempts.Load())
}

func TestPRReviewAndDiscussionReplyPagination(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(req.Query, "pullRequests("):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"pullRequests": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"nodes": []map[string]any{{
							"number": 77, "title": "Heavily reviewed PR", "body": "PR body",
							"url": "https://github.com/org/repo/pull/77", "state": "OPEN",
							"createdAt": now.Add(-time.Hour), "updatedAt": now,
							"author": map[string]any{"__typename": "User", "login": "alice"},
							"labels": map[string]any{"nodes": []any{}}, "files": map[string]any{"nodes": []any{}},
							"comments": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							"reviews": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "rev-p2"},
								"nodes": []map[string]any{{
									"id": "PRR_1", "state": "COMMENTED", "body": "Review #1", "submittedAt": now,
									"author": map[string]any{"__typename": "User", "login": "bob"},
									"comments": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "rc-p2"},
										"nodes":    []map[string]any{{"body": "Inline comment #1", "path": "a.go", "createdAt": now, "author": map[string]any{"__typename": "User", "login": "bob"}}},
									},
								}},
							},
						}},
					},
				}},
			})
		case strings.Contains(req.Query, "PullRequestReview"):
			require.Equal(t, "PRR_1", req.Variables["reviewID"])
			require.Equal(t, "rc-p2", req.Variables["after"])
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"node": map[string]any{
					"comments": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"nodes":    []map[string]any{{"body": "Inline comment #31 paged!", "path": "b.go", "createdAt": now, "author": map[string]any{"__typename": "User", "login": "bob"}}},
					},
				}},
			})
		case strings.Contains(req.Query, "reviews(first: 50"):
			require.Equal(t, "rev-p2", req.Variables["after"])
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"pullRequest": map[string]any{
						"reviews": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes": []map[string]any{{
								"id": "PRR_31", "state": "APPROVED", "body": "Review #31 paged!", "submittedAt": now,
								"author":   map[string]any{"__typename": "User", "login": "carol"},
								"comments": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							}},
						},
					},
				}},
			})
		case strings.Contains(req.Query, "discussions("):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"discussions": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"nodes": []map[string]any{{
							"number": 9, "title": "Long discussion", "body": "Topic",
							"url": "https://github.com/org/repo/discussions/9",
							"createdAt": now.Add(-time.Hour), "updatedAt": now,
							"author": map[string]any{"__typename": "User", "login": "alice"},
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
								"nodes": []map[string]any{{
									"id": "DC_1", "body": "Top comment", "createdAt": now,
									"author": map[string]any{"__typename": "User", "login": "bob"},
									"replies": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "rep-p2"},
										"nodes":    []map[string]any{{"body": "Reply #1", "createdAt": now, "author": map[string]any{"__typename": "User", "login": "carol"}}},
									},
								}},
							},
						}},
					},
				}},
			})
		case strings.Contains(req.Query, "DiscussionComment"):
			require.Equal(t, "DC_1", req.Variables["commentID"])
			require.Equal(t, "rep-p2", req.Variables["after"])
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"node": map[string]any{
					"replies": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"nodes":    []map[string]any{{"body": "Reply #21 paged!", "createdAt": now, "author": map[string]any{"__typename": "User", "login": "dave"}}},
					},
				}},
			})
		default:
			http.Error(w, "unexpected query", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	cli := NewClient(ClientConfig{BaseURL: srv.URL, Token: "ghp_test", HTTP: srv.Client(), Limiter: ratelimit.New(100, 100)})

	prs, _, _, err := cli.FetchPullRequests(context.Background(), "org", "repo", "")
	require.NoError(t, err)
	require.Len(t, prs, 1)
	require.Len(t, prs[0].Reviews, 2)
	require.Equal(t, "Review #31 paged!", prs[0].Reviews[1].Body)
	require.Len(t, prs[0].Reviews[0].Comments, 2)
	require.Equal(t, "Inline comment #31 paged!", prs[0].Reviews[0].Comments[1].Body)

	discs, _, _, err := cli.FetchDiscussions(context.Background(), "org", "repo", "")
	require.NoError(t, err)
	require.Len(t, discs, 1)
	require.Len(t, discs[0].Comments, 1)
	require.Len(t, discs[0].Comments[0].Replies, 2)
	require.Equal(t, "Reply #21 paged!", discs[0].Comments[0].Replies[1].Body)
}

func TestSyncPassSavesCursorProgressWhenMidPassFetchFails(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.URL(t, "connector_github"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `TRUNCATE events, source_state RESTART IDENTITY CASCADE`)
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Second)
	tPage1 := now.Add(-10 * time.Minute)
	tPage2 := now.Add(-30 * time.Minute)
	var page1Calls, page2Calls atomic.Int32
	failPage2Once := true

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
				"data": map[string]any{"repository": map[string]any{"isPrivate": false, "hasDiscussionsEnabled": false}},
			})
		case strings.Contains(req.Query, "pullRequests("):
			after, _ := req.Variables["after"].(string)
			if after == "" {
				page1Calls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"repository": map[string]any{
						"pullRequests": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-page2"},
							"nodes": []map[string]any{{
								"number": 201, "title": "PR page 1", "body": "Body 1",
								"url": "https://github.com/org/midfail/pull/201", "state": "MERGED",
								"createdAt": tPage1.Add(-time.Hour), "updatedAt": tPage1,
								"author": map[string]any{"__typename": "User", "login": "alice"},
								"labels": map[string]any{"nodes": []any{}}, "files": map[string]any{"nodes": []any{}},
								"comments": map[string]any{"nodes": []any{}}, "reviews": map[string]any{"nodes": []any{}},
							}},
						},
					}},
				})
				return
			}
			require.Equal(t, "c-page2", after)
			page2Calls.Add(1)
			if failPage2Once {
				failPage2Once = false
				// Non-retryable error (e.g. 403 without Retry-After/0 remaining)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"pullRequests": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"nodes": []map[string]any{{
							"number": 200, "title": "PR page 2", "body": "Body 2",
							"url": "https://github.com/org/midfail/pull/200", "state": "MERGED",
							"createdAt": tPage2.Add(-time.Hour), "updatedAt": tPage2,
							"author": map[string]any{"__typename": "User", "login": "bob"},
							"labels": map[string]any{"nodes": []any{}}, "files": map[string]any{"nodes": []any{}},
							"comments": map[string]any{"nodes": []any{}}, "reviews": map[string]any{"nodes": []any{}},
						}},
					},
				}},
			})
		case strings.Contains(req.Query, "issues("):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"repository": map[string]any{
					"issues": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
				}},
			})
		}
	}))
	t.Cleanup(srv.Close)

	sink := events.NewDBSink(pool, prometheus.NewRegistry())
	deps := (source.Deps{Pool: pool, Sink: sink}).For(ConnectorName)
	cli := NewClient(ClientConfig{BaseURL: srv.URL, Token: "ghp_test", HTTP: srv.Client(), Limiter: ratelimit.New(100, 100)})
	cfg := syncConfig{Repos: []string{"org/midfail"}, LookbackDays: 30}

	// Pass 1: page 1 succeeds, page 2 fails -> error returned, but c-page2 & PendingMax saved!
	require.Error(t, syncPass(ctx, deps, cli, cfg))
	require.Equal(t, int32(1), page1Calls.Load())
	require.Equal(t, int32(1), page2Calls.Load())

	var st syncState
	_, err = deps.State.Get(ctx, syncStateKey, &st)
	require.NoError(t, err)
	require.Equal(t, "c-page2", st.Repos["org/midfail"].PRResume.Cursor)
	require.True(t, st.Repos["org/midfail"].PRResume.PendingMax.Equal(tPage1))
	require.True(t, st.Repos["org/midfail"].PRWatermark.IsZero())

	// Pass 2: resumes directly at c-page2 without re-reading page 1, finishes, promotes watermark to tPage1!
	require.NoError(t, syncPass(ctx, deps, cli, cfg))
	require.Equal(t, int32(1), page1Calls.Load(), "page 1 must not be re-read after cursor was saved")
	require.Equal(t, int32(2), page2Calls.Load())

	_, err = deps.State.Get(ctx, syncStateKey, &st)
	require.NoError(t, err)
	require.Empty(t, st.Repos["org/midfail"].PRResume.Cursor)
	require.True(t, st.Repos["org/midfail"].PRWatermark.Equal(tPage1))
}
