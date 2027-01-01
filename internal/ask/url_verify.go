package ask

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/cloudwego/eino/schema"

	"github.com/bluesky-social/diderot/internal/urlx"
)

// extractURLsFromToolOutput pulls every URL from raw tool output. When raw is
// JSON (the standard shape of retrieve/list/expand/code/web tool results), it
// scans JSON string values directly so JSON escapes (\u0026, \/, \n) are
// decoded losslessly and adjacent JSON delimiters (`","`, `"}`) never get
// slurped into a URL, without materializing an intermediate map[string]any
// tree for multi-kilobyte payloads. Falls back to direct urlx extraction for
// plain text or non-JSON inputs.
func extractURLsFromToolOutput(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.Contains(raw, "http") {
		return nil
	}
	if (strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}")) ||
		(strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]")) {
		if out, ok := extractURLsFromJSONStrings(raw); ok {
			return out
		}
	}
	return urlx.ExtractURLs(raw)
}

// extractURLsFromJSONStrings walks JSON string literals in raw without
// allocating intermediate Go maps/slices. It uses IndexByte to skip across
// non-URL content at SIMD speed, skips object keys and strings without "http",
// and only invokes json.Unmarshal on URL-bearing strings that contain escapes.
// Returns ok=false if raw is not well-formed JSON (e.g. an unclosed quote or
// bare URL outside quotes).
func extractURLsFromJSONStrings(raw string) ([]string, bool) {
	var out []string
	n := len(raw)
	i := 0
	for i < n {
		q := strings.IndexByte(raw[i:], '"')
		if q < 0 {
			if strings.Contains(raw[i:], "http") {
				return nil, false
			}
			break
		}
		if q >= 4 && strings.Contains(raw[i:i+q], "http") {
			// Valid JSON never has bare "http" outside a quoted string.
			return nil, false
		}
		start := i + q
		pos := start + 1
		end := -1
		for pos < n {
			rel := strings.IndexByte(raw[pos:], '"')
			if rel < 0 {
				return nil, false
			}
			cand := pos + rel
			// An odd number of preceding backslashes means this quote is escaped.
			bs := 0
			for k := cand - 1; k > start && raw[k] == '\\'; k-- {
				bs++
			}
			if bs%2 == 1 {
				pos = cand + 1
				continue
			}
			end = cand
			break
		}
		if end < 0 {
			return nil, false
		}
		i = end + 1

		// Skip JSON object keys (next non-whitespace byte is ':').
		j := i
		for j < n && isASCIIWhitespace(raw[j]) {
			j++
		}
		if j < n && raw[j] == ':' {
			continue
		}

		inner := raw[start+1 : end]
		if !strings.Contains(inner, "http") {
			continue
		}
		decoded := inner
		if strings.IndexByte(inner, '\\') >= 0 {
			if err := json.Unmarshal([]byte(raw[start:end+1]), &decoded); err != nil {
				return nil, false
			}
		}
		if strings.Contains(decoded, "http://") || strings.Contains(decoded, "https://") {
			out = append(out, urlx.ExtractURLs(decoded)...)
		}
	}
	return out, true
}

// normalizeURLForGrounding strips only an optional #fragment and trailing '/'
// on the path while preserving scheme, host, path, and query parameters intact.
// This avoids false positives when a model cites a Notion or doc URL with a
// section anchor or trailing slash while never matching a different query/ID.
func normalizeURLForGrounding(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Fragment = ""
	u.RawFragment = ""
	escaped := strings.TrimSuffix(u.EscapedPath(), "/")
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return raw
	}
	u.Path, u.RawPath = path, escaped
	return u.String()
}

// buildGroundedURLSet collects every URL legitimately observed during the
// session and current turn: citation accumulator hits (raw + padded session
// URLs), resolved exact references, user input, thread context, prior session
// history messages, and every tool output captured in the current turn.
func buildGroundedURLSet(
	acc *citationAccumulator,
	refs []ResolvedReference,
	userInput string,
	threadContext string,
	history []StoredMessage,
	turnToolURLs []string,
) map[string]struct{} {
	allowed := make(map[string]struct{}, 64)
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" {
			return
		}
		allowed[u] = struct{}{}
		if norm := normalizeURLForGrounding(u); norm != "" {
			allowed[norm] = struct{}{}
		}
	}
	addFromText := func(text string) {
		for _, u := range extractURLsFromToolOutput(text) {
			add(u)
		}
	}

	if acc != nil {
		for _, h := range acc.snapshot() {
			if h.URL != "" {
				add(h.URL)
				add(padAgentSessionURL(h.URL))
			}
		}
	}
	for _, r := range refs {
		add(r.URL)
		add(r.Reference.Raw)
		addFromText(r.Content)
	}
	addFromText(userInput)
	addFromText(threadContext)
	for _, u := range turnToolURLs {
		add(u)
	}
	for _, stored := range history {
		// Only user-role messages (user inputs and tool results) ground URLs;
		// never allow prior assistant-generated text to self-certify links.
		if stored.Message == nil || stored.Message.Role != schema.AgenticRoleTypeUser {
			continue
		}
		for _, text := range agenticMessageAllTexts(stored.Message) {
			addFromText(text)
		}
	}
	return allowed
}

func agenticMessageAllTexts(msg *schema.AgenticMessage) []string {
	if msg == nil {
		return nil
	}
	var out []string
	for _, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		if b.UserInputText != nil && b.UserInputText.Text != "" {
			out = append(out, b.UserInputText.Text)
		}
		if b.AssistantGenText != nil && b.AssistantGenText.Text != "" {
			out = append(out, b.AssistantGenText.Text)
		}
		if b.FunctionToolResult != nil {
			for _, tb := range b.FunctionToolResult.Content {
				if tb != nil && tb.Text != nil && tb.Text.Text != "" {
					out = append(out, tb.Text.Text)
				}
			}
		}
	}
	return out
}

func isURLGrounded(u string, allowed map[string]struct{}) bool {
	if _, ok := allowed[u]; ok {
		return true
	}
	if _, ok := allowed[normalizeURLForGrounding(u)]; ok {
		return true
	}
	return false
}

// verifyAndSanitizeAnswerURLs checks every URL in answer against allowed.
// When all URLs are grounded it returns (answer, nil) unchanged. Any
// ungrounded URL is neutralized before delivery:
//   - Markdown links `[label](url)` -> `label`
//   - Slack links `<url|label>`     -> `label`
//   - Bare `<url>` or `url`         -> `[unverified link removed]`
func verifyAndSanitizeAnswerURLs(answer string, allowed map[string]struct{}) (string, []string) {
	urls := urlx.ExtractURLs(answer)
	if len(urls) == 0 {
		return answer, nil
	}
	var ungrounded []string
	for _, u := range urls {
		if !isURLGrounded(u, allowed) {
			ungrounded = append(ungrounded, u)
		}
	}
	if len(ungrounded) == 0 {
		return answer, nil
	}

	cleaned := answer
	for _, u := range ungrounded {
		quoted := regexp.QuoteMeta(u)
		// 1. Markdown link: [label](url) -> label
		mdRE := regexp.MustCompile(`\[([^\]\n]+)\]\(` + quoted + `\)`)
		cleaned = mdRE.ReplaceAllString(cleaned, `$1`)
		// 2. Slack mrkdwn link: <url|label> -> label
		slackLabeledRE := regexp.MustCompile(`<` + quoted + `\|([^>\n]+)>`)
		cleaned = slackLabeledRE.ReplaceAllString(cleaned, `$1`)
		// 3. Angle-bracketed bare link: <url> -> [unverified link removed]
		cleaned = strings.ReplaceAll(cleaned, "<"+u+">", "[unverified link removed]")
		// 4. Bare URL -> [unverified link removed], replacing only complete
		// URL tokens so a short unverified URL never corrupts a longer
		// grounded citation that shares the same prefix.
		cleaned = replaceCompleteURLToken(cleaned, u, urls, "[unverified link removed]")
	}
	return cleaned, ungrounded
}

func replaceCompleteURLToken(text, target string, allURLs []string, replacement string) string {
	var out strings.Builder
	for len(text) > 0 {
		i := strings.Index(text, target)
		if i < 0 {
			out.WriteString(text)
			break
		}
		out.WriteString(text[:i])
		rest := text[i:]
		token := target
		for _, candidate := range allURLs {
			if len(candidate) > len(token) && strings.HasPrefix(rest, candidate) {
				token = candidate
			}
		}
		if token == target {
			out.WriteString(replacement)
		} else {
			out.WriteString(token)
		}
		text = rest[len(token):]
	}
	return out.String()
}
