package adminui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRenderAskMarkdownSupportsSlackDialect(t *testing.T) {
	got := string(renderAskMarkdown("*bold* and <https://example.com/a|a link>\n* list item", true))
	assert.Contains(t, got, "<strong>bold</strong>")
	assert.Contains(t, got, `<a href="https://example.com/a"`)
	assert.Contains(t, got, `>a link</a>`)
	assert.Contains(t, got, "<li>list item</li>")
}

func TestRenderAskMarkdownRejectsUnsafeHTMLAndLinks(t *testing.T) {
	got := string(renderAskMarkdown(`<script>alert(1)</script> [click](javascript:alert(2)) [creds](https://user:pass@example.com)`, false))
	assert.NotContains(t, strings.ToLower(got), "<script")
	assert.NotContains(t, strings.ToLower(got), `href="javascript:`)
	assert.NotContains(t, strings.ToLower(got), `href="https://user:pass@`)
	assert.Contains(t, got, "click")
}

func TestSlackMarkdownDoesNotRewriteBullets(t *testing.T) {
	got := string(renderAskMarkdown("* first\n* second", true))
	assert.Contains(t, got, "<ul>")
	assert.Contains(t, got, "<li>first</li>")
	assert.Contains(t, got, "<li>second</li>")
}

func TestRenderAskMarkdownUnlabelledCodeFence(t *testing.T) {
	got := string(renderAskMarkdown("```\n- not a list\n```go\n<tag>\n```\nafter", false))
	assert.Equal(t, 1, strings.Count(got, "<pre><code>"), "must open exactly one <pre><code> block: %s", got)
	assert.Equal(t, 1, strings.Count(got, "</code></pre>"), "must close the code block: %s", got)
	assert.NotContains(t, got, "<ul>", "lines inside unlabelled fence must not be parsed as markdown: %s", got)
	assert.Contains(t, got, "- not a list\n```go\n&lt;tag&gt;\n</code></pre>")
	assert.Contains(t, got, "<p>after</p>")

	nested := string(renderAskMarkdown("````md\n```go\nfmt.Println()\n```\n````\ndone", false))
	assert.Contains(t, nested, `<pre><code class="language-md">`)
	assert.Contains(t, nested, "```go\nfmt.Println()\n```\n</code></pre>")
	assert.Contains(t, nested, "<p>done</p>")
}

func TestPlainAskPreviewMatchesTruncatedPlainAskText(t *testing.T) {
	long := strings.Repeat("### Heading\n- *bold* and [link](https://example.com) with `code` and <https://slack.example/x|Slack>\n\n", 80)
	assert.Equal(t, truncateRunes(plainAskText(long), askPreviewLength), plainAskPreview(long, askPreviewLength))
	assert.Equal(t, truncateRunes(plainAskText(long), 120), plainAskPreview(long, 120))
}

func BenchmarkRenderAskMarkdown(b *testing.B) {
	answer := strings.Repeat("We checked *service_name_v2* in [ENG-123](https://linear.app/x/issue/ENG-123) and `internal/ask/service.go` — looks healthy.\n\n", 120)
	b.Run("answer_16KiB", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(answer)))
		for b.Loop() {
			_ = renderAskMarkdown(answer, false)
		}
	})
	b.Run("plainAskPreview_16KiB", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(answer)))
		for b.Loop() {
			_ = plainAskPreview(answer, askPreviewLength)
		}
	})
}
