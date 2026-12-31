// Package chunk slices event body text into pieces the embedder sends
// to the embedding model. The rule from docs/design.md § event_chunks:
//
//   - <= 1500 chars: one chunk containing the whole body.
//   - >  1500 chars: target size = 1000 chars with 200-char overlap
//     between adjacent chunks. Overlap gives the embedder a bit of
//     context across chunk boundaries so that a concept split across
//     two chunks still has a shot at scoring high on whichever chunk
//     contains its query-relevant language.
//
// Why hybrid: the median chat message is well under 1500 chars
// (around 100). Chunking those would just inflate the embedder queue
// and add zero information. Long documents, session summaries and
// pasted code dumps are where chunking earns its keep.
//
// "chars" above = runes, not bytes. An emoji-heavy message would
// otherwise get split mid-codepoint, which the embedder would either
// reject (some models) or silently mangle (others). We target rune
// counts throughout and split only on whitespace when possible.
package chunk

import (
	"unicode"
	"unicode/utf8"
)

// Threshold is the rune-count boundary at which Chunk switches from
// "one chunk for the whole body" to "slide a window with overlap".
// Exposed as a const because a few callers (tests, chunker debug
// tools) find it useful to reference.
const Threshold = 1500

// Target is the nominal rune length of each slice produced when the
// body exceeds Threshold. Each chunk is at most Target runes; most
// will land right around this value, a tail chunk may be shorter.
const Target = 1000

// Overlap is the number of trailing runes of a chunk that are also
// included at the start of the next chunk. Smaller than Target by
// construction so forward progress is guaranteed.
const Overlap = 200

// Chunk splits body into one or more slices per the hybrid rule.
// Returns an empty slice for an empty body (the events pipeline
// should never see that, but it's cheap to handle).
func Chunk(body string) []string {
	if body == "" {
		return nil
	}
	if len(body) <= Threshold || utf8.RuneCountInString(body) <= Threshold {
		return []string{body}
	}

	// Emit sliding windows by tracking UTF-8 byte offsets directly rather than
	// converting the entire body to []rune and re-encoding each chunk to string.
	// A stack-allocated ring buffer records byte starts for the trailing
	// Overlap+lookback runes so next-window lookup is O(1) with zero extra heap
	// allocations.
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

// RuneCount is a thin utf8.RuneCountInString wrapper. Exposed for the
// call sites that want to mirror Chunk's threshold test without
// shelling into this package's internals.
func RuneCount(s string) int {
	return utf8.RuneCountInString(s)
}
