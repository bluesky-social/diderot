// Package chunk slices event body text into pieces the embedder sends
// to the embedding model and the lexical index searches.
//
//   - <= 1500 runes: one chunk containing the whole body (O(1) fast path;
//     the median chat message is ~100 runes and never needs parsing).
//   - >  1500 runes, structured text (Markdown headings, fenced code
//     blocks, Markdown tables, or blank-line-separated paragraphs):
//     split along logical block boundaries so fenced code blocks and
//     tables are never sliced mid-block, headings stay attached to their
//     body, and every chunk carries its active heading breadcrumb
//     (Piece.HeadingPath).
//   - >  1500 runes, unstructured wall of text: target size = 1000 runes
//     with 200-rune overlap, splitting on whitespace when possible.
//
// All sizes are measured in Unicode runes, never raw bytes, so multi-byte
// UTF-8 (emoji, CJK) is never split mid-codepoint.
package chunk

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Threshold is the rune-count boundary at which Split/Chunk switches from
// "one chunk for the whole body" to multi-chunk splitting.
const Threshold = 1500

// Target is the nominal rune length of each slice produced when the
// body exceeds Threshold.
const Target = 1000

// Overlap is the number of trailing runes of a window that are also
// included at the start of the next window in the sliding-window splitter.
const Overlap = 200

// maxBlockRunes is the soft upper ceiling for keeping an atomic structured
// block (such as a fenced code block or Markdown table) intact in one chunk
// before splitting it cleanly on line/row boundaries.
const maxBlockRunes = Threshold

// Piece is one chunk emitted by Split, together with the active Markdown
// heading breadcrumb ("H1 > H2 > H3") that governs it, if any.
type Piece struct {
	Content     string
	HeadingPath string
}

// Chunk splits body into one or more text slices. Callers that also want
// per-chunk heading breadcrumbs should call Split.
func Chunk(body string) []string {
	if body == "" {
		return nil
	}
	if len(body) <= Threshold || utf8.RuneCountInString(body) <= Threshold {
		return []string{body}
	}
	pieces := Split(body)
	out := make([]string, len(pieces))
	for i, p := range pieces {
		out[i] = p.Content
	}
	return out
}

// Split slices body into Pieces with optional Markdown heading breadcrumbs.
// Returns nil for an empty body.
func Split(body string) []Piece {
	if body == "" {
		return nil
	}
	if len(body) <= Threshold || utf8.RuneCountInString(body) <= Threshold {
		return []Piece{{Content: body}}
	}
	if !hasMarkdownStructure(body) {
		raw := slideWindow(body)
		out := make([]Piece, len(raw))
		for i, s := range raw {
			out[i] = Piece{Content: s}
		}
		return out
	}
	return splitStructured(body)
}

// hasMarkdownStructure checks cheaply whether body contains Markdown headings,
// fenced code blocks, tables, or blank-line paragraph breaks. Plain walls of
// text skip block parsing and use slideWindow directly.
func hasMarkdownStructure(body string) bool {
	if strings.HasPrefix(body, "#") ||
		strings.Contains(body, "\n#") ||
		strings.Contains(body, "```") ||
		strings.Contains(body, "~~~") ||
		strings.Contains(body, "\n\n") ||
		strings.Contains(body, "\r\n\r\n") {
		return true
	}
	return strings.HasPrefix(body, "|") || strings.Contains(body, "\n|")
}

// slideWindow emits sliding windows of at most Target runes with Overlap
// trailing runes carried into the next window, tracking UTF-8 byte offsets
// directly with a stack ring buffer.
func slideWindow(body string) []string {
	const (
		lookback = 64
		ringSize = Overlap + lookback + 1
	)
	var out []string
	var ring [ringSize]int
	startByte := 0
	for startByte < len(body) {
		pos := startByte
		runeIdx := 0
		lastSpaceEndByte := 0
		lastSpaceEndRune := 0
		lo := Target - lookback
		if lo < 1 {
			lo = 1
		}
		for pos < len(body) && runeIdx < Target {
			ring[runeIdx%ringSize] = pos
			r, size := utf8.DecodeRuneInString(body[pos:])
			pos += size
			runeIdx++
			if runeIdx >= lo+1 && unicode.IsSpace(r) {
				lastSpaceEndByte = pos
				lastSpaceEndRune = runeIdx
			}
		}
		if pos >= len(body) {
			out = append(out, body[startByte:])
			break
		}
		endByte := pos
		endRune := runeIdx
		if lastSpaceEndByte > 0 {
			endByte = lastSpaceEndByte
			endRune = lastSpaceEndRune
		}
		out = append(out, body[startByte:endByte])
		nextRune := endRune - Overlap
		if nextRune <= 0 {
			nextRune = 1
		}
		startByte = ring[nextRune%ringSize]
	}
	return out
}

type blockKind int

const (
	blockParagraph blockKind = iota
	blockHeading
	blockFence
	blockTable
)

type block struct {
	kind         blockKind
	text         string
	headingLevel int
	headingTitle string
	// For fences: opening marker line (e.g. "```go") and closing fence ("```").
	fenceOpen  string
	fenceClose string
	// For tables: header + separator lines repeated when splitting oversized tables.
	tableHeader string
}

type headingEntry struct {
	level int
	title string
}

func formatHeadingPath(stack []headingEntry) string {
	if len(stack) == 0 {
		return ""
	}
	if len(stack) == 1 {
		return stack[0].title
	}
	var sb strings.Builder
	for i, h := range stack {
		if i > 0 {
			sb.WriteString(" > ")
		}
		sb.WriteString(h.title)
	}
	return sb.String()
}

// parseHeading parses an ATX heading line ("## Title"). Returns ok=false for
// non-headings or empty titles.
func parseHeading(line string) (level int, title string, ok bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "#") {
		return 0, "", false
	}
	n := 0
	for n < len(trimmed) && n < 6 && trimmed[n] == '#' {
		n++
	}
	if n == 0 || n >= len(trimmed) || (trimmed[n] != ' ' && trimmed[n] != '\t') {
		return 0, "", false
	}
	t := strings.TrimSpace(trimmed[n:])
	// CommonMark §4.2: a closing ATX hash sequence must be preceded by
	// whitespace (so headings like "## C#" or "## F#" preserve their '#').
	if stem := strings.TrimRight(t, "#"); len(stem) < len(t) && (stem == "" || strings.HasSuffix(stem, " ") || strings.HasSuffix(stem, "\t")) {
		t = strings.TrimSpace(stem)
	}
	if t == "" {
		return 0, "", false
	}
	return n, t, true
}

// parseFenceOpener reports whether line opens a fenced code block (``` or ~~~).
func parseFenceOpener(line string) (char byte, count int, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, false
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Backtick info strings cannot contain backticks (CommonMark §4.5).
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceCloser(line string, ch byte, minCount int) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < minCount {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func isTableRow(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "|") && strings.HasSuffix(t, "|") && len(t) >= 2
}

func isTableSeparator(line string) bool {
	if !isTableRow(line) {
		return false
	}
	hasDash := false
	for _, r := range strings.TrimSpace(line) {
		switch r {
		case '|', '-', ':', ' ', '\t':
			if r == '-' {
				hasDash = true
			}
		default:
			return false
		}
	}
	return hasDash
}

func parseBlocks(body string) []block {
	norm := strings.ReplaceAll(body, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	var blocks []block
	var para []string
	flushPara := func() {
		if len(para) == 0 {
			return
		}
		text := strings.TrimSpace(strings.Join(para, "\n"))
		para = para[:0]
		if text != "" {
			blocks = append(blocks, block{kind: blockParagraph, text: text})
		}
	}

	for i := 0; i < len(lines); {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flushPara()
			i++
			continue
		}

		// Fenced code block.
		if ch, cnt, ok := parseFenceOpener(line); ok {
			flushPara()
			start := i
			i++
			closed := false
			for i < len(lines) {
				if isFenceCloser(lines[i], ch, cnt) {
					closed = true
					i++
					break
				}
				i++
			}
			closeLine := strings.Repeat(string(ch), cnt)
			fenceLines := lines[start:i]
			if !closed {
				fenceLines = append(append([]string(nil), fenceLines...), closeLine)
			}
			blocks = append(blocks, block{
				kind:       blockFence,
				text:       strings.Join(fenceLines, "\n"),
				fenceOpen:  lines[start],
				fenceClose: closeLine,
			})
			continue
		}

		// ATX heading.
		if level, title, ok := parseHeading(line); ok {
			flushPara()
			blocks = append(blocks, block{
				kind:         blockHeading,
				text:         trimmed,
				headingLevel: level,
				headingTitle: title,
			})
			i++
			continue
		}

		// Markdown pipe table (header + separator + 0+ data rows).
		if isTableRow(line) && i+1 < len(lines) && isTableSeparator(lines[i+1]) {
			flushPara()
			start := i
			header := line + "\n" + lines[i+1]
			i += 2
			for i < len(lines) && isTableRow(lines[i]) {
				i++
			}
			blocks = append(blocks, block{
				kind:        blockTable,
				text:        strings.Join(lines[start:i], "\n"),
				tableHeader: header,
			})
			continue
		}

		para = append(para, line)
		i++
	}
	flushPara()
	return blocks
}

func splitStructured(body string) []Piece {
	blocks := parseBlocks(body)
	if len(blocks) == 0 {
		return []Piece{{Content: body}}
	}

	var out []Piece
	var stack []headingEntry
	var cur strings.Builder
	curRunes := 0
	curPath := ""
	curHasBody := false

	flush := func() {
		text := strings.TrimSpace(cur.String())
		cur.Reset()
		curRunes = 0
		curHasBody = false
		if text != "" {
			out = append(out, Piece{Content: text, HeadingPath: curPath})
		}
	}

	appendToCur := func(s string, rlen int, isBody bool) {
		if cur.Len() > 0 {
			cur.WriteString("\n\n")
			curRunes += 2
		}
		cur.WriteString(s)
		curRunes += rlen
		if isBody {
			curHasBody = true
		}
	}

	for _, b := range blocks {
		if b.kind == blockHeading {
			// If we already accumulated body content under the prior heading,
			// finish that chunk so this heading stays attached to its own body.
			if curHasBody {
				flush()
			}
			for len(stack) > 0 && stack[len(stack)-1].level >= b.headingLevel {
				stack = stack[:len(stack)-1]
			}
			title := truncateHeadingTitle(b.headingTitle, maxHeadingBreadcrumbRunes)
			stack = append(stack, headingEntry{level: b.headingLevel, title: title})
			n := utf8.RuneCountInString(b.text)
			if cur.Len() > 0 && curRunes+2+n > maxBlockRunes {
				flush()
			}
			curPath = formatHeadingPath(stack)
			if n > maxBlockRunes {
				for _, part := range slideWindow(b.text) {
					out = append(out, Piece{Content: part, HeadingPath: curPath})
				}
				continue
			}
			appendToCur(b.text, n, false)
			continue
		}

		// Expand any single block that exceeds maxBlockRunes into well-formed
		// sub-blocks (code fences re-wrapped, tables keeping headers, prose
		// split on sentence/window boundaries).
		subBlocks := splitOversizedBlock(b)
		for _, sub := range subBlocks {
			subRunes := utf8.RuneCountInString(sub)
			// Keep the block in the current chunk if:
			//  - current chunk has only pending heading(s) and fits maxBlockRunes, OR
			//  - adding it stays within Target, OR
			//  - it's an atomic fence/table and adding it stays within maxBlockRunes while cur is small.
			sep := 0
			if cur.Len() > 0 {
				sep = 2
			}
			fitsTarget := curRunes+sep+subRunes <= Target
			fitsHeadingPair := !curHasBody && curRunes+sep+subRunes <= maxBlockRunes
			if cur.Len() > 0 && !fitsTarget && !fitsHeadingPair {
				flush()
				curPath = formatHeadingPath(stack)
			}
			appendToCur(sub, subRunes, true)
		}
	}
	flush()

	if len(out) == 0 {
		return []Piece{{Content: body}}
	}
	return out
}

func splitOversizedBlock(b block) []string {
	if utf8.RuneCountInString(b.text) <= maxBlockRunes {
		return []string{b.text}
	}
	switch b.kind {
	case blockFence:
		return splitFence(b)
	case blockTable:
		return splitTable(b)
	default:
		return splitProse(b.text)
	}
}

// maxHeadingBreadcrumbRunes bounds one heading entry in Piece.HeadingPath so
// a pathological heading line cannot cause quadratic memory growth across
// descendant chunks.
const maxHeadingBreadcrumbRunes = 100

func truncateHeadingTitle(s string, maxRunes int) string {
	if len(s) <= maxRunes || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// splitFence splits an oversized fenced code block on line boundaries and
// wraps every emitted piece in valid opening/closing fences. Falls back to
// slideWindow when the fence markers themselves leave too little room, and
// subdivides any individual line longer than budget (e.g. minified JSON).
func splitFence(b block) []string {
	lines := strings.Split(b.text, "\n")
	if len(lines) <= 2 {
		return slideWindow(b.text)
	}
	inner := lines[1 : len(lines)-1]
	overhead := utf8.RuneCountInString(b.fenceOpen) + utf8.RuneCountInString(b.fenceClose) + 2
	budget := Target - overhead
	if budget < 200 {
		return slideWindow(b.text)
	}
	var bounded []string
	for _, line := range inner {
		if len(line) <= budget || utf8.RuneCountInString(line) <= budget {
			bounded = append(bounded, line)
			continue
		}
		r := []rune(line)
		for len(r) > budget {
			bounded = append(bounded, string(r[:budget]))
			r = r[budget:]
		}
		if len(r) > 0 {
			bounded = append(bounded, string(r))
		}
	}
	var out []string
	var cur []string
	curRunes := 0
	flush := func() {
		if len(cur) == 0 {
			return
		}
		out = append(out, b.fenceOpen+"\n"+strings.Join(cur, "\n")+"\n"+b.fenceClose)
		cur = cur[:0]
		curRunes = 0
	}
	for _, line := range bounded {
		lr := utf8.RuneCountInString(line) + 1
		if len(cur) > 0 && curRunes+lr > budget {
			flush()
		}
		cur = append(cur, line)
		curRunes += lr
	}
	flush()
	if len(out) == 0 {
		return slideWindow(b.text)
	}
	return out
}

// splitTable splits an oversized Markdown table on row boundaries, repeating
// the table header + separator on every chunk so no row is orphaned. Falls
// back to slideWindow when the header itself leaves too little room (e.g. a
// very wide spreadsheet), and subdivides oversized single rows cleanly.
func splitTable(b block) []string {
	lines := strings.Split(b.text, "\n")
	if len(lines) <= 2 {
		return slideWindow(b.text)
	}
	rows := lines[2:]
	headerRunes := utf8.RuneCountInString(b.tableHeader) + 1
	budget := Target - headerRunes
	if budget < 200 {
		return slideWindow(b.text)
	}
	var bounded []string
	for _, row := range rows {
		if len(row) <= budget || utf8.RuneCountInString(row) <= budget {
			bounded = append(bounded, row)
			continue
		}
		trimmed := strings.TrimSpace(row)
		r := []rune(trimmed)
		if len(r) >= 2 && r[0] == '|' && r[len(r)-1] == '|' {
			r = r[1 : len(r)-1]
		}
		cellBudget := budget - 2
		for len(r) > 0 {
			n := min(len(r), cellBudget)
			bounded = append(bounded, "|"+string(r[:n])+"|")
			r = r[n:]
		}
	}
	var out []string
	var cur []string
	curRunes := 0
	flush := func() {
		if len(cur) == 0 {
			return
		}
		out = append(out, b.tableHeader+"\n"+strings.Join(cur, "\n"))
		cur = cur[:0]
		curRunes = 0
	}
	for _, row := range bounded {
		rr := utf8.RuneCountInString(row) + 1
		if len(cur) > 0 && curRunes+rr > budget {
			flush()
		}
		cur = append(cur, row)
		curRunes += rr
	}
	flush()
	if len(out) == 0 {
		return slideWindow(b.text)
	}
	return out
}

// splitProse splits an oversized paragraph on line boundaries when multiline,
// falling back to slideWindow for single-line walls of prose.
func splitProse(text string) []string {
	if !strings.Contains(text, "\n") {
		return slideWindow(text)
	}
	lines := strings.Split(text, "\n")
	var out []string
	var cur []string
	curRunes := 0
	flush := func() {
		if len(cur) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(cur, "\n"))
		cur = cur[:0]
		curRunes = 0
		if joined == "" {
			return
		}
		if utf8.RuneCountInString(joined) > maxBlockRunes {
			out = append(out, slideWindow(joined)...)
		} else {
			out = append(out, joined)
		}
	}
	for _, line := range lines {
		lr := utf8.RuneCountInString(line) + 1
		if len(cur) > 0 && curRunes+lr > Target {
			flush()
		}
		cur = append(cur, line)
		curRunes += lr
	}
	flush()
	if len(out) == 0 {
		return slideWindow(text)
	}
	return out
}

// RuneCount is a thin utf8.RuneCountInString wrapper. Exposed for the
// call sites that want to mirror Chunk's threshold test without
// shelling into this package's internals.
func RuneCount(s string) int {
	return utf8.RuneCountInString(s)
}
