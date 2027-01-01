// Package retrieve is the shared core for /v1/retrieve (raw hits)
// and /v1/ask (hits -> LLM synthesis). Same pipeline: embed the
// question, search qdrant, dedup by event_id, dereference chunk
// content from Postgres.
//
// No rerank — a qwen3-reranker middle stage was designed but never
// built. We ship
// plain cosine + dedup so we get a fast feedback loop on whether
// retrieval quality is passable at all.
package retrieve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bluesky-social/diderot/internal/embedder"
	"github.com/bluesky-social/diderot/internal/events"
	"github.com/bluesky-social/diderot/internal/qdrantstore"
)

// Request is the structured input to Retrieve. Nothing here is
// HTTP-specific; the HTTP endpoint wraps this, the MCP tool wraps this,
// a future Agent SDK wrapper would also wrap this.
type Request struct {
	Question string
	Filters  Filters
	// TopK is the number of fully-dereferenced results to return: from the
	// one source Filters.Sources names (20 if unset), or from each source
	// when it names several or none (EachSourceDefault if unset, and
	// EachSourceMax at most).
	TopK int
}

// A search of several sources, or of all of them, ranks each source on its
// own and returns the best few of each. Ranked together, the large sources
// take every place: of 40 events from two small sources that answers had
// cited, one search across everything returned 2 in its top 20, and the same
// question put to the event's own source returned 31 in its top 5.
const (
	EachSourceDefault = 5
	EachSourceMax     = 10
	// staleHeadroom is how many candidates beyond top_k are read for each
	// source, to replace those whose event is gone by the time it is read.
	// Points outlive their events only briefly, so a few is plenty.
	staleHeadroom = 10
)

// Filters mirrors qdrantstore.SearchFilters but lives in its own
// type so upstream callers don't have to import qdrantstore.
// Fields map 1:1; zero values mean "no constraint."
type Filters struct {
	Sources []string
	Actors  []string
	// Channels restricts the search to messages of these Slack or Discord
	// channels, each given as a name (with or without '#'), a channel ID,
	// or a channel or message URL. Resolved against AllowedScopes via the
	// same visibility rules as List: an unauthorized channel fails with
	// ErrListChannelNotFound identically to an unknown channel.
	Channels       []string
	OccurredAfter  time.Time
	OccurredBefore time.Time
	// AllowedScopes is the visibility boundary for this retrieval.
	// Empty/nil =
	// no access. Non-empty =
	// only events whose scope is in the set are returned —
	// enforced both in the qdrant pre-ANN filter and in the SQL
	// dereference (belt-and-suspenders; a stale qdrant payload
	// must not leak through the SQL leg). Set server-side by the
	// ask layer from the invocation context; never
	// model-controlled.
	AllowedScopes []string
	// ExcludeConversations leaves whole conversations out of the result.
	// The ask layer sets it to the conversation it is answering, which is
	// never evidence for its own answer; earlier conversations, earlier
	// askings of the same question among them, are not affected. Never
	// model-controlled.
	ExcludeConversations []Conversation
}

// Conversation names one conversation in a source by the thread_id its
// events share. The event that opened it carries that key as its
// external_id instead (a Slack thread's first message has no thread_id of
// its own until it is replied to), so both are matched.
type Conversation struct {
	Source   string
	ThreadID string
}

// conversationKeys splits conversations into the parallel source and key
// arrays the exclusion queries unnest.
func conversationKeys(conversations []Conversation) (sources, keys []string) {
	for _, c := range conversations {
		if c.Source == "" || c.ThreadID == "" {
			continue
		}
		sources = append(sources, c.Source)
		keys = append(keys, c.ThreadID)
	}
	return sources, keys
}

// conversationChunkIDs returns the chunks of every event in conversations.
// It is read on each search, not once per turn, because the conversation
// being answered grows while it is answered.
func (r *Retriever) conversationChunkIDs(ctx context.Context, conversations []Conversation) ([]uint64, error) {
	sources, keys := conversationKeys(conversations)
	if len(keys) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT c.id
		  FROM unnest($1::text[], $2::text[]) AS x(source, key)
		  JOIN events e ON e.source = x.source AND e.external_id = x.key
		  JOIN event_chunks c ON c.event_id = e.id
		UNION
		SELECT c.id
		  FROM unnest($1::text[], $2::text[]) AS x(source, key)
		  JOIN events e ON e.source = x.source AND e.thread_id = x.key
		  JOIN event_chunks c ON c.event_id = e.id`, sources, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uint64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, uint64(id))
	}
	return ids, rows.Err()
}

// Hit is one retrieval result after dedup + dereference.
type Hit struct {
	EventID int64 `json:"event_id"`
	// ExternalID is the source-side stable id (e.g. for slack:
	// "C123:1700000000.000100"). Used as part of the citation
	// dedup key when the answering layer needs to collapse multiple
	// retrieve calls into a single citation list.
	ExternalID     string    `json:"external_id"`
	ChunkID        uint64    `json:"chunk_id"`
	Score          float32   `json:"score"`
	Source         string    `json:"source"`
	Actor          string    `json:"actor,omitempty"`
	ActorCanonical string    `json:"actor_canonical,omitempty"`
	ActorID        string    `json:"actor_id,omitempty"`
	ThreadID       string    `json:"thread_id,omitempty"`
	OccurredAt     time.Time `json:"occurred_at"`
	Title          string    `json:"title,omitempty"`
	URL            string    `json:"url,omitempty"`
	// Content is the matched chunk's text (not the full event body).
	// The embedder scored on this specific slice; showing it lets
	// the operator or LLM verify the match.
	Content string `json:"content"`
	// ChunkCount is how many chunks the parent event has in total.
	// Useful when the synthesizer wants to decide whether to
	// expand to the full body.
	ChunkCount int `json:"chunk_count,omitempty"`
	// Kind is the chunk's provenance: "text" (the message/page body as
	// written), "image_caption" (VLM description of an attached image),
	// or "document_text" (text extracted from an attached document).
	//
	// Load-bearing for attribution, not cosmetic. Without it, text
	// extracted from an attached PDF is indistinguishable from words the
	// poster typed, so the answering layer will attribute a document's
	// contents to whoever shared it — "Chester said retention is 18
	// months" when Chester attached someone else's contract.
	Kind string `json:"kind,omitempty"`
	// DocumentFilename / DocumentPageCount are populated only for
	// document_text chunks, so a citation can name the source document.
	DocumentFilename  string `json:"document_filename,omitempty"`
	DocumentPageCount int    `json:"document_page_count,omitempty"`
	// Empty for non-document chunks.
	DocumentCompleteness   string `json:"document_completeness,omitempty"`
	DocumentIncompleteWhy  string `json:"document_incomplete_reason,omitempty"`
	DocumentPagesExtracted int    `json:"document_pages_extracted,omitempty"`
	// ChannelName is the human-readable slack channel for slack
	// hits (e.g. "eng-platform"). Empty for non-slack sources and
	// for slack hits whose channel hasn't been directory-cached
	// yet. The model lifts this into rendered output —
	// without it, slack citations read as raw channel IDs from the
	// permalink ("C0EXAMPLE12"), which the model is prone to
	// hallucinating into friendly-but-wrong names like "#network".
	ChannelName string `json:"channel_name,omitempty"`
}

// ErrNotSetUp is a search asked before an administrator has chosen the
// embedding model. List, which reads Postgres alone, works without one.
var ErrNotSetUp = errors.New("search is not set up yet: an administrator chooses the embedding model on the Models page")

// vectors is the embedding model and the collection its vectors are in.
type vectors struct {
	embedder embedder.Embedder
	store    *qdrantstore.Store
}

// Retriever wires the dependencies once and exposes Retrieve.
// Safe for concurrent use.
type Retriever struct {
	pool *pgxpool.Pool
	// vectors is nil until SetVectors gives it the embedding model.
	vectors atomic.Pointer[vectors]
	logger  *slog.Logger

	// channelFinder resolves list channel entries of sources other than
	// Slack; nil (or an unset pointer) knows none. atomic.Pointer, like
	// vectors above, because SetChannelFinder can be called again after
	// construction while List reads this concurrently from live serving.
	channelFinder atomic.Pointer[ChannelFinder]
	metrics       atomic.Pointer[Metrics]

	// overfetch is the number of chunks pulled from qdrant before
	// dedup. 100 matches the design doc. A higher number means
	// better chance of covering diverse events when a handful of
	// big threads dominate; lower means smaller qdrant response +
	// SQL dereference. 100 is comfortably small either way.
	overfetch uint64
}

// SetMetrics attaches a Prometheus sink to the Retriever. Safe to call at
// startup or in tests; a nil pointer disables metrics.
func (r *Retriever) SetMetrics(m *Metrics) {
	r.metrics.Store(m)
}

// NewRetriever wires a Retriever. A nil emb or store leaves search off
// until SetVectors; nil logger OK.
func NewRetriever(
	pool *pgxpool.Pool,
	emb embedder.Embedder,
	store *qdrantstore.Store,
	logger *slog.Logger,
) *Retriever {
	if logger == nil {
		logger = slog.Default()
	}
	r := &Retriever{pool: pool, logger: logger, overfetch: 100}
	r.SetVectors(emb, store)
	return r
}

// SetVectors makes Retrieve embed questions with emb and search store, the
// collection emb's vectors are in, from the next call on. A nil emb or
// store turns search off.
func (r *Retriever) SetVectors(emb embedder.Embedder, store *qdrantstore.Store) {
	if emb == nil || store == nil {
		r.vectors.Store(nil)
		return
	}
	r.vectors.Store(&vectors{embedder: emb, store: store})
}

// Result bundles the hits + the stages' individual timings so
// dashboards and debugging tools can surface where latency lives.
type Result struct {
	Hits    []Hit            `json:"hits"`
	Latency LatencyBreakdown `json:"latency"`
	// EmbedModelID is what produced the query vector — useful for
	// an operator double-checking cross-embedder routing once we
	// have more than one embedder.
	EmbedModelID string `json:"embed_model_id,omitempty"`
	// NextCursor is set by List when more rows match beyond this
	// page: an opaque token to pass as ListRequest.Cursor (same
	// filters) for the next page. Empty = no more pages. Never set
	// by Retrieve — vector search has no stable enumeration order
	// to resume.
	NextCursor string `json:"next_cursor,omitempty"`
}

type LatencyBreakdown struct {
	EmbedMS       int64 `json:"embed_ms"`
	SearchMS      int64 `json:"search_ms"`
	LexicalMS     int64 `json:"lexical_ms,omitempty"`
	DereferenceMS int64 `json:"dereference_ms"`
	TotalMS       int64 `json:"total_ms"`
}

// Retrieve runs hybrid dense (Qdrant) + lexical (Postgres FTS) retrieval fused
// with Reciprocal Rank Fusion, then dereferences the winning chunks from
// Postgres. Errors surface as-is — callers decide whether to 500 or fall back
// to a degraded response.
func (r *Retriever) Retrieve(ctx context.Context, req Request) (*Result, error) {
	if req.Question == "" {
		return nil, errors.New("retrieve: empty question")
	}
	req.Filters.Sources = trimFilterValues(req.Filters.Sources)
	req.Filters.Actors = trimFilterValues(req.Filters.Actors)
	req.Filters.Channels = trimFilterValues(req.Filters.Channels)

	v := r.vectors.Load()
	if v == nil {
		r.metrics.Load().observeRetrieve("error", 0, 0, 0, 0, 0, "", 0, 0, 0)
		return nil, ErrNotSetUp
	}

	resolvedChannels, err := r.resolveListChannels(ctx, req.Filters.Channels, req.Filters.AllowedScopes)
	if err != nil {
		r.metrics.Load().observeRetrieve("error", 0, 0, 0, 0, 0, "", 0, 0, 0)
		return nil, err
	}

	effectiveScopes := events.ReadableScopes(req.Filters.AllowedScopes)
	effectiveSources := req.Filters.Sources
	if len(req.Filters.Channels) > 0 {
		// Narrow scopes to the exact resolved channels (every Slack and Discord
		// channel carries its own channel scope in both Postgres and Qdrant).
		effectiveScopes = channelScopes(resolvedChannels)
		// Infer/intersect sources from the resolved channels so searching one
		// Slack channel with sources unset acts as a single-source search
		// (default top_k=20 rather than EachSourceDefault=5).
		chanSources := channelSources(resolvedChannels)
		if len(effectiveSources) == 0 {
			effectiveSources = chanSources
		} else {
			filtered := make([]string, 0, len(effectiveSources))
			for _, s := range effectiveSources {
				if slices.Contains(chanSources, s) {
					filtered = append(filtered, s)
				}
			}
			if len(filtered) == 0 {
				return &Result{EmbedModelID: v.embedder.ID()}, nil
			}
			effectiveSources = filtered
		}
	}

	eachSource := len(effectiveSources) != 1
	topK := req.TopK
	switch {
	case eachSource && topK <= 0:
		topK = EachSourceDefault
	case eachSource:
		topK = min(topK, EachSourceMax)
	case topK <= 0:
		topK = 20
	}

	total := time.Now()
	out := &Result{EmbedModelID: v.embedder.ID()}
	if len(effectiveScopes) == 0 {
		out.Latency.TotalMS = time.Since(total).Milliseconds()
		return out, nil
	}

	plan := buildLexicalPlan(req.Question)

	// Run the Postgres lexical leg in parallel with Embed + Qdrant dense search:
	// lexical does not depend on the query vector, so it typically finishes
	// before Embed returns over the network.
	var (
		wg        sync.WaitGroup
		lexHits   []lexicalHit
		lexErr    error
		lexDur    time.Duration
		rawHits   []qdrantstore.Hit
		denseErr  error
		embedDur  time.Duration
		searchDur time.Duration
	)

	const lexicalTimeout = 2 * time.Second

	wg.Add(1)
	go func() {
		defer wg.Done()
		lexCtx, cancel := context.WithTimeout(ctx, lexicalTimeout)
		defer cancel()
		t := time.Now()
		lexHits, lexErr = r.lexicalSearch(lexCtx, plan, req.Filters, resolvedChannels, effectiveScopes, effectiveSources, eachSource, int(r.overfetch))
		lexDur = time.Since(t)
	}()

	// Dense leg: Embed + Qdrant Search.
	t := time.Now()
	vecs, err := v.embedder.Embed(ctx, []string{req.Question})
	embedDur = time.Since(t)
	if err != nil {
		denseErr = fmt.Errorf("embed question: %w", err)
	} else if len(vecs) != 1 {
		denseErr = fmt.Errorf("embedder returned %d vectors, want 1", len(vecs))
	} else {
		t = time.Now()
		excluded, exErr := r.conversationChunkIDs(ctx, req.Filters.ExcludeConversations)
		if exErr != nil {
			denseErr = fmt.Errorf("resolve excluded conversations: %w", exErr)
		} else {
			filters := qdrantstore.SearchFilters{
				Sources:         effectiveSources,
				Actors:          req.Filters.Actors,
				OccurredAfter:   req.Filters.OccurredAfter,
				OccurredBefore:  req.Filters.OccurredBefore,
				AllowedScopes:   effectiveScopes,
				ExcludePointIDs: excluded,
			}
			if eachSource {
				rawHits, denseErr = v.store.SearchEachSource(ctx, vecs[0], filters, r.overfetch)
				if denseErr == nil {
					sort.SliceStable(rawHits, func(i, j int) bool { return rawHits[i].Score > rawHits[j].Score })
				}
			} else {
				rawHits, denseErr = v.store.Search(ctx, vecs[0], filters, r.overfetch)
			}
			if denseErr != nil {
				denseErr = fmt.Errorf("qdrant search: %w", denseErr)
			}
		}
		searchDur = time.Since(t)
	}

	wg.Wait()
	out.Latency.EmbedMS = embedDur.Milliseconds()
	out.Latency.SearchMS = searchDur.Milliseconds()
	out.Latency.LexicalMS = lexDur.Milliseconds()

	metrics := r.metrics.Load()
	lexOutcome := "ok"
	switch {
	case plan.primaryTSQuery == "":
		lexOutcome = "skipped"
	case errors.Is(lexErr, context.DeadlineExceeded):
		lexOutcome = "timeout"
	case lexErr != nil:
		lexOutcome = "error"
	}

	if denseErr != nil {
		metrics.observeRetrieve("error", time.Since(total), embedDur, searchDur, lexDur, 0, lexOutcome, 0, len(lexHits), 0)
		return nil, denseErr
	}
	if lexErr != nil {
		// Lexical degradation must never break retrieval when dense search succeeded.
		r.logger.Warn("retrieve: lexical search failed; continuing with dense hits", "err", lexErr)
		lexHits = nil
	}

	// Fuse dense + lexical candidates with Reciprocal Rank Fusion, deduped by event_id.
	deduped := fuseRRF(rawHits, lexHits, plan.hasIdentifiers, eachSource, topK)
	if len(deduped) == 0 {
		totalDur := time.Since(total)
		out.Latency.TotalMS = totalDur.Milliseconds()
		metrics.observeRetrieve("ok", totalDur, embedDur, searchDur, lexDur, 0, lexOutcome, len(rawHits), len(lexHits), 0)
		return out, nil
	}

	// Dereference — one SELECT with JOIN pulling chunk content + event metadata.
	t = time.Now()
	hits, err := r.dereference(ctx, deduped, effectiveScopes, resolvedChannels)
	derefDur := time.Since(t)
	if err != nil {
		metrics.observeRetrieve("error", time.Since(total), embedDur, searchDur, lexDur, derefDur, lexOutcome, len(rawHits), len(lexHits), len(deduped))
		return nil, fmt.Errorf("dereference: %w", err)
	}
	out.Latency.DereferenceMS = derefDur.Milliseconds()
	// hits are best first; keep each source's best topK of those that are
	// still there to be read.
	returned := map[string]int{}
	readable := hits[:0]
	for _, h := range hits {
		if returned[h.Source] >= topK {
			continue
		}
		returned[h.Source]++
		readable = append(readable, h)
	}
	out.Hits = readable
	totalDur := time.Since(total)
	out.Latency.TotalMS = totalDur.Milliseconds()
	metrics.observeRetrieve("ok", totalDur, embedDur, searchDur, lexDur, derefDur, lexOutcome, len(rawHits), len(lexHits), len(deduped))
	return out, nil
}

func channelScopes(ch listChannels) []string {
	scopes := make([]string, 0, len(ch.slack)+len(ch.others))
	for _, id := range ch.slack {
		s := events.ScopeChannel(id)
		if !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	for _, m := range ch.others {
		if !slices.Contains(scopes, m.Scope) {
			scopes = append(scopes, m.Scope)
		}
	}
	return scopes
}

func channelSources(ch listChannels) []string {
	var sources []string
	if len(ch.slack) > 0 {
		sources = append(sources, "slack")
	}
	for _, m := range ch.others {
		if !slices.Contains(sources, m.Source) {
			sources = append(sources, m.Source)
		}
	}
	return sources
}

// dereference executes a single SELECT pulling chunk content +
// parent event metadata for the supplied qdrant hits. Filters out
// deleted events. Durable Qdrant deletion is asynchronous, so a tombstoned
// row can briefly still have a live derived point.
//
// allowedScopes re-applies the visibility filter against the
// authoritative Postgres scope; an empty set matches nothing. The qdrant payload
// filter already excluded out-of-scope points, but the payload is
// a denormalized copy that can lag while a queued delta drains; the
// events.scope column is the source of truth and this clause is
// what guarantees no stale-payload leak.
func (r *Retriever) dereference(ctx context.Context, qHits []qdrantstore.Hit, allowedScopes []string, channels listChannels) ([]Hit, error) {
	// Preserve fused score ordering: SELECT ... WHERE id = ANY($1)
	// returns in arbitrary order, so we build an id-index map and
	// re-sort at the end.
	chunkIDs := make([]int64, len(qHits))
	scoreByChunk := make(map[uint64]float32, len(qHits))
	for i, h := range qHits {
		chunkIDs[i] = int64(h.ChunkID)
		scoreByChunk[h.ChunkID] = h.Score
	}

	// LEFT JOIN slack_message_details + slack_channel_info: only
	// matches when the event is a slack row. coalesce(ci.name, '')
	// gives '' for both non-slack events and slack events whose
	// channel hasn't been directory-cached yet. The channel name
	// is read live at query time so a channel rename reflects
	// within ~5min (next reconcile) without any backfill against
	// existing events rows.
	var sb strings.Builder
	sb.WriteString(`
		SELECT
			c.id,
			c.content,
			e.id, e.external_id, e.source,
			COALESCE(e.actor, ''),
			COALESCE(e.actor_canonical, ''),
			COALESCE(e.actor_id, ''),
			COALESCE(e.thread_id, ''),
			e.occurred_at,
			COALESCE(e.title, ''),
			COALESCE(e.url, ''),
			(SELECT count(*) FROM event_chunks WHERE event_id = e.id) AS chunk_count,
			COALESCE(ci.name, '') AS channel_name,
			c.kind,
			COALESCE(ed.filename, ''),
			COALESCE(ed.page_count, 0),
			CASE WHEN ed.id IS NULL THEN ''
			     WHEN ed.incomplete_reason IS NOT NULL THEN 'partial'
			     WHEN ed.rejected_reason IS NOT NULL THEN 'rejected'
			     ELSE 'complete' END,
			COALESCE(ed.incomplete_reason, ''),
			COALESCE(ed.pages_extracted, 0)
		FROM event_chunks c
		JOIN events e ON e.id = c.event_id
		LEFT JOIN slack_message_details d ON d.event_id = e.id AND e.source = 'slack'
		LEFT JOIN slack_channel_info ci ON ci.channel_id = d.channel_id
		LEFT JOIN event_documents ed ON ed.id = c.event_document_id
		WHERE c.id = ANY($1)
		  AND e.deleted = false AND e.scope = ANY($2)`)
	args := []any{chunkIDs, events.ReadableScopes(allowedScopes)}
	if len(channels.slack) > 0 || len(channels.others) > 0 {
		var match []string
		if len(channels.slack) > 0 {
			args = append(args, channels.slack)
			match = append(match, fmt.Sprintf("d.channel_id = ANY($%d)", len(args)))
		}
		if len(channels.others) > 0 {
			srcs := make([]string, 0, len(channels.others))
			pfxs := make([]string, 0, len(channels.others))
			for _, c := range channels.others {
				srcs = append(srcs, c.Source)
				pfxs = append(pfxs, c.ExternalIDPrefix)
			}
			args = append(args, srcs, pfxs)
			match = append(match, fmt.Sprintf(`EXISTS (
				SELECT 1 FROM unnest($%d::text[], $%d::text[]) AS ch(source, prefix)
				 WHERE e.source = ch.source AND starts_with(e.external_id, ch.prefix))`, len(args)-1, len(args)))
		}
		fmt.Fprintf(&sb, " AND (%s)", strings.Join(match, " OR "))
	}
	rows, err := r.pool.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("dereference query: %w", err)
	}
	defer rows.Close()

	out := make([]Hit, 0, len(qHits))
	for rows.Next() {
		var h Hit
		var chunkID int64
		if err := rows.Scan(
			&chunkID, &h.Content,
			&h.EventID, &h.ExternalID, &h.Source,
			&h.Actor, &h.ActorCanonical, &h.ActorID, &h.ThreadID, &h.OccurredAt,
			&h.Title, &h.URL,
			&h.ChunkCount,
			&h.ChannelName,
			&h.Kind,
			&h.DocumentFilename,
			&h.DocumentPageCount,
			&h.DocumentCompleteness,
			&h.DocumentIncompleteWhy,
			&h.DocumentPagesExtracted,
		); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		h.ChunkID = uint64(chunkID)
		h.Score = scoreByChunk[h.ChunkID]
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Re-sort by score desc to undo the arbitrary ANY() order.
	sort.Slice(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out, nil
}
