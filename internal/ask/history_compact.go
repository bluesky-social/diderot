package ask

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/cloudwego/eino/schema"
)

const (
	// historyPreserveExchanges is how many of the most recent user exchanges
	// stay byte-for-byte untouched on replay so short follow-ups keep full
	// context and 100% provider prompt-cache hits.
	historyPreserveExchanges = 2
	// historyCompactThresholdBytes is the minimum size of an older tool result
	// before replay replaces it with a compact stub.
	historyCompactThresholdBytes = 4096
	historyCompactMaxEventIDs    = 15
)

var compactEventIDRE = regexp.MustCompile(`"event_id"\s*:\s*([1-9][0-9]*)`)

// compactHistoryForReplay projects stored session history for the next model
// call. Persisted Postgres rows are never modified. The most recent
// historyPreserveExchanges exchanges are replayed verbatim; bulky tool results
// from earlier exchanges are replaced with compact stubs that keep the exact
// CallID, tool name, original byte size, and referenced event_ids so the model
// can re-expand any item if needed without blowing the context window.
func compactHistoryForReplay(history []StoredMessage) []*schema.AgenticMessage {
	if len(history) == 0 {
		return nil
	}

	// Find the start index of each user-question exchange (User message that is
	// not a tool-result carrier).
	var exchangeStarts []int
	for i, stored := range history {
		if stored.Message != nil &&
			stored.Message.Role == schema.AgenticRoleTypeUser &&
			len(AgenticMessageToolResults(stored.Message)) == 0 {
			exchangeStarts = append(exchangeStarts, i)
		}
	}

	compactBefore := 0
	if len(exchangeStarts) > historyPreserveExchanges {
		compactBefore = exchangeStarts[len(exchangeStarts)-historyPreserveExchanges]
	}

	out := make([]*schema.AgenticMessage, 0, len(history))
	for i, stored := range history {
		if i < compactBefore && stored.Message != nil {
			out = append(out, maybeCompactToolResultMessage(stored.Message))
			continue
		}
		out = append(out, stored.Message)
	}
	return out
}

func maybeCompactToolResultMessage(msg *schema.AgenticMessage) *schema.AgenticMessage {
	if msg == nil || msg.Role != schema.AgenticRoleTypeUser {
		return msg
	}
	needsCompact := false
	for _, b := range msg.ContentBlocks {
		if b == nil || b.FunctionToolResult == nil {
			continue
		}
		if toolResultTextBytes(b.FunctionToolResult) > historyCompactThresholdBytes {
			needsCompact = true
			break
		}
	}
	if !needsCompact {
		return msg
	}

	cloned := *msg
	cloned.ContentBlocks = make([]*schema.ContentBlock, len(msg.ContentBlocks))
	for i, b := range msg.ContentBlocks {
		if b == nil {
			continue
		}
		cb := *b
		if b.FunctionToolResult != nil && toolResultTextBytes(b.FunctionToolResult) > historyCompactThresholdBytes {
			orig := b.FunctionToolResult
			fullText := joinToolResultText(orig)
			stub := formatCompactedToolStub(orig.Name, len(fullText), extractCompactedEventIDs(fullText))
			tr := *orig
			tr.Content = []*schema.FunctionToolResultContentBlock{{
				Type: schema.FunctionToolResultContentBlockTypeText,
				Text: &schema.UserInputText{Text: stub},
			}}
			cb.FunctionToolResult = &tr
		}
		cloned.ContentBlocks[i] = &cb
	}
	return &cloned
}

func toolResultTextBytes(tr *schema.FunctionToolResult) int {
	total := 0
	for _, blk := range tr.Content {
		if blk != nil && blk.Text != nil {
			total += len(blk.Text.Text)
		}
	}
	return total
}

func joinToolResultText(tr *schema.FunctionToolResult) string {
	var sb strings.Builder
	for _, blk := range tr.Content {
		if blk != nil && blk.Text != nil {
			sb.WriteString(blk.Text.Text)
		}
	}
	return sb.String()
}

func extractCompactedEventIDs(text string) []string {
	matches := compactEventIDRE.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, min(len(matches), historyCompactMaxEventIDs))
	out := make([]string, 0, min(len(matches), historyCompactMaxEventIDs))
	for _, m := range matches {
		id := m[1]
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) >= historyCompactMaxEventIDs {
			break
		}
	}
	return out
}

func formatCompactedToolStub(toolName string, origBytes int, eventIDs []string) string {
	if toolName == "" {
		toolName = "tool"
	}
	sizeKB := float64(origBytes) / 1024.0
	if len(eventIDs) == 0 {
		return fmt.Sprintf("[compacted earlier %s output (%.1f KiB); re-run the tool if you need its full text again]", toolName, sizeKB)
	}
	return fmt.Sprintf("[compacted earlier %s output (%.1f KiB); referenced event_ids: %s — call expand or re-run the tool if you need its full text again]",
		toolName, sizeKB, strings.Join(eventIDs, ", "))
}
