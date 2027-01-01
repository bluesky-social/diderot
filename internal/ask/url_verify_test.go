package ask

import (
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"

	"github.com/bluesky-social/diderot/internal/retrieve"
)

func TestVerifyAndSanitizeAnswerURLs(t *testing.T) {
	t.Parallel()

	acc := &citationAccumulator{
		hits: []retrieve.Hit{
			{EventID: 11, URL: "https://example.slack.com/archives/C1/p1700000000000100"},
			{EventID: 22, URL: "https://sessions.internal/sessions/abc?start=25&end=30"},
			{EventID: 33, URL: "https://www.notion.so/myorg/Runbook-0123456789abcdef0123456789abcdef"},
		},
	}
	refs := []ResolvedReference{{
		Reference: CorpusReference{Kind: ReferenceNotionPage, Raw: "https://www.notion.so/myorg/Spec-fedcba9876543210fedcba9876543210"},
		EventID:   44,
		Content:   "See also https://grafana.internal/d/diderot?orgId=1&var-env=prod",
	}}
	history := []StoredMessage{{
		Turn: 1,
		Message: newAgenticToolResult("call_1", "expand",
			`{"content":"Check https://linear.app/bsky/issue/PLA-1337?tab=comments\u0026sort=asc"}`),
	}}
	turnToolURLs := extractURLsFromToolOutput(
		`{"url":"https://docs.example.com/guide?a=1\u0026b=2","body":"ref https://status.example.com/inc/42"}`,
	)

	allowed := buildGroundedURLSet(acc, refs, "check https://user.example.com/pasted", "thread https://thread.example.com/ctx", history, turnToolURLs)

	// 1. All legitimately grounded URLs pass untouched (exact, padded session, fragment/trailing slash,
	//    JSON-escaped query URL, history URL, user-pasted URL, thread-context URL).
	goodAnswer := `Summary:
- Slack: <https://example.slack.com/archives/C1/p1700000000000100|discussion>
- Session (padded): [session](https://sessions.internal/sessions/abc?end=50&start=5)
- Notion with anchor: [runbook](https://www.notion.so/myorg/Runbook-0123456789abcdef0123456789abcdef#failover)
- Grafana from ref body: https://grafana.internal/d/diderot?orgId=1&var-env=prod
- Prior turn Linear: https://linear.app/bsky/issue/PLA-1337?tab=comments&sort=asc
- Current tool JSON-escaped: https://docs.example.com/guide?a=1&b=2
- User link: https://user.example.com/pasted and thread link: https://thread.example.com/ctx`

	cleaned, removed := verifyAndSanitizeAnswerURLs(goodAnswer, allowed)
	require.Empty(t, removed)
	require.Equal(t, goodAnswer, cleaned)

	// 2. Hallucinated URLs in markdown, Slack mrkdwn, angle brackets, and bare form are neutralized
	//    while grounded links in the same answer stay untouched.
	mixedAnswer := `Real [thread](https://example.slack.com/archives/C1/p1700000000000100) and ` +
		`fake [PR #9999](https://github.com/bluesky-social/diderot/pull/9999) plus ` +
		`Slack <https://example.slack.com/archives/C999/p9999999999999999|invented thread>, ` +
		`angle <https://fabricated.example.com/secret>, and bare https://hallucinated.example.com/doc.`

	cleaned, removed = verifyAndSanitizeAnswerURLs(mixedAnswer, allowed)
	require.Len(t, removed, 4)
	require.Contains(t, cleaned, "[thread](https://example.slack.com/archives/C1/p1700000000000100)")
	require.Contains(t, cleaned, "fake PR #9999")
	require.Contains(t, cleaned, "Slack invented thread")
	require.NotContains(t, cleaned, "pull/9999")
	require.NotContains(t, cleaned, "p9999999999999999")
	require.NotContains(t, cleaned, "fabricated.example.com")
	require.NotContains(t, cleaned, "hallucinated.example.com")
	require.Equal(t, 2, len(extractURLsFromToolOutput(cleaned))+1) // only the 1 real URL remains
	require.Equal(t, []string{"https://example.slack.com/archives/C1/p1700000000000100"}, extractURLsFromToolOutput(cleaned))

	// 3. Query-string tampering on an allowed host/path is NOT considered grounded.
	tampered := "See [wrong range](https://sessions.internal/sessions/abc?start=999&end=1000)"
	cleaned, removed = verifyAndSanitizeAnswerURLs(tampered, allowed)
	require.Len(t, removed, 1)
	require.Equal(t, "See wrong range", cleaned)

	// 4. Short ungrounded URL sharing a prefix with a longer grounded citation
	//    must NOT corrupt the longer grounded URL.
	prefixAllowed := buildGroundedURLSet(&citationAccumulator{
		hits: []retrieve.Hit{{EventID: 1, URL: "https://example.org/issues/123"}},
	}, nil, "", "", nil, nil)
	prefixAnswer := "See https://example.org/issues/1 and [real](https://example.org/issues/123)"
	cleaned, removed = verifyAndSanitizeAnswerURLs(prefixAnswer, prefixAllowed)
	require.Equal(t, []string{"https://example.org/issues/1"}, removed)
	require.Equal(t, "See [unverified link removed] and [real](https://example.org/issues/123)", cleaned)

	// 5. Prior assistant-generated text never self-certifies a hallucinated link.
	assistantOnlyHistory := []StoredMessage{{
		Turn: 1,
		Message: &schema.AgenticMessage{
			Role: schema.AgenticRoleTypeAssistant,
			ContentBlocks: []*schema.ContentBlock{
				{AssistantGenText: &schema.AssistantGenText{Text: "I guessed https://hallucinated.example.org/prior"}},
			},
		},
	}}
	noSelfCert := buildGroundedURLSet(nil, nil, "", "", assistantOnlyHistory, nil)
	cleaned, removed = verifyAndSanitizeAnswerURLs("See https://hallucinated.example.org/prior", noSelfCert)
	require.Len(t, removed, 1)
	require.Equal(t, "See [unverified link removed]", cleaned)

	// 6. Percent-encoded trailing %2F is not collapsed to a literal slash.
	encAllowed := buildGroundedURLSet(&citationAccumulator{
		hits: []retrieve.Hit{{EventID: 1, URL: "https://example.org/item/42"}},
	}, nil, "", "", nil, nil)
	_, removed = verifyAndSanitizeAnswerURLs("See https://example.org/item/42%2F", encAllowed)
	require.Len(t, removed, 1)
}

func TestAgenticMessageAllTextsExtractsAllBlockKinds(t *testing.T) {
	t.Parallel()
	msg := &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{
			{AssistantGenText: &schema.AssistantGenText{Text: "hello https://a.example.com"}},
		},
	}
	require.Equal(t, []string{"hello https://a.example.com"}, agenticMessageAllTexts(msg))
}

func TestExtractURLsFromToolOutputJSONEdgeCases(t *testing.T) {
	t.Parallel()

	// Escaped quotes, double-backslash before closing quote, escaped slashes,
	// unicode \u0026, and URL-like object keys (keys skipped, values kept).
	raw := `{"https://key-only.example.com/skip":"val with \"quote\" and https:\/\/escaped.example.com\/path?a=1\u0026b=2","trail":"ends with slash \\","next":"https://after-slash.example.com/ok"}`
	got := extractURLsFromToolOutput(raw)
	require.Equal(t, []string{
		"https://escaped.example.com/path?a=1&b=2",
		"https://after-slash.example.com/ok",
	}, got)

	// Malformed JSON starting with '{' and containing bare URL falls back to urlx.
	malformed := `{not valid json see https://fallback.example.com/doc }`
	require.Equal(t, []string{"https://fallback.example.com/doc"}, extractURLsFromToolOutput(malformed))

	// Plain text without http returns nil cheaply.
	require.Nil(t, extractURLsFromToolOutput(`{"hits":[{"event_id":1,"content":"no links here"}]}`))
}
