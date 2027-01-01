package retrieve

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bluesky-social/diderot/internal/events"
	"github.com/bluesky-social/diderot/internal/qdrantstore"
)

// conceptEmbedder is a deterministic 256-dim semantic embedder for offline
// retrieval evaluation. It faithfully models real neural dense embedders:
//   - Paraphrase/synonym clusters map onto shared semantic concept dimensions
//     (so pure semantic queries with zero word overlap score high cosine).
//   - General content words contribute soft hashed semantic signal.
//   - Opaque exact identifiers (Linear keys like PLA-1337, SQLSTATE codes,
//     env vars, hostnames, paths, versions, Slack IDs) do NOT carry special
//     exact-match amplification and get diluted inside long prose — matching
//     the exact failure mode of dense-only retrieval on engineering corpora.
type conceptEmbedder struct {
	dim int
	id  string
}

var semanticConcepts = [][]string{
	// 0: DB pool exhaustion
	{"pool", "pgxpool", "max_conns", "connection", "connections", "exhaustion", "saturation", "saturate", "starvation", "sockets", "acquire"},
	// 1: Rolling deployment / pod drain
	{"rollout", "rolling", "deploy", "deployment", "surge", "drain", "graceful", "sigterm", "downtime", "zero-downtime", "pod", "pods", "replica"},
	// 2: OIDC / OAuth / login auth
	{"oidc", "oauth", "authentik", "login", "signin", "sign-in", "callback", "redirect", "jwks", "bearer", "issuer", "audience", "sso"},
	// 3: Leader election / lease / advisory lock
	{"leader", "election", "lease", "advisory", "lock", "heartbeat", "standby", "failover", "promote", "promotion", "quorum"},
	// 4: Billing / refunds / customer support
	{"billing", "invoice", "invoices", "refund", "refunds", "charge", "subscription", "receipt", "payment", "stripe", "renewal"},
	// 5: Vector search / Qdrant / HNSW / quantization
	{"qdrant", "vector", "vectors", "hnsw", "shard", "shards", "quantization", "scalar", "int8", "collection", "embedding", "embeddings", "ann"},
	// 6: Rate limiting / throttling / backoff
	{"ratelimit", "throttle", "throttling", "backoff", "429", "quota", "bucket", "burst", "retry", "retries"},
	// 7: TLS / certificates / mTLS
	{"tls", "certificate", "certificates", "cert", "x509", "ca", "handshake", "verify", "rootca", "rotation", "expiry"},
	// 8: Memory / OOM / GC / heap
	{"memory", "oom", "heap", "alloc", "allocation", "gc", "garbage", "limit", "rss", "mmap", "working-set"},
	// 9: Deadlock / lock ordering / transaction contention
	{"deadlock", "deadlocks", "contention", "circular", "for-update", "savepoint", "transaction", "lock-order"},
	// 10: PDF / DOCX / document extraction
	{"pdf", "docx", "xlsx", "document", "documents", "attachment", "attachments", "pdfium", "caption", "ocr", "extraction"},
	// 11: Privacy / scopes / ACL / visibility
	{"privacy", "private", "scope", "scopes", "visibility", "permission", "permissions", "acl", "confidential", "restricted"},
	// 12: Incident / postmortem / alert / paging
	{"incident", "outage", "postmortem", "pagerduty", "oncall", "alert", "alerts", "severity", "mitigation", "triage"},
	// 13: Prompt / LLM / structured output / schema
	{"prompt", "prompts", "schema", "structured", "json", "claude", "anthropic", "openai", "reasoning", "effort", "synthesis"},
	// 14: Slack / Discord / chat channels
	{"channel", "channels", "thread", "threads", "mention", "shortcut", "summarize", "socket", "dm", "ephemeral"},
	// 15: Agent sessions / transcripts / ATIF
	{"transcript", "transcripts", "atif", "coding-agent", "harness", "codex", "summarize", "session", "sessions", "push"},
}

var conceptIndex = func() map[string][]int {
	m := make(map[string][]int)
	for cid, words := range semanticConcepts {
		for _, w := range words {
			m[w] = append(m[w], cid)
		}
	}
	return m
}()

func (e *conceptEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		v := make([]float32, e.dim)
		// Split coarsely on whitespace/punctuation; drop opaque identifier tokens
		// (tokens with digits+uppercase, slashes, dots, underscores) from the
		// high-weight concept channels so dense search behaves realistically.
		lower := strings.ToLower(text)
		fields := strings.FieldsFunc(lower, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_'
		})
		for _, tok := range fields {
			if cids, ok := conceptIndex[tok]; ok {
				for _, cid := range cids {
					// Spread concept signal across 4 dedicated dimensions per concept.
					base := (cid * 4) % (e.dim / 2)
					v[base] += 3.0
					v[base+1] += 2.0
					v[base+2] += 1.5
					v[base+3] += 1.0
				}
				continue
			}
			// Opaque identifiers (contain digits or underscores or hyphens with digits)
			// get only weak noisy projection in the upper hash half, simulating
			// subword fragmentation in dense embeddings.
			hasDigit := strings.ContainsAny(tok, "0123456789")
			hasUnder := strings.ContainsRune(tok, '_')
			weight := float32(0.35)
			if hasDigit || hasUnder {
				weight = 0.04
			}
			h := fnv.New32a()
			_, _ = h.Write([]byte(tok))
			slot := (e.dim / 2) + int(h.Sum32())%(e.dim/2)
			v[slot] += weight
		}
		// Normalize to unit vector (fallback to tiny deterministic vector if empty).
		var norm float64
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		if norm == 0 {
			v[0] = 1
		} else {
			inv := float32(1.0 / math.Sqrt(norm))
			for j := range v {
				v[j] *= inv
			}
		}
		out[i] = v
	}
	return out, nil
}
func (e *conceptEmbedder) Dimensions() int { return e.dim }
func (e *conceptEmbedder) ID() string      { return e.id }

type evalDoc struct {
	key        string
	event      events.Event
	slackChan  string // if set, populates slack_message_details + slack_channel_info
	unembedded bool   // if true, deliberately NOT pushed to Qdrant (simulates fresh ingest)
}

type evalQuery struct {
	bucket      string
	name        string
	question    string
	sources     []string
	channels    []string // used once retrieve supports channels; ignored on baseline
	wantKeys []string // ground-truth doc keys
	topK     int
}

type evalChannelFinder struct {
	matches map[string][]ChannelMatch
}

func (f evalChannelFinder) FindChannels(_ context.Context, entry string) ([]ChannelMatch, error) {
	k := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(entry), "#"))
	return f.matches[k], nil
}

func buildEvalCorpus() ([]evalDoc, map[string]string, evalChannelFinder) {
	now := time.Now().UTC().Truncate(time.Second)
	slackChans := map[string]string{
		"C0INFRA01": "eng-infra",
		"C0INCID01": "incidents",
		"C0PRODT01": "product",
		"C0RANDM01": "random",
		"C0SECRT01": "security-private",
	}
	discordFinder := evalChannelFinder{
		matches: map[string][]ChannelMatch{
			"ops-alerts": {
				{Source: "discord", ExternalIDPrefix: "G1:D_OPS:", Scope: "discord-channel:D_OPS"},
			},
			"d_ops": {
				{Source: "discord", ExternalIDPrefix: "G1:D_OPS:", Scope: "discord-channel:D_OPS"},
			},
		},
	}

	var docs []evalDoc
	add := func(d evalDoc) { docs = append(docs, d) }

	// --- Bucket 1 targets: Pure semantic paraphrase (distinct wording from query) ---
	add(evalDoc{
		key: "sem_pgxpool",
		event: events.Event{
			Source: "notion", ExternalID: "notion-sem-1", OccurredAt: now.Add(-10 * time.Hour),
			Actor: "alice", ActorCanonical: "alice@example.com", Title: "PostgreSQL Pool Sizing",
			ContextPrefix: "Notion page: PostgreSQL Pool Sizing",
			Body:          "When pgxpool max_conns reaches saturation under bursty load, callers block on socket acquire until deadlines expire. Raise pool headroom or shed background backfill workers.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "sem_rollout",
		event: events.Event{
			Source: "markdown", ExternalID: "md-sem-2", OccurredAt: now.Add(-9 * time.Hour),
			Actor: "bob", ActorCanonical: "bob@example.com", Title: "Zero Downtime Rollouts",
			ContextPrefix: "Markdown: deploy/rollout.md",
			Body:          "Configure maxSurge 1 and maxUnavailable 0 with a 900-second graceful SIGTERM drain so in-flight worker batches finish before pods terminate.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "sem_oidc",
		event: events.Event{
			Source: "notion", ExternalID: "notion-sem-3", OccurredAt: now.Add(-8 * time.Hour),
			Actor: "carol", ActorCanonical: "carol@example.com", Title: "Authentik SSO Setup",
			ContextPrefix: "Notion page: Authentik SSO Setup",
			Body:          "Browser sign-in validates the issuer claim and fetches signing keys from the cluster-local JWKS endpoint while redirecting users back to the OAuth callback route.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "sem_billing",
		event: events.Event{
			Source: "zendesk", ExternalID: "zd-sem-4", OccurredAt: now.Add(-7 * time.Hour),
			Actor: "support", ActorCanonical: "support@example.com", Title: "Duplicate Subscription Charge",
			ContextPrefix: "Zendesk ticket: Duplicate Subscription Charge",
			Body:          "Customer received two Stripe invoices on annual renewal; issued a full refund and emailed the updated receipt.",
			Scope:         events.ScopeZendesk, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "sem_tls",
		event: events.Event{
			Source: "linear", ExternalID: "lin-sem-5", OccurredAt: now.Add(-6 * time.Hour),
			Actor: "dave", ActorCanonical: "dave@example.com", Title: "Rotate Qdrant Root CA",
			ContextPrefix: "Linear issue: Rotate Qdrant Root CA",
			Body:          "Schedule quarterly x509 certificate rotation before expiry and verify the TLS handshake against the new RootCA bundle.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "sem_ratelimit",
		event: events.Event{
			Source: "agent_session", ExternalID: "sess-sem-6:session", OccurredAt: now.Add(-5 * time.Hour),
			Actor: "eve", ActorCanonical: "eve@example.com", Title: "Fix Upstream 429 Throttling",
			ContextPrefix: "Agent session: Fix Upstream 429 Throttling",
			Body:          "Added a shared token bucket with exponential backoff and jitter so Notion and Linear bursts stop triggering HTTP 429 quota rejections.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "sem_pdf",
		event: events.Event{
			Source: "slack", ExternalID: "C0INFRA01:1700000001.000100", OccurredAt: now.Add(-4 * time.Hour),
			Actor: "frank", ActorCanonical: "frank@example.com", Title: "",
			ContextPrefix: "Slack message in #eng-infra",
			Body:          "PDFium extracts embedded text layers locally and escalates only scanned pages with under 400 characters to the OCR extraction model.",
			Scope:         events.ScopeChannel("C0INFRA01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0INFRA01",
	})
	add(evalDoc{
		key: "sem_privacy",
		event: events.Event{
			Source: "notion", ExternalID: "notion-sem-8", OccurredAt: now.Add(-3 * time.Hour),
			Actor: "grace", ActorCanonical: "grace@example.com", Title: "Visibility Boundaries",
			ContextPrefix: "Notion page: Visibility Boundaries",
			Body:          "Confidential channels enforce strict ACL scopes so restricted notes never leak to users outside the authorized permission boundary.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})

	// --- Bucket 2 & 3 targets: Exact engineering identifiers, error codes, env vars, paths, hosts ---
	add(evalDoc{
		key: "id_pla1337",
		event: events.Event{
			Source: "linear", ExternalID: "lin-pla-1337", OccurredAt: now.Add(-20 * time.Hour),
			Actor: "alice", ActorCanonical: "alice@example.com", Title: "PLA-1337 EKS Pod Identity for RDS IAM",
			ContextPrefix: "Linear issue PLA-1337",
			Body:          "Tracked under PLA-1337: associate Kubernetes service account diderot with IAM role k8s-diderot so RDS login uses Pod Identity instead of IRSA annotations.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "id_40p01",
		event: events.Event{
			Source: "slack", ExternalID: "C0INCID01:1700000002.000100", OccurredAt: now.Add(-19 * time.Hour),
			Actor: "bob", ActorCanonical: "bob@example.com",
			ContextPrefix: "Slack message in #incidents",
			Body:          "Hit SQLSTATE 40P01 in document backfill when workers locked event_documents before locking the parent events row.",
			Scope:         events.ScopeChannel("C0INCID01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0INCID01",
	})
	add(evalDoc{
		key: "id_22p05",
		event: events.Event{
			Source: "agent_session", ExternalID: "sess-22p05:session", OccurredAt: now.Add(-18 * time.Hour),
			Actor: "carol", ActorCanonical: "carol@example.com", Title: "Strip NUL bytes before jsonb write",
			ContextPrefix: "Agent session: Strip NUL bytes",
			Body:          "Postgres rejected Discord metadata with SQLSTATE 22P05 unsupported Unicode escape sequence because a role name contained a literal NUL byte.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "id_auth_mode",
		event: events.Event{
			Source: "markdown", ExternalID: "md-config-auth", OccurredAt: now.Add(-17 * time.Hour),
			Actor: "dave", ActorCanonical: "dave@example.com", Title: "Authentication Configuration",
			ContextPrefix: "Markdown: docs/configuration.md",
			Body:          "Set DIDEROT_AUTH_MODE to oidc, static, or none. In none mode the server refuses to start unless every HTTP listener binds a loopback address.",
			Scope:         events.ScopePublic, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "id_pcr_host",
		event: events.Event{
			Source: "slack", ExternalID: "C0INFRA01:1700000003.000100", OccurredAt: now.Add(-16 * time.Hour),
			Actor: "eve", ActorCanonical: "eve@example.com",
			ContextPrefix: "Slack message in #eng-infra",
			Body:          "Point the PCR tool connection at http://pcr.beyond.svc.cluster.local/mcp with list_deployments enabled and a 30s timeout.",
			Scope:         events.ScopeChannel("C0INFRA01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0INFRA01",
	})
	add(evalDoc{
		key: "id_ingest_path",
		event: events.Event{
			Source: "notion", ExternalID: "notion-session-push", OccurredAt: now.Add(-15 * time.Hour),
			Actor: "frank", ActorCanonical: "frank@example.com", Title: "Session Push Endpoint",
			ContextPrefix: "Notion page: Session Push Endpoint",
			Body:          "The CLI ships converted ATIF transcripts via PUT /v1/ingest/agent-sessions/{id} right beside the MCP endpoint.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "id_expand_fn",
		event: events.Event{
			Source: "linear", ExternalID: "lin-eng-842", OccurredAt: now.Add(-14 * time.Hour),
			Actor: "grace", ActorCanonical: "grace@example.com", Title: "ENG-842 Enforce scope in handleExpandChunk",
			ContextPrefix: "Linear issue ENG-842",
			Body:          "ENG-842 audits handleExpandChunk in internal/adminapi/adminapi.go to ensure chunk expansion checks readable scopes before returning text.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})
	add(evalDoc{
		key: "id_qdrant_ver",
		event: events.Event{
			Source: "slack", ExternalID: "C0INFRA01:1700000004.000100", OccurredAt: now.Add(-13 * time.Hour),
			Actor: "alice", ActorCanonical: "alice@example.com",
			ContextPrefix: "Slack message in #eng-infra",
			Body:          "Upgraded EKS Qdrant StatefulSet to qdrant/qdrant:v1.20.4 with minReadySeconds 300 to give shards settle margin.",
			Scope:         events.ScopeChannel("C0INFRA01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0INFRA01",
	})
	add(evalDoc{
		key: "id_bot_alerts",
		event: events.Event{
			Source: "slack", ExternalID: "C0INCID01:1700000005.000100", OccurredAt: now.Add(-12 * time.Hour),
			Actor: "bob", ActorCanonical: "bob@example.com",
			ContextPrefix: "Slack message in #incidents",
			Body:          "PagerDuty alert investigations post directly into channel C04H86YDG95 (#bot-alerts) using public and internal scopes.",
			Scope:         events.ScopeChannel("C0INCID01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0INCID01",
	})
	add(evalDoc{
		key: "id_gomemlimit",
		event: events.Event{
			Source: "discord", ExternalID: "G1:D_OPS:1001", OccurredAt: now.Add(-11 * time.Hour),
			Actor: "opsbot", ActorCanonical: "discord_user:99", Title: "#ops-alerts",
			ContextPrefix: "Discord #ops-alerts in Prod Server",
			Body:          "Raised GOMEMLIMIT to 3GiB inside the 4Gi container limit so GC runs earlier during 128-goroutine backfill bursts.",
			Scope:         "discord-channel:D_OPS", Raw: json.RawMessage(`{}`),
		},
	})

	// --- Bucket 4 targets: Deep-section long Markdown/Notion documents (6-9 KiB each) ---
	// The fact sits deep in a subsection whose heading carries the primary topic.
	longRunbook := "# Cluster Disaster Recovery Guide\n\n" +
		"## Overview\n\n" +
		strings.Repeat("Routine operational housekeeping covers daily snapshots, disk utilization dashboards, and alert routing tables across regions. ", 18) + "\n\n" +
		"## Kafka Mirroring\n\n" +
		strings.Repeat("Event consumers track consumer group lag and rebalance frequency during routine broker maintenance windows. ", 18) + "\n\n" +
		"## Advisory Lock Failover Procedure\n\n" +
		"### Emergency Lease Release\n\n" +
		"Wait exactly 45 seconds after confirming the primary node stopped heartbeating, then run the manual takeover script `scripts/force-standby-promote.sh` with `--confirm-quorum`.\n\n" +
		"```bash\n./scripts/force-standby-promote.sh --cluster prod-us-east-2 --confirm-quorum\n```\n\n" +
		"## Closing Checklist\n\n" +
		strings.Repeat("Document the timeline, notify stakeholders in the status room, and attach Grafana screenshots before closing the incident ticket. ", 15)
	add(evalDoc{
		key: "deep_failover",
		event: events.Event{
			Source: "markdown", ExternalID: "md-deep-failover", OccurredAt: now.Add(-25 * time.Hour),
			Actor: "alice", ActorCanonical: "alice@example.com", Title: "Cluster Disaster Recovery Guide",
			ContextPrefix: "Markdown: runbooks/dr.md",
			Body:          longRunbook,
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})

	longSpec := "# Search Architecture Specification\n\n" +
		"## Historical Background\n\n" +
		strings.Repeat("Early prototypes evaluated several storage layouts, replication factors, and client serialization formats before settling on the current pipeline. ", 20) + "\n\n" +
		"## Qdrant Scalar Quantization Tuning\n\n" +
		"### Int8 Always-In-RAM Configuration\n\n" +
		"Set `rescore=true` and `oversampling=2.0` whenever segment size exceeds 500,000 points so recall stays above 0.98 while cutting working-set memory by 4x.\n\n" +
		"| Setting | Default | Tuned |\n| --- | --- | --- |\n| `oversampling` | `1.0` | `2.0` |\n| `always_ram` | `false` | `true` |\n\n" +
		"## Future Work\n\n" +
		strings.Repeat("Additional experiments will measure cross-encoder latency budgets and multi-tenant shard placement constraints across availability zones. ", 16)
	add(evalDoc{
		key: "deep_quantization",
		event: events.Event{
			Source: "notion", ExternalID: "notion-deep-quant", OccurredAt: now.Add(-24 * time.Hour),
			Actor: "bob", ActorCanonical: "bob@example.com", Title: "Search Architecture Specification",
			ContextPrefix: "Notion page: Search Architecture Specification",
			Body:          longSpec,
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})

	longBilling := "# Enterprise Support Playbook\n\n" +
		"## Onboarding Workflow\n\n" +
		strings.Repeat("Account executives provision workspace credentials, schedule kickoff calls, and verify customer SSO metadata prior to go-live. ", 20) + "\n\n" +
		"## Annual Invoice Refund Policy\n\n" +
		"### Prorated Credit Approval\n\n" +
		"Any prorated credit over $2,500 requires finance controller sign-off in NetSuite using approval code `FIN-PRORATE-9` before issuing the wire reversal.\n\n" +
		"## Escalation Matrix\n\n" +
		strings.Repeat("Severity one tickets page the on-call engineer within five minutes and require hourly customer updates until mitigation is confirmed. ", 16)
	add(evalDoc{
		key: "deep_refund",
		event: events.Event{
			Source: "notion", ExternalID: "notion-deep-refund", OccurredAt: now.Add(-23 * time.Hour),
			Actor: "carol", ActorCanonical: "carol@example.com", Title: "Enterprise Support Playbook",
			ContextPrefix: "Notion page: Enterprise Support Playbook",
			Body:          longBilling,
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})

	longAuth := "# Security Hardening Standard\n\n" +
		"## Network Policies\n\n" +
		strings.Repeat("Ingress controllers terminate external TLS and enforce strict egress allowlists for every namespace inside the production cluster. ", 20) + "\n\n" +
		"## Trusted Proxy Header Verification\n\n" +
		"### Loopback And CIDR Guardrails\n\n" +
		"Never read X-Forwarded-For for identity trust; match only the immediate TCP peer RemoteAddr against `DIDEROT_TRUSTED_PROXY_CIDRS`.\n\n" +
		"## Audit Retention\n\n" +
		strings.Repeat("All administrative mutations are streamed to immutable cold storage and reviewed quarterly by the compliance engineering team. ", 16)
	add(evalDoc{
		key: "deep_proxy",
		event: events.Event{
			Source: "markdown", ExternalID: "md-deep-proxy", OccurredAt: now.Add(-22 * time.Hour),
			Actor: "dave", ActorCanonical: "dave@example.com", Title: "Security Hardening Standard",
			ContextPrefix: "Markdown: security/hardening.md",
			Body:          longAuth,
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})

	// --- Bucket 5 targets: Channel-scoped messages (same topic across multiple channels!) ---
	add(evalDoc{
		key: "chan_infra_qdrant",
		event: events.Event{
			Source: "slack", ExternalID: "C0INFRA01:1700000010.000100", OccurredAt: now.Add(-2 * time.Hour),
			Actor: "alice", ActorCanonical: "alice@example.com",
			ContextPrefix: "Slack message in #eng-infra",
			Body:          "Decision in eng-infra: keep Qdrant collection on 5 logical shards with 2 replicas per shard.",
			Scope:         events.ScopeChannel("C0INFRA01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0INFRA01",
	})
	add(evalDoc{
		key: "chan_product_qdrant",
		event: events.Event{
			Source: "slack", ExternalID: "C0PRODT01:1700000011.000100", OccurredAt: now.Add(-2 * time.Hour),
			Actor: "pm", ActorCanonical: "pm@example.com",
			ContextPrefix: "Slack message in #product",
			Body:          "Product roadmap note: Qdrant shard expansion budget is deferred to Q3 after launch.",
			Scope:         events.ScopeChannel("C0PRODT01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0PRODT01",
	})
	add(evalDoc{
		key: "chan_random_qdrant",
		event: events.Event{
			Source: "slack", ExternalID: "C0RANDM01:1700000012.000100", OccurredAt: now.Add(-2 * time.Hour),
			Actor: "bob", ActorCanonical: "bob@example.com",
			ContextPrefix: "Slack message in #random",
			Body:          "Haha named my sourdough starter Qdrant Shard Five today.",
			Scope:         events.ScopeChannel("C0RANDM01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0RANDM01",
	})
	add(evalDoc{
		key: "chan_secret_leak",
		event: events.Event{
			Source: "slack", ExternalID: "C0SECRT01:1700000013.000100", OccurredAt: now.Add(-2 * time.Hour),
			Actor: "sec", ActorCanonical: "sec@example.com",
			ContextPrefix: "Slack message in #security-private",
			Body:          "Secret incident key SEC-9999: rotated master signing key after audit.",
			Scope:         events.ScopeChannel("C0SECRT01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0SECRT01",
	})
	add(evalDoc{
		key: "chan_discord_ops",
		event: events.Event{
			Source: "discord", ExternalID: "G1:D_OPS:1002", OccurredAt: now.Add(-2 * time.Hour),
			Actor: "ops", ActorCanonical: "discord_user:42", Title: "#ops-alerts",
			ContextPrefix: "Discord #ops-alerts in Prod Server",
			Body:          "Discord ops alert: Qdrant shard 3 replica resynced cleanly in 14 seconds.",
			Scope:         "discord-channel:D_OPS", Raw: json.RawMessage(`{}`),
		},
	})

	// --- Bucket 6 targets: Fresh unembedded events (exist in Postgres only, not Qdrant yet) ---
	add(evalDoc{
		key:        "fresh_unembedded_1",
		unembedded: true,
		event: events.Event{
			Source: "slack", ExternalID: "C0INCID01:1700000099.000100", OccurredAt: now.Add(-1 * time.Minute),
			Actor: "oncall", ActorCanonical: "oncall@example.com",
			ContextPrefix: "Slack message in #incidents",
			Body:          "Live alert INC-7741: HTTP 503 burst on skipper-east caused by TLS cert mismatch.",
			Scope:         events.ScopeChannel("C0INCID01"), Raw: json.RawMessage(`{}`),
		},
		slackChan: "C0INCID01",
	})
	add(evalDoc{
		key:        "fresh_unembedded_2",
		unembedded: true,
		event: events.Event{
			Source: "linear", ExternalID: "lin-fresh-2", OccurredAt: now.Add(-1 * time.Minute),
			Actor: "alice", ActorCanonical: "alice@example.com", Title: "PLAT-9091 Fix Redis failover timeout",
			ContextPrefix: "Linear issue PLAT-9091",
			Body:          "Just filed PLAT-9091 for Redis sentinel failover timeout during AZ maintenance.",
			Scope:         events.ScopeInternal, Raw: json.RawMessage(`{}`),
		},
	})

	// --- Realistic background distractors (~95 docs across Slack, Discord, Zendesk, Sessions, Notion, Linear) ---
	distractorTemplates := []struct {
		source string
		chanID string
		scope  string
		body   string
	}{
		{"slack", "C0RANDM01", events.ScopeChannel("C0RANDM01"), "Anyone grabbing lunch near the ferry building? Also saw a minor deploy error earlier but it self-healed."},
		{"slack", "C0PRODT01", events.ScopeChannel("C0PRODT01"), "Weekly product sync: customer onboarding dashboard metrics look great, no billing blockers this sprint."},
		{"slack", "C0INFRA01", events.ScopeChannel("C0INFRA01"), "Routine cluster node rotation finished across us-east-2a with zero pod evictions and healthy memory utilization."},
		{"slack", "C0INCID01", events.ScopeChannel("C0INCID01"), "False alarm on latency alert; upstream CDN had a 20-second hiccup and recovered automatically without paging."},
		{"discord", "", "discord-channel:D_OPS", "Scheduled nightly backup verified checksums for all postgres databases and uploaded manifests to s3."},
		{"agent_session", "", events.ScopeInternal, "Refactored unit tests in internal/adminui to speed up template rendering and remove flaky sleep timers."},
		{"zendesk", "", events.ScopeZendesk, "User asked how to export their workspace audit log CSV; pointed them to the documentation guide."},
		{"notion", "", events.ScopeInternal, "Q4 engineering planning notes covering hiring goals, team offsites, and quarterly OKR check-ins."},
		{"linear", "", events.ScopeInternal, "Clean up unused CSS variables in admin sidebar stylesheet and standardize button spacing."},
		{"markdown", "", events.ScopeInternal, "Contributor style guide: prefer table-driven Go tests and concise error messages without redundant prefixes."},
	}
	for i := 0; i < 95; i++ {
		tpl := distractorTemplates[i%len(distractorTemplates)]
		extID := fmt.Sprintf("dist-%s-%d", tpl.source, i)
		if tpl.chanID != "" {
			extID = fmt.Sprintf("%s:1700001%03d.000100", tpl.chanID, i)
		} else if tpl.source == "discord" {
			extID = fmt.Sprintf("G1:D_OPS:9%03d", i)
		} else if tpl.source == "agent_session" {
			extID = fmt.Sprintf("dist-sess-%d:session", i)
		}
		add(evalDoc{
			key: fmt.Sprintf("dist_%d", i),
			event: events.Event{
				Source: tpl.source, ExternalID: extID,
				OccurredAt:    now.Add(-time.Duration(30+i) * time.Hour),
				Actor:         fmt.Sprintf("user%d", i%10),
				ActorCanonical: fmt.Sprintf("user%d@example.com", i%10),
				Title:         fmt.Sprintf("Background item %d", i),
				ContextPrefix: fmt.Sprintf("%s background %d", tpl.source, i),
				Body:          fmt.Sprintf("%s (ref batch %d, cluster status nominal, error rate low).", tpl.body, i),
				Scope:         tpl.scope,
				Raw:           json.RawMessage(`{}`),
			},
			slackChan: tpl.chanID,
		})
	}

	return docs, slackChans, discordFinder
}

func buildEvalQueries() []evalQuery {
	return []evalQuery{
		// Bucket 1: Pure semantic paraphrase (ZERO or near-zero lexical overlap!)
		{bucket: "1_semantic", name: "pool_exhaustion", question: "database connection starvation under heavy traffic", wantKeys: []string{"sem_pgxpool"}},
		{bucket: "1_semantic", name: "zero_downtime_deploy", question: "safe rolling upgrade without dropping active work", wantKeys: []string{"sem_rollout"}},
		{bucket: "1_semantic", name: "sso_browser_auth", question: "how web OIDC login verifies tokens", wantKeys: []string{"sem_oidc"}},
		{bucket: "1_semantic", name: "double_billed_customer", question: "client paid twice for yearly subscription refund", wantKeys: []string{"sem_billing"}},
		{bucket: "1_semantic", name: "cert_renewal", question: "expiring TLS certificate replacement schedule", wantKeys: []string{"sem_tls"}},
		{bucket: "1_semantic", name: "api_throttling", question: "preventing upstream quota burst rejections with retries", wantKeys: []string{"sem_ratelimit"}},
		{bucket: "1_semantic", name: "scanned_pdf_ocr", question: "how short-text PDF pages get sent to OCR", wantKeys: []string{"sem_pdf"}},
		{bucket: "1_semantic", name: "acl_isolation", question: "stopping private room data from leaking across permissions", wantKeys: []string{"sem_privacy"}},

		// Bucket 2: Exact identifiers & error codes
		{bucket: "2_exact_id", name: "PLA-1337", question: "PLA-1337", wantKeys: []string{"id_pla1337"}},
		{bucket: "2_exact_id", name: "SQLSTATE_40P01", question: "SQLSTATE 40P01", wantKeys: []string{"id_40p01"}},
		{bucket: "2_exact_id", name: "SQLSTATE_22P05", question: "SQLSTATE 22P05", wantKeys: []string{"id_22p05"}},
		{bucket: "2_exact_id", name: "DIDEROT_AUTH_MODE", question: "DIDEROT_AUTH_MODE", wantKeys: []string{"id_auth_mode"}},
		{bucket: "2_exact_id", name: "pcr_hostname", question: "pcr.beyond.svc.cluster.local", wantKeys: []string{"id_pcr_host"}},
		{bucket: "2_exact_id", name: "session_push_path", question: "/v1/ingest/agent-sessions", wantKeys: []string{"id_ingest_path"}},
		{bucket: "2_exact_id", name: "handleExpandChunk", question: "handleExpandChunk", wantKeys: []string{"id_expand_fn"}},
		{bucket: "2_exact_id", name: "ENG-842", question: "ENG-842", wantKeys: []string{"id_expand_fn"}},
		{bucket: "2_exact_id", name: "qdrant_v1.20.4", question: "v1.20.4", wantKeys: []string{"id_qdrant_ver"}},
		{bucket: "2_exact_id", name: "C04H86YDG95", question: "C04H86YDG95", wantKeys: []string{"id_bot_alerts"}},

		// Bucket 3: Conversational / mixed engineering questions (identifiers + extra words not in doc!)
		{bucket: "3_mixed", name: "pla1337_conversational", question: "why did we switch away from IRSA in PLA-1337 for production?", wantKeys: []string{"id_pla1337"}},
		{bucket: "3_mixed", name: "40p01_conversational", question: "what caused SQLSTATE 40P01 during the recent overnight job?", wantKeys: []string{"id_40p01"}},
		{bucket: "3_mixed", name: "22p05_conversational", question: "how did we fix the SQLSTATE 22P05 unicode failure on discord?", wantKeys: []string{"id_22p05"}},
		{bucket: "3_mixed", name: "auth_mode_loopback", question: "what happens if DIDEROT_AUTH_MODE is set to none on a non-loopback bind?", wantKeys: []string{"id_auth_mode"}},
		{bucket: "3_mixed", name: "pcr_mcp_timeout", question: "what timeout does the pcr.beyond.svc.cluster.local MCP server use?", wantKeys: []string{"id_pcr_host"}},
		{bucket: "3_mixed", name: "expand_chunk_scope", question: "does handleExpandChunk enforce readable scopes in ENG-842?", wantKeys: []string{"id_expand_fn"}},
		{bucket: "3_mixed", name: "gomemlimit_backfill", question: "why was GOMEMLIMIT bumped to 3GiB for backfill goroutines?", wantKeys: []string{"id_gomemlimit"}},
		{bucket: "3_mixed", name: "bot_alerts_pagerduty", question: "where do PagerDuty investigations post in C04H86YDG95?", wantKeys: []string{"id_bot_alerts"}},

		// Bucket 4: Deep-section long documents (fact buried >4000 runes in, under specific heading!)
		{bucket: "4_deep_doc", name: "failover_script", question: "Advisory Lock Failover Procedure force-standby-promote.sh confirm-quorum", wantKeys: []string{"deep_failover"}},
		{bucket: "4_deep_doc", name: "failover_wait", question: "Emergency Lease Release wait 45 seconds standby takeover", wantKeys: []string{"deep_failover"}},
		{bucket: "4_deep_doc", name: "quant_oversampling", question: "Qdrant Scalar Quantization Tuning oversampling 2.0 rescore true", wantKeys: []string{"deep_quantization"}},
		{bucket: "4_deep_doc", name: "refund_code", question: "Annual Invoice Refund Policy FIN-PRORATE-9 NetSuite", wantKeys: []string{"deep_refund"}},
		{bucket: "4_deep_doc", name: "proxy_cidr", question: "Trusted Proxy Header Verification DIDEROT_TRUSTED_PROXY_CIDRS RemoteAddr", wantKeys: []string{"deep_proxy"}},

		// Bucket 5: Channel-scoped queries (target specific channel amidst same-topic messages in other channels)
		{bucket: "5_channel", name: "slack_eng_infra_name", question: "Qdrant shard decision", channels: []string{"#eng-infra"}, wantKeys: []string{"chan_infra_qdrant"}},
		{bucket: "5_channel", name: "slack_product_name", question: "Qdrant shard budget roadmap", channels: []string{"product"}, wantKeys: []string{"chan_product_qdrant"}},
		{bucket: "5_channel", name: "slack_random_id", question: "Qdrant shard", channels: []string{"C0RANDM01"}, wantKeys: []string{"chan_random_qdrant"}},
		{bucket: "5_channel", name: "discord_ops_alerts", question: "Qdrant shard replica resynced", channels: []string{"#ops-alerts"}, wantKeys: []string{"chan_discord_ops"}},

		// Bucket 6: Multi-source fairness & fresh unembedded events
		{bucket: "6_fair_fresh", name: "small_source_markdown", question: "DIDEROT_AUTH_MODE loopback listener", wantKeys: []string{"id_auth_mode"}},
		{bucket: "6_fair_fresh", name: "small_source_linear", question: "PLA-1337 Pod Identity RDS", wantKeys: []string{"id_pla1337"}},
		{bucket: "6_fair_fresh", name: "small_source_zendesk", question: "Stripe annual renewal refund receipt", wantKeys: []string{"sem_billing"}},
		{bucket: "6_fair_fresh", name: "fresh_unembedded_inc", question: "INC-7741 skipper-east HTTP 503", wantKeys: []string{"fresh_unembedded_1"}},
		{bucket: "6_fair_fresh", name: "fresh_unembedded_plat", question: "PLAT-9091 Redis sentinel failover", wantKeys: []string{"fresh_unembedded_2"}},
	}
}

type bucketStats struct {
	count      int
	recall5    float64
	recall10   float64
	mrr10      float64
	ndcg10     float64
	latencies  []float64
	missedList []string
}

func TestRetrievalEvalBenchmark(t *testing.T) {
	pool, store, _ := setupWorld(t)
	ctx := context.Background()
	emb := &conceptEmbedder{dim: store.Dimensions(), id: "eval:concept:v1"}

	docs, slackChans, discordFinder := buildEvalCorpus()

	// Seed Slack channel directory info.
	for id, name := range slackChans {
		if _, err := pool.Exec(ctx, `INSERT INTO slack_channel_info (channel_id, name, is_private) VALUES ($1, $2, $3)`,
			id, name, id == "C0SECRT01"); err != nil {
			t.Fatalf("seed slack_channel_info %s: %v", id, err)
		}
	}

	sink := events.NewDBSink(pool, prometheus.NewRegistry())
	keyByEventID := make(map[int64]string, len(docs))
	for _, d := range docs {
		res, err := sink.Upsert(ctx, d.event)
		if err != nil {
			t.Fatalf("upsert %s: %v", d.key, err)
		}
		keyByEventID[res.EventID] = d.key
		if d.slackChan != "" {
			if _, err := pool.Exec(ctx, `
				INSERT INTO slack_message_details (event_id, channel_id, thread_ts, is_edit, occurred_at)
				VALUES ($1, $2, NULL, false, $3)`,
				res.EventID, d.slackChan, d.event.OccurredAt); err != nil {
				t.Fatalf("slack_message_details %s: %v", d.key, err)
			}
		}
		if d.unembedded {
			continue
		}
		rows, err := pool.Query(ctx,
			`SELECT id, content, COALESCE(context_prefix, '') FROM event_chunks WHERE event_id = $1 ORDER BY chunk_idx`,
			res.EventID)
		if err != nil {
			t.Fatalf("select chunks %s: %v", d.key, err)
		}
		var ids []uint64
		var texts []string
		for rows.Next() {
			var cid int64
			var content, prefix string
			if err := rows.Scan(&cid, &content, &prefix); err != nil {
				t.Fatalf("scan chunk: %v", err)
			}
			ids = append(ids, uint64(cid))
			if prefix != "" {
				texts = append(texts, prefix+"\n\n"+content)
			} else {
				texts = append(texts, content)
			}
		}
		rows.Close()
		vecs, err := emb.Embed(ctx, texts)
		if err != nil {
			t.Fatalf("embed %s: %v", d.key, err)
		}
		pts := make([]qdrantstore.Point, len(ids))
		for i, cid := range ids {
			pts[i] = qdrantstore.Point{
				ID: cid, Vector: vecs[i], EventID: res.EventID,
				Source: d.event.Source, ActorID: d.event.ActorID,
				ActorCanonical: d.event.ActorCanonical, ThreadID: d.event.ThreadID,
				OccurredAt: d.event.OccurredAt, Scope: d.event.Scope,
			}
		}
		if err := store.Upsert(ctx, pts); err != nil {
			t.Fatalf("qdrant upsert %s: %v", d.key, err)
		}
	}

	retr := NewRetriever(pool, emb, store, nil)
	retr.SetChannelFinder(discordFinder)

	allowedScopes := []string{
		events.ScopePublic,
		events.ScopeInternal,
		events.ScopeZendesk,
		events.ScopeChannel("C0INFRA01"),
		events.ScopeChannel("C0INCID01"),
		events.ScopeChannel("C0PRODT01"),
		events.ScopeChannel("C0RANDM01"),
		"discord-channel:D_OPS",
		// Note: C0SECRT01 deliberately omitted to verify ACL isolation.
	}

	queries := buildEvalQueries()
	stats := make(map[string]*bucketStats)
	var buckets []string

	for _, q := range queries {
		bs, ok := stats[q.bucket]
		if !ok {
			bs = &bucketStats{}
			stats[q.bucket] = bs
			buckets = append(buckets, q.bucket)
		}
		bs.count++

		topK := q.topK
		if topK == 0 {
			topK = 10
		}
		start := time.Now()
		res, err := retr.Retrieve(ctx, Request{
			Question: q.question,
			Filters: Filters{
				Sources:       q.sources,
				Channels:      q.channels,
				AllowedScopes: allowedScopes,
			},
			TopK: topK,
		})
		elapsedMS := float64(time.Since(start).Microseconds()) / 1000.0
		bs.latencies = append(bs.latencies, elapsedMS)
		if err != nil {
			t.Fatalf("query %s/%s failed: %v", q.bucket, q.name, err)
		}

		// Verify ACL invariant: C0SECRT01 must NEVER appear in any result.
		for _, h := range res.Hits {
			if keyByEventID[h.EventID] == "chan_secret_leak" {
				t.Fatalf("ACL LEAK on %s/%s: returned secret channel event", q.bucket, q.name)
			}
		}

		wantSet := make(map[string]bool, len(q.wantKeys))
		for _, k := range q.wantKeys {
			wantSet[k] = true
		}

		bestRank := 0
		hits5 := 0
		hits10 := 0
		dcg10 := 0.0
		for idx, h := range res.Hits {
			if idx >= 10 {
				break
			}
			k := keyByEventID[h.EventID]
			if wantSet[k] {
				if bestRank == 0 {
					bestRank = idx + 1
				}
				if idx < 5 {
					hits5++
				}
				hits10++
				dcg10 += 1.0 / math.Log2(float64(idx+2))
			}
		}
		idcg10 := 0.0
		for i := 0; i < len(q.wantKeys) && i < 10; i++ {
			idcg10 += 1.0 / math.Log2(float64(i+2))
		}
		bs.recall5 += float64(hits5) / float64(len(q.wantKeys))
		bs.recall10 += float64(hits10) / float64(len(q.wantKeys))
		if bestRank > 0 {
			bs.mrr10 += 1.0 / float64(bestRank)
			if bestRank > 1 {
				var topKeys []string
				for i := 0; i < len(res.Hits) && i < 3; i++ {
					topKeys = append(topKeys, fmt.Sprintf("%s(%.3f)", keyByEventID[res.Hits[i].EventID], res.Hits[i].Score))
				}
				t.Logf("  [RANK %d] %s/%s q=%q top3=%v", bestRank, q.bucket, q.name, q.question, topKeys)
			}
		} else {
			bs.missedList = append(bs.missedList, q.name)
		}
		if idcg10 > 0 {
			bs.ndcg10 += dcg10 / idcg10
		}
	}

	sort.Strings(buckets)
	var totalCount int
	var totalR5, totalR10, totalMRR, totalNDCG float64
	t.Logf("%-14s | %3s | %8s | %8s | %8s | %8s | %8s | %s",
		"BUCKET", "N", "Rec@5", "Rec@10", "MRR@10", "nDCG@10", "p50 ms", "MISSED")
	t.Logf("%s", strings.Repeat("-", 95))
	for _, b := range buckets {
		bs := stats[b]
		n := float64(bs.count)
		sort.Float64s(bs.latencies)
		p50 := bs.latencies[len(bs.latencies)/2]
		t.Logf("%-14s | %3d | %8.3f | %8.3f | %8.3f | %8.3f | %8.2f | %s",
			b, bs.count, bs.recall5/n, bs.recall10/n, bs.mrr10/n, bs.ndcg10/n, p50, strings.Join(bs.missedList, ","))
		totalCount += bs.count
		totalR5 += bs.recall5
		totalR10 += bs.recall10
		totalMRR += bs.mrr10
		totalNDCG += bs.ndcg10
	}
	tn := float64(totalCount)
	t.Logf("%s", strings.Repeat("-", 95))
	t.Logf("%-14s | %3d | %8.3f | %8.3f | %8.3f | %8.3f |",
		"OVERALL", totalCount, totalR5/tn, totalR10/tn, totalMRR/tn, totalNDCG/tn)

	// Hard regression gates:
	//   - Zero semantic regression on pure paraphrase queries (1_semantic)
	//   - High overall recall and ranking quality across all 6 buckets
	if sem := stats["1_semantic"]; sem.mrr10/float64(sem.count) < 1.0 {
		t.Fatalf("semantic regression: 1_semantic MRR@10 = %.3f, want 1.000", sem.mrr10/float64(sem.count))
	}
	if totalR5/tn < 0.95 {
		t.Fatalf("overall Rec@5 = %.3f, want >= 0.950", totalR5/tn)
	}
	if totalMRR/tn < 0.90 {
		t.Fatalf("overall MRR@10 = %.3f, want >= 0.900", totalMRR/tn)
	}
}
