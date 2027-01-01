package ask

import (
	"fmt"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"
)

func TestCompactHistoryForReplayPreservesRecentExchangesAndCompactsOldToolOutputs(t *testing.T) {
	t.Parallel()

	// Build a 6-exchange conversation where every exchange runs a 30 KiB retrieve tool result.
	var history []StoredMessage
	turn := 0
	for ex := 1; ex <= 6; ex++ {
		turn++
		history = append(history, StoredMessage{
			Turn:    turn,
			Message: NewAgenticUserText(fmt.Sprintf("Question %d about system state?", ex)),
		})
		callID := fmt.Sprintf("call_%d", ex)
		turn++
		history = append(history, StoredMessage{
			Turn: turn,
			Message: &schema.AgenticMessage{
				Role: schema.AgenticRoleTypeAssistant,
				ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolCall{
					CallID: callID, Name: "retrieve", Arguments: `{"question":"test"}`,
				})},
			},
		})
		bigPayload := fmt.Sprintf(`{"hits":[{"event_id":%d,"content":"%s"},{"event_id":%d,"content":"%s"}]}`,
			ex*100+1, strings.Repeat("verbose corpus text ", 800),
			ex*100+2, strings.Repeat("more corpus detail ", 800))
		turn++
		history = append(history, StoredMessage{
			Turn:    turn,
			Message: newAgenticToolResult(callID, "retrieve", bigPayload),
		})
		turn++
		history = append(history, StoredMessage{
			Turn: turn,
			Message: &schema.AgenticMessage{
				Role: schema.AgenticRoleTypeAssistant,
				ContentBlocks: []*schema.ContentBlock{
					{AssistantGenText: &schema.AssistantGenText{Text: fmt.Sprintf("Final answer %d.", ex)}},
				},
			},
		})
	}

	origBytes := measureHistoryBytes(history)
	compacted := compactHistoryForReplay(history)
	require.Len(t, compacted, len(history))

	compactedBytes := measureAgenticSliceBytes(compacted)
	t.Logf("history compaction: orig=%d bytes -> compacted=%d bytes (%.1f%% reduction)",
		origBytes, compactedBytes, 100.0*(1.0-float64(compactedBytes)/float64(origBytes)))
	require.Less(t, compactedBytes, origBytes/2, "older 4 of 6 bulky exchanges should shrink total bytes by >50%%")

	// Exchanges 1..4 (indices 0..15): tool results at indices 2, 6, 10, 14 are compacted,
	// keeping CallID, Name, and referenced event_ids; original StoredMessage is never mutated.
	for ex := 1; ex <= 4; ex++ {
		idx := (ex-1)*4 + 2
		origTR := AgenticMessageToolResults(history[idx].Message)[0]
		compTR := AgenticMessageToolResults(compacted[idx])[0]
		require.Greater(t, len(joinToolResultText(&origTR)), 20000, "original persisted history must not be mutated")
		require.Equal(t, origTR.CallID, compTR.CallID)
		require.Equal(t, origTR.Name, compTR.Name)
		stub := joinToolResultText(&compTR)
		require.Less(t, len(stub), 300)
		require.Contains(t, stub, "compacted earlier retrieve output")
		require.Contains(t, stub, fmt.Sprintf("%d", ex*100+1))
		require.Contains(t, stub, fmt.Sprintf("%d", ex*100+2))
	}

	// Last 2 exchanges (exchanges 5 and 6, indices 16..23) are replayed byte-for-byte verbatim
	// so provider prompt caches and active follow-up detail stay 100% intact.
	for i := 16; i < len(history); i++ {
		require.Same(t, history[i].Message, compacted[i], "recent exchange message %d should be untouched", i)
	}
}

func TestCompactHistoryForReplayLeavesShortToolResultsUntouched(t *testing.T) {
	t.Parallel()
	var history []StoredMessage
	for ex := 1; ex <= 4; ex++ {
		history = append(history,
			StoredMessage{Turn: ex*2 - 1, Message: NewAgenticUserText(fmt.Sprintf("Q%d", ex))},
			StoredMessage{Turn: ex * 2, Message: newAgenticToolResult(fmt.Sprintf("c%d", ex), "retrieve", `{"hits":[{"event_id":1,"content":"tiny"}]}`)},
		)
	}
	compacted := compactHistoryForReplay(history)
	for i := range history {
		require.Same(t, history[i].Message, compacted[i])
	}
}

func TestExtractCompactedEventIDsEdgeCases(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	sb.WriteString(`{"event_id":0,"event_id": "str","event_id" : 42,"event_id":42`)
	for i := 100; i < 130; i++ {
		fmt.Fprintf(&sb, `,"event_id":\t%d`, i)
	}
	sb.WriteString(`}`)
	// Note literal "\t" is not whitespace; verify real whitespace and cap at 15.
	raw := strings.ReplaceAll(sb.String(), `\t`, "\t")
	ids := extractCompactedEventIDs(raw)
	require.Len(t, ids, historyCompactMaxEventIDs)
	require.Equal(t, "42", ids[0])
	require.Equal(t, "100", ids[1])
	require.Equal(t, "113", ids[14])
}

func measureHistoryBytes(history []StoredMessage) int {
	msgs := make([]*schema.AgenticMessage, len(history))
	for i, s := range history {
		msgs[i] = s.Message
	}
	return measureAgenticSliceBytes(msgs)
}

func measureAgenticSliceBytes(msgs []*schema.AgenticMessage) int {
	total := 0
	for _, m := range msgs {
		for _, text := range agenticMessageAllTexts(m) {
			total += len(text)
		}
	}
	return total
}
