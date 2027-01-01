package retrieve

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bluesky-social/diderot/internal/qdrantstore"
)

// lexicalHit is one Postgres full-text candidate before RRF fusion.
type lexicalHit struct {
	ChunkID uint64
	EventID int64
	Source  string
	Rank    float32
}

// lexicalPlan holds the parsed Postgres tsquery expression(s) for a question.
type lexicalPlan struct {
	// primaryTSQuery is always run first (selective exact identifiers or
	// conjunctive prose terms). Empty when the question has no searchable terms.
	primaryTSQuery string
	// fallbackTSQuery is run only when primaryTSQuery produces fewer than
	// minPrimaryLexicalHits and the question has enough distinct prose terms
	// for selective 2-term conjunction pairs (never single-word OR).
	fallbackTSQuery string
	// rankTSQuery combines all extracted identifiers and prose terms for
	// ts_rank_cd scoring so documents matching more query facets rank higher.
	rankTSQuery string
	// hasIdentifiers reports whether the question named one or more explicit
	// technical identifiers (Linear keys, SQLSTATE codes, env vars, hostnames,
	// paths, camelCase symbols, version strings, or quoted phrases).
	hasIdentifiers bool
}

const (
	minPrimaryLexicalHits = 5
	maxIdentifierClauses  = 6
	maxPairwiseTerms      = 4
	rrfK                  = 60.0
	rrfDenseWeight        = 1.0
	rrfLexProseWeight     = 0.65
	rrfLexIDWeight        = 1.25
)

// englishStopwords mirrors Postgres's built-in english stopword list for the
// common conversational words we want to exclude before forming selective
// pairwise queries or counting distinctive prose terms.
var englishStopwords = map[string]struct{}{
	"a": {}, "about": {}, "above": {}, "after": {}, "again": {}, "against": {},
	"all": {}, "am": {}, "an": {}, "and": {}, "any": {}, "are": {}, "as": {},
	"at": {}, "be": {}, "because": {}, "been": {}, "before": {}, "being": {},
	"below": {}, "between": {}, "both": {}, "but": {}, "by": {}, "can": {},
	"could": {}, "did": {}, "do": {}, "does": {}, "doing": {}, "down": {},
	"during": {}, "each": {}, "few": {}, "for": {}, "from": {}, "further": {},
	"had": {}, "has": {}, "have": {}, "having": {}, "he": {}, "her": {},
	"here": {}, "hers": {}, "herself": {}, "him": {}, "himself": {}, "his": {},
	"how": {}, "i": {}, "if": {}, "in": {}, "into": {}, "is": {}, "it": {},
	"its": {}, "itself": {}, "just": {}, "me": {}, "more": {}, "most": {},
	"my": {}, "myself": {}, "no": {}, "nor": {}, "not": {}, "now": {}, "of": {},
	"off": {}, "on": {}, "once": {}, "only": {}, "or": {}, "other": {},
	"our": {}, "ours": {}, "ourselves": {}, "out": {}, "over": {}, "own": {},
	"same": {}, "she": {}, "should": {}, "so": {}, "some": {}, "such": {},
	"than": {}, "that": {}, "the": {}, "their": {}, "theirs": {}, "them": {},
	"themselves": {}, "then": {}, "there": {}, "these": {}, "they": {},
	"this": {}, "those": {}, "through": {}, "to": {}, "too": {}, "under": {},
	"until": {}, "up": {}, "very": {}, "was": {}, "we": {}, "were": {},
	"what": {}, "when": {}, "where": {}, "which": {}, "while": {}, "who": {},
	"whom": {}, "why": {}, "will": {}, "with": {}, "would": {}, "you": {},
	"your": {}, "yours": {}, "yourself": {}, "yourselves": {},
}

// buildLexicalPlan parses question into GIN-friendly Postgres tsquery specs.
//
// Technical identifiers (PLA-1337, SQLSTATE 40P01, DIDEROT_AUTH_MODE,
// handleExpandChunk, pcr.beyond.svc.cluster.local, /v1/ingest/agent-sessions,
// v1.20.4, quoted phrases) are extracted into high-precision phrase/token
// clauses so conversational filler words around an identifier never cause an
// AND-only tsquery to return zero hits.
//
// Pure natural-language questions run a fast conjunctive AND query first,
// falling back to selective 2-term conjunction pairs over the longest prose
// terms when the strict AND returns fewer than minPrimaryLexicalHits —
// avoiding the Postgres GIN Seq-Scan cliff of unconstrained single-word ORs.
func buildLexicalPlan(question string) lexicalPlan {
	q := strings.TrimSpace(question)
	if q == "" {
		return lexicalPlan{}
	}

	var idClauses []string
	seenID := map[string]struct{}{}
	addIDClause := func(clause string) {
		if clause == "" {
			return
		}
		if _, ok := seenID[clause]; ok {
			return
		}
		seenID[clause] = struct{}{}
		if len(idClauses) < maxIdentifierClauses {
			idClauses = append(idClauses, clause)
		}
	}

	// 1. Extract quoted phrases ("exact phrase") as adjacency clauses.
	rest := q
	for {
		i := strings.IndexByte(rest, '"')
		if i < 0 {
			break
		}
		j := strings.IndexByte(rest[i+1:], '"')
		if j < 0 {
			break
		}
		phrase := strings.TrimSpace(rest[i+1 : i+1+j])
		if c := phraseClause(phrase); c != "" {
			addIDClause(c)
		}
		rest = rest[:i] + " " + rest[i+1+j+1:]
	}

	// 2. Scan whitespace-delimited tokens for technical identifiers and prose.
	var proseTerms []string
	seenProse := map[string]struct{}{}
	addProse := func(tok string) {
		tok = strings.ToLower(tok)
		if len(tok) < 2 {
			return
		}
		if _, stop := englishStopwords[tok]; stop {
			return
		}
		if _, dup := seenProse[tok]; dup {
			return
		}
		seenProse[tok] = struct{}{}
		proseTerms = append(proseTerms, tok)
	}

	for _, rawTok := range strings.Fields(rest) {
		tok := trimTokenPunct(rawTok)
		if tok == "" {
			continue
		}
		if isTechnicalIdentifier(tok) {
			if c := identifierClause(tok); c != "" {
				addIDClause(c)
			}
			// Also split constituent parts into proseTerms for ranking context.
			forEachIdentifierPart(tok, addProse)
			continue
		}
		forEachIdentifierPart(tok, addProse)
	}

	var plan lexicalPlan
	if len(idClauses) > 0 {
		plan.hasIdentifiers = true
		plan.primaryTSQuery = strings.Join(idClauses, " | ")
		rankParts := append([]string(nil), idClauses...)
		for _, t := range proseTerms {
			rankParts = append(rankParts, quoteLexeme(t))
		}
		plan.rankTSQuery = strings.Join(rankParts, " | ")
		return plan
	}

	if len(proseTerms) == 0 {
		return lexicalPlan{}
	}

	// Natural-language query: strict AND first.
	quoted := make([]string, len(proseTerms))
	for i, t := range proseTerms {
		quoted[i] = quoteLexeme(t)
	}
	plan.primaryTSQuery = strings.Join(quoted, " & ")
	plan.rankTSQuery = strings.Join(quoted, " | ")

	// Pairwise 2-term conjunction fallback when there are >= 3 distinct prose
	// terms so one extra conversational word cannot wipe out recall.
	if len(proseTerms) >= 3 {
		ranked := append([]string(nil), proseTerms...)
		// Longer words are systematically more selective (higher IDF) in
		// engineering prose; stable sort preserves query order on ties.
		sort.SliceStable(ranked, func(i, j int) bool {
			return len(ranked[i]) > len(ranked[j])
		})
		if len(ranked) > maxPairwiseTerms {
			ranked = ranked[:maxPairwiseTerms]
		}
		var pairs []string
		for i := 0; i < len(ranked); i++ {
			for j := i + 1; j < len(ranked); j++ {
				pairs = append(pairs, "("+quoteLexeme(ranked[i])+" & "+quoteLexeme(ranked[j])+")")
			}
		}
		plan.fallbackTSQuery = strings.Join(pairs, " | ")
	}
	return plan
}

// trimTokenPunct strips surrounding prose punctuation while keeping internal
// identifier characters and a leading '/' on URL/file paths.
func trimTokenPunct(s string) string {
	s = strings.TrimLeftFunc(s, func(r rune) bool {
		if r == '/' {
			return false
		}
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	s = strings.TrimRightFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return s
}

// isTechnicalIdentifier detects engineering tokens that dense embeddings often
// dilute: ticket keys (PLA-1337), error codes (40P01), env/snake names
// (DIDEROT_AUTH_MODE), camelCase symbols (handleExpandChunk), hostnames
// (pcr.beyond.svc.cluster.local), paths (/v1/ingest/agent-sessions), and
// version/ID strings (v1.20.4, C04H86YDG95, 503).
func isTechnicalIdentifier(tok string) bool {
	if len(tok) < 2 {
		return false
	}
	var hasLetter, hasDigit, hasUpper, hasLower, hasCamel, hasSep bool
	prevLower := false
	for i, r := range tok {
		switch {
		case r >= 'A' && r <= 'Z':
			hasLetter = true
			hasUpper = true
			if prevLower {
				hasCamel = true
			}
			prevLower = false
		case r >= 'a' && r <= 'z':
			hasLetter = true
			hasLower = true
			prevLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
			prevLower = false
		case r == '_' || r == '/' || r == '.' || r == ':' || r == '@':
			if i > 0 || r == '/' {
				hasSep = true
			}
			prevLower = false
		case r == '-':
			// Hyphenated tokens are technical when paired with digits or uppercase
			// (PLA-1337, FIN-PRORATE-9, force-standby-promote.sh), not plain
			// English compounds like "zero-downtime" or "short-text".
			prevLower = false
		default:
			prevLower = false
		}
	}
	if hasSep && (hasLetter || hasDigit) {
		return true
	}
	if hasCamel {
		return true
	}
	if hasLetter && hasDigit {
		return true
	}
	// Long ALL_CAPS error/symbol constants (e.g. SQLSTATE, GOMEMLIMIT,
	// ECONNRESET, ETIMEDOUT). Short 2-6 letter acronyms like HTTP, OIDC,
	// JSON, GRPC, CSRF, AUTH are ordinary prose words, not unique IDs.
	if hasUpper && !hasLower && len(tok) >= 7 {
		return true
	}
	// Hyphenated all-caps or multi-hyphen CLI flags/scripts (e.g. --confirm-quorum
	// trimmed to confirm-quorum, or force-standby-promote).
	if strings.Count(tok, "-") >= 2 && hasLetter {
		return true
	}
	return false
}

// identifierClause converts one technical identifier into a tsquery clause
// matching how diderot_chunk_tsv indexes it.
func identifierClause(tok string) string {
	// If the token is a single camelCase / alphanumeric word with no separators
	// (e.g. "handleExpandChunk", "40P01", "C04H86YDG95", "GOMEMLIMIT"), match
	// its exact lowercased token directly.
	if !strings.ContainsAny(tok, "/._:@-") {
		clean := sanitizeLexeme(tok)
		if clean == "" {
			return ""
		}
		return quoteLexeme(clean)
	}
	// Separated identifier (PLA-1337, DIDEROT_AUTH_MODE, v1.20.4,
	// pcr.beyond.svc.cluster.local, /v1/ingest/agent-sessions):
	// build an adjacency phrase over its non-empty parts. Because
	// diderot_chunk_tsv indexes the separator-split form under 'english',
	// ('pla' <-> '1337') matches "PLA-1337" without Postgres's negative-int bug!
	parts := splitSeparatorParts(tok)
	var lexemes []string
	for _, p := range parts {
		p = sanitizeLexeme(p)
		if p == "" {
			continue
		}
		if _, stop := englishStopwords[p]; stop {
			continue
		}
		lexemes = append(lexemes, quoteLexeme(p))
	}
	if len(lexemes) == 0 {
		return ""
	}
	if len(lexemes) == 1 {
		return lexemes[0]
	}
	return "(" + strings.Join(lexemes, " <-> ") + ")"
}

func phraseClause(phrase string) string {
	parts := splitSeparatorParts(phrase)
	var lexemes []string
	for _, p := range parts {
		p = sanitizeLexeme(p)
		if p == "" {
			continue
		}
		if _, stop := englishStopwords[p]; stop {
			continue
		}
		lexemes = append(lexemes, quoteLexeme(p))
	}
	if len(lexemes) == 0 {
		return ""
	}
	if len(lexemes) == 1 {
		return lexemes[0]
	}
	return "(" + strings.Join(lexemes, " <-> ") + ")"
}

func forEachSeparatorPart(s string, fn func(part string)) {
	n := len(s)
	i := 0
	for i < n {
		// Skip non-alphanumeric separators.
		for i < n {
			b := s[i]
			if b < utf8.RuneSelf {
				if isASCIIAlnum(b) {
					break
				}
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(s[i:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				break
			}
			i += size
		}
		if i >= n {
			break
		}
		start := i
		for i < n {
			b := s[i]
			if b < utf8.RuneSelf {
				if !isASCIIAlnum(b) {
					break
				}
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(s[i:])
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				break
			}
			i += size
		}
		fn(s[start:i])
	}
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func splitSeparatorParts(s string) []string {
	var out []string
	forEachSeparatorPart(s, func(part string) {
		out = append(out, part)
	})
	return out
}

// forEachIdentifierPart splits separators and ASCII camelCase boundaries
// ([a-z][A-Z]) without allocating intermediate slices or rune copies.
// ASCII byte checks are UTF-8 safe because 0x41..0x7A never occur inside
// multi-byte UTF-8 sequences.
func forEachIdentifierPart(s string, fn func(part string)) {
	forEachSeparatorPart(s, func(seg string) {
		start := 0
		for i := 1; i < len(seg); i++ {
			if seg[i-1] >= 'a' && seg[i-1] <= 'z' && seg[i] >= 'A' && seg[i] <= 'Z' {
				fn(seg[start:i])
				start = i
			}
		}
		fn(seg[start:])
	})
}

func sanitizeLexeme(s string) string {
	// Fast path: already lowercase ASCII alphanumeric.
	cleanASCII := true
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b < 'a' || b > 'z') && (b < '0' || b > '9') {
			cleanASCII = false
			break
		}
	}
	if cleanASCII {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			sb.WriteByte(byte(r + ('a' - 'A')))
		} else if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteByte(byte(r))
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(unicode.ToLower(r))
		}
	}
	return sb.String()
}

func quoteLexeme(s string) string {
	// Lexemes are already alphanumeric-only via sanitizeLexeme / splitIdentifierParts;
	// single-quoting guards against tsquery operator parsing.
	return "'" + strings.ReplaceAll(s, "'", "") + "'"
}

// lexicalSearch executes the Postgres FTS leg using the same visibility,
// source, channel, actor, time, and conversation-exclusion constraints as the
// vector leg. When eachSource is true, each source gets up to perSource hits
// via ROW_NUMBER() OVER (PARTITION BY e.source ...) so small sources are never
// crowded out.
func (r *Retriever) lexicalSearch(
	ctx context.Context,
	plan lexicalPlan,
	filters Filters,
	channels listChannels,
	effectiveScopes []string,
	effectiveSources []string,
	eachSource bool,
	limit int,
) ([]lexicalHit, error) {
	if plan.primaryTSQuery == "" || len(effectiveScopes) == 0 {
		return nil, nil
	}
	hits, err := r.runLexicalQuery(ctx, plan.primaryTSQuery, plan.rankTSQuery, filters, channels, effectiveScopes, effectiveSources, eachSource, limit)
	if err != nil {
		return nil, err
	}
	if len(hits) < minPrimaryLexicalHits && plan.fallbackTSQuery != "" {
		fbHits, err := r.runLexicalQuery(ctx, plan.fallbackTSQuery, plan.rankTSQuery, filters, channels, effectiveScopes, effectiveSources, eachSource, limit)
		if err != nil {
			return nil, err
		}
		seen := make(map[uint64]struct{}, len(hits))
		for _, h := range hits {
			seen[h.ChunkID] = struct{}{}
		}
		for _, h := range fbHits {
			if _, ok := seen[h.ChunkID]; ok {
				continue
			}
			// Keep strict primary hits ahead of fallback hits.
			h.Rank *= 0.5
			hits = append(hits, h)
		}
	}
	return hits, nil
}

func (r *Retriever) runLexicalQuery(
	ctx context.Context,
	matchTSQuery string,
	rankTSQuery string,
	filters Filters,
	channels listChannels,
	effectiveScopes []string,
	effectiveSources []string,
	eachSource bool,
	limit int,
) ([]lexicalHit, error) {
	var sb strings.Builder
	args := make([]any, 0, 10)
	addArg := func(v any) int {
		args = append(args, v)
		return len(args)
	}

	matchIdx := addArg(matchTSQuery)
	rankIdx := addArg(rankTSQuery)
	scopeIdx := addArg(effectiveScopes)

	sb.WriteString(`
		WITH q AS (
			SELECT to_tsquery('english', $` + fmt.Sprint(matchIdx) + `) AS mq,
			       to_tsquery('english', $` + fmt.Sprint(rankIdx) + `) AS rq
		),
		matched AS (
			SELECT c.id, c.event_id, e.source,
			       ts_rank_cd(c.search_tsv, q.rq, 32)::real AS rank
			  FROM q, event_chunks c
			  JOIN events e ON e.id = c.event_id`)
	if len(channels.slack) > 0 {
		sb.WriteString(`
			  LEFT JOIN slack_message_details d ON d.event_id = e.id AND e.source = 'slack'`)
	}
	fmt.Fprintf(&sb, `
			 WHERE c.search_tsv IS NOT NULL
			   AND c.search_tsv @@ q.mq
			   AND e.deleted = false
			   AND e.scope = ANY($%d)`, scopeIdx)

	if len(effectiveSources) > 0 {
		srcIdx := addArg(effectiveSources)
		fmt.Fprintf(&sb, " AND e.source = ANY($%d)", srcIdx)
	}
	if len(channels.slack) > 0 || len(channels.others) > 0 {
		var match []string
		if len(channels.slack) > 0 {
			chIdx := addArg(channels.slack)
			match = append(match, fmt.Sprintf("d.channel_id = ANY($%d)", chIdx))
		}
		if len(channels.others) > 0 {
			srcs := make([]string, 0, len(channels.others))
			pfxs := make([]string, 0, len(channels.others))
			for _, c := range channels.others {
				srcs = append(srcs, c.Source)
				pfxs = append(pfxs, c.ExternalIDPrefix)
			}
			sIdx := addArg(srcs)
			pIdx := addArg(pfxs)
			match = append(match, fmt.Sprintf(`EXISTS (
				SELECT 1 FROM unnest($%d::text[], $%d::text[]) AS ch(source, prefix)
				 WHERE e.source = ch.source AND starts_with(e.external_id, ch.prefix))`, sIdx, pIdx))
		}
		fmt.Fprintf(&sb, " AND (%s)", strings.Join(match, " OR "))
	}
	if len(filters.Actors) > 0 {
		actIdx := addArg(filters.Actors)
		fmt.Fprintf(&sb, " AND ((e.actor_canonical = ANY($%d) AND e.actor_canonical <> '') OR (e.actor_id = ANY($%d) AND e.actor_id <> ''))", actIdx, actIdx)
	}
	if !filters.OccurredAfter.IsZero() {
		afterIdx := addArg(filters.OccurredAfter)
		fmt.Fprintf(&sb, " AND e.occurred_at >= $%d", afterIdx)
	}
	if !filters.OccurredBefore.IsZero() {
		beforeIdx := addArg(filters.OccurredBefore)
		fmt.Fprintf(&sb, " AND e.occurred_at <= $%d", beforeIdx)
	}
	if convSources, convKeys := conversationKeys(filters.ExcludeConversations); len(convKeys) > 0 {
		csIdx := addArg(convSources)
		ckIdx := addArg(convKeys)
		fmt.Fprintf(&sb, ` AND NOT EXISTS (
			SELECT 1 FROM unnest($%d::text[], $%d::text[]) AS x(source, key)
			 WHERE e.source = x.source AND (e.thread_id = x.key OR e.external_id = x.key))`, csIdx, ckIdx)
	}

	limIdx := addArg(limit)
	if eachSource {
		fmt.Fprintf(&sb, `
		),
		ranked AS (
			SELECT id, event_id, source, rank,
			       ROW_NUMBER() OVER (PARTITION BY source ORDER BY rank DESC, id DESC) AS rn
			  FROM matched
		)
		SELECT id, event_id, source, rank
		  FROM ranked
		 WHERE rn <= $%d
		 ORDER BY rank DESC, id DESC`, limIdx)
	} else {
		fmt.Fprintf(&sb, `
		)
		SELECT id, event_id, source, rank
		  FROM matched
		 ORDER BY rank DESC, id DESC
		 LIMIT $%d`, limIdx)
	}

	rows, err := r.pool.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("lexical search: %w", err)
	}
	defer rows.Close()

	var out []lexicalHit
	for rows.Next() {
		var h lexicalHit
		var cid int64
		if err := rows.Scan(&cid, &h.EventID, &h.Source, &h.Rank); err != nil {
			return nil, fmt.Errorf("lexical scan: %w", err)
		}
		h.ChunkID = uint64(cid)
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lexical rows: %w", err)
	}
	return out, nil
}

// fuseRRF merges dense (Qdrant) and lexical (Postgres FTS) candidates at the
// event_id level using Reciprocal Rank Fusion while preserving per-source
// quotas (topK + staleHeadroom) when eachSource is true.
//
// Global rank positions across each leg drive the fused score so small sources
// are never crowded out of their per-source quota while high-confidence matches
// from any source still sort above weak matches from another.
func fuseRRF(
	denseHits []qdrantstore.Hit,
	lexHits []lexicalHit,
	hasIdentifiers bool,
	eachSource bool,
	topK int,
) []qdrantstore.Hit {
	type fused struct {
		eventID    int64
		chunkID    uint64
		source     string
		denseRank  int // 1-based; 0 = absent
		lexRank    int // 1-based; 0 = absent
		denseChunk uint64
		lexChunk   uint64
		score      float32
	}

	estCap := max(len(denseHits), len(lexHits))
	byEvent := make(map[int64]int, estCap)
	all := make([]fused, 0, estCap)

	// 1. Fold dense hits to best chunk per event_id, assigning 1-based global dense rank.
	denseRank := 0
	for _, h := range denseHits {
		if h.EventID == 0 {
			continue
		}
		if _, exists := byEvent[h.EventID]; exists {
			continue
		}
		denseRank++
		byEvent[h.EventID] = len(all)
		all = append(all, fused{
			eventID:    h.EventID,
			source:     h.Source,
			denseRank:  denseRank,
			denseChunk: h.ChunkID,
		})
	}

	// 2. Fold lexical hits to best chunk per event_id, assigning 1-based global lexical rank.
	lexRank := 0
	for _, h := range lexHits {
		if h.EventID == 0 {
			continue
		}
		idx, ok := byEvent[h.EventID]
		if ok {
			if all[idx].lexRank > 0 {
				continue
			}
			lexRank++
			if all[idx].source == "" {
				all[idx].source = h.Source
			}
			all[idx].lexRank = lexRank
			all[idx].lexChunk = h.ChunkID
			continue
		}
		lexRank++
		byEvent[h.EventID] = len(all)
		all = append(all, fused{
			eventID:  h.EventID,
			source:   h.Source,
			lexRank:  lexRank,
			lexChunk: h.ChunkID,
		})
	}

	if len(all) == 0 {
		return nil
	}

	wLex := rrfLexProseWeight
	if hasIdentifiers {
		wLex = rrfLexIDWeight
	}
	maxPossible := (rrfDenseWeight + wLex) / (rrfK + 1.0)

	for i := range all {
		f := &all[i]
		var s float64
		if f.denseRank > 0 {
			s += rrfDenseWeight / (rrfK + float64(f.denseRank))
		}
		if f.lexRank > 0 {
			s += wLex / (rrfK + float64(f.lexRank))
		}
		f.score = float32(s / maxPossible)

		// Pick the most informative chunk for snippet display:
		//   - only one leg matched -> use that leg's chunk
		//   - both matched -> prefer lexical chunk when query named an explicit
		//     identifier or lexical ranked it strictly higher, else dense chunk.
		switch {
		case f.denseChunk == 0:
			f.chunkID = f.lexChunk
		case f.lexChunk == 0:
			f.chunkID = f.denseChunk
		case hasIdentifiers || f.lexRank < f.denseRank:
			f.chunkID = f.lexChunk
		default:
			f.chunkID = f.denseChunk
		}
	}

	// Deterministic sort: score DESC, then dense rank, then event_id.
	slices.SortFunc(all, func(a, b fused) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		if a.denseRank != b.denseRank {
			if a.denseRank == 0 {
				return 1
			}
			if b.denseRank == 0 {
				return -1
			}
			return cmp.Compare(a.denseRank, b.denseRank)
		}
		return cmp.Compare(a.eventID, b.eventID)
	})

	// Apply per-source headroom cap (or single cap when one source).
	limit := topK + staleHeadroom
	if !eachSource {
		n := min(len(all), limit)
		out := make([]qdrantstore.Hit, n)
		for i := 0; i < n; i++ {
			out[i] = qdrantstore.Hit{
				ChunkID: all[i].chunkID,
				EventID: all[i].eventID,
				Score:   all[i].score,
				Source:  all[i].source,
			}
		}
		return out
	}

	kept := make(map[string]int, 8)
	out := make([]qdrantstore.Hit, 0, min(len(all), limit*8))
	for i := range all {
		f := &all[i]
		if kept[f.source] >= limit {
			continue
		}
		kept[f.source]++
		out = append(out, qdrantstore.Hit{
			ChunkID: f.chunkID,
			EventID: f.eventID,
			Score:   f.score,
			Source:  f.source,
		})
	}
	return out
}
