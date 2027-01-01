package github

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bluesky-social/diderot/internal/events"
)

// knownBotLogins catches well-known CI/dependency bots whose GitHub login does
// not carry the "[bot]" suffix.
var knownBotLogins = map[string]struct{}{
	"dependabot":                    {},
	"dependabot-preview":            {},
	"renovate":                      {},
	"github-actions":                {},
	"codecov":                       {},
	"vercel":                        {},
	"netlify":                       {},
	"coderabbitai":                  {},
	"copilot-pull-request-reviewer": {},
	"mergify":                       {},
}

// filterOptions controls bot and author noise filtering during rendering.
type filterOptions struct {
	ExcludeBots    bool
	ExcludeAuthors []string
}

func (f filterOptions) skipAuthor(a *Actor) bool {
	if a == nil {
		return false
	}
	login := strings.ToLower(strings.TrimSpace(a.Login))
	if login != "" && slices.Contains(f.ExcludeAuthors, login) {
		return true
	}
	if !f.ExcludeBots {
		return false
	}
	if strings.EqualFold(a.TypeName, "Bot") || strings.HasSuffix(login, "[bot]") {
		return true
	}
	_, known := knownBotLogins[login]
	return known
}

// PRExternalID is the stable external_id for a GitHub pull request.
func PRExternalID(repo string, number int) string {
	return fmt.Sprintf("%s/pull/%d", strings.ToLower(repo), number)
}

// IssueExternalID is the stable external_id for a GitHub issue.
func IssueExternalID(repo string, number int) string {
	return fmt.Sprintf("%s/issues/%d", strings.ToLower(repo), number)
}

// DiscussionExternalID is the stable external_id for a GitHub discussion.
func DiscussionExternalID(repo string, number int) string {
	return fmt.Sprintf("%s/discussions/%d", strings.ToLower(repo), number)
}

func scopeForRepo(isPrivate bool) string {
	if isPrivate {
		return events.ScopeInternal
	}
	return events.ScopePublic
}

func actorFields(a *Actor) (display, canonical, id string) {
	if a == nil {
		return "", "", ""
	}
	login := strings.ToLower(strings.TrimSpace(a.Login))
	display = strings.TrimSpace(a.Name)
	if display == "" && login != "" {
		display = "@" + login
	}
	id = login
	email := strings.ToLower(strings.TrimSpace(a.Email))
	if email != "" && strings.Contains(email, "@") && strings.Contains(email[strings.IndexByte(email, '@')+1:], ".") {
		canonical = email
	} else if login != "" {
		canonical = "github:" + login
	}
	return display, canonical, id
}

func formatActorLabel(a *Actor) string {
	if a == nil || strings.TrimSpace(a.Login) == "" {
		return "ghost"
	}
	if name := strings.TrimSpace(a.Name); name != "" {
		return fmt.Sprintf("%s (@%s)", name, a.Login)
	}
	return "@" + a.Login
}

// RenderPullRequest converts a PullRequest into an events.Event. Returns
// (ev, true) when the PR should be indexed, or (zero, false) when filtered out.
func RenderPullRequest(repo string, isPrivate bool, pr PullRequest, opts filterOptions) (events.Event, bool) {
	if opts.skipAuthor(pr.Author) {
		return events.Event{}, false
	}
	repo = strings.ToLower(strings.TrimSpace(repo))
	title := fmt.Sprintf("%s#%d: %s", repo, pr.Number, strings.TrimSpace(pr.Title))

	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", title)
	state := strings.ToLower(pr.State)
	if pr.IsDraft && state == "open" {
		state = "draft"
	}
	fmt.Fprintf(&sb, "- **Type:** Pull Request (%s)\n", state)
	fmt.Fprintf(&sb, "- **Repository:** %s\n", repo)
	if pr.Author != nil && pr.Author.Login != "" {
		fmt.Fprintf(&sb, "- **Author:** %s\n", formatActorLabel(pr.Author))
	}
	if pr.MergedAt != nil {
		if pr.MergedBy != nil && pr.MergedBy.Login != "" {
			fmt.Fprintf(&sb, "- **Merged by:** @%s on %s\n", pr.MergedBy.Login, pr.MergedAt.UTC().Format(time.DateOnly))
		} else {
			fmt.Fprintf(&sb, "- **Merged on:** %s\n", pr.MergedAt.UTC().Format(time.DateOnly))
		}
	}
	if len(pr.Labels) > 0 {
		fmt.Fprintf(&sb, "- **Labels:** %s\n", strings.Join(pr.Labels, ", "))
	}
	if len(pr.Files) > 0 {
		total := max(pr.TotalFileCount, len(pr.Files))
		paths := make([]string, 0, len(pr.Files))
		for _, f := range pr.Files {
			if f.Path != "" {
				paths = append(paths, "`"+f.Path+"`")
			}
		}
		if len(paths) > 0 {
			fmt.Fprintf(&sb, "- **Changed files (%d):** %s\n", total, strings.Join(paths, ", "))
		}
	}

	if desc := strings.TrimSpace(pr.Body); desc != "" {
		sb.WriteString("\n## Description\n\n")
		sb.WriteString(desc)
		sb.WriteByte('\n')
	}

	var discussion strings.Builder
	for _, rv := range pr.Reviews {
		// Never publish unsubmitted PENDING draft reviews (visible only to the
		// token owner on GitHub) into the shared repository corpus.
		if strings.EqualFold(rv.State, "PENDING") || opts.skipAuthor(rv.Author) {
			continue
		}
		rvBody := strings.TrimSpace(rv.Body)
		var inlineComments []Comment
		for _, cm := range rv.Comments {
			if opts.skipAuthor(cm.Author) || strings.TrimSpace(cm.Body) == "" {
				continue
			}
			inlineComments = append(inlineComments, cm)
		}
		if rvBody == "" && len(inlineComments) == 0 {
			continue
		}
		fmt.Fprintf(&discussion, "\n### %s (%s, %s)\n\n",
			formatActorLabel(rv.Author), rv.State, rv.SubmittedAt.UTC().Format(time.DateOnly))
		if rvBody != "" {
			discussion.WriteString(rvBody)
			discussion.WriteByte('\n')
		}
		for _, cm := range inlineComments {
			if cm.Path != "" {
				fmt.Fprintf(&discussion, "\n#### On `%s`:\n\n", cm.Path)
			} else {
				discussion.WriteByte('\n')
			}
			discussion.WriteString(strings.TrimSpace(cm.Body))
			discussion.WriteByte('\n')
		}
	}
	for _, cm := range pr.Comments {
		if opts.skipAuthor(cm.Author) {
			continue
		}
		body := strings.TrimSpace(cm.Body)
		if body == "" {
			continue
		}
		fmt.Fprintf(&discussion, "\n### %s (%s)\n\n%s\n",
			formatActorLabel(cm.Author), cm.CreatedAt.UTC().Format(time.DateOnly), body)
	}
	if discussion.Len() > 0 {
		sb.WriteString("\n## Reviews & Comments\n")
		sb.WriteString(discussion.String())
	}

	body := strings.TrimSpace(sb.String())
	if strings.TrimSpace(events.SanitizeText(body)) == "" {
		return events.Event{}, false
	}

	display, canonical, actorID := actorFields(pr.Author)
	raw, _ := json.Marshal(map[string]any{
		"kind": "pull_request", "repo": repo, "number": pr.Number,
		"state": state, "updated_at": pr.UpdatedAt.UTC(),
	})
	occurredAt := pr.UpdatedAt
	if occurredAt.IsZero() {
		occurredAt = pr.CreatedAt
	}
	return events.Event{
		Source:         ConnectorName,
		ExternalID:     PRExternalID(repo, pr.Number),
		OccurredAt:     occurredAt.UTC(),
		Actor:          display,
		ActorCanonical: canonical,
		ActorID:        actorID,
		Title:          title,
		Body:           body,
		URL:            pr.URL,
		Raw:            raw,
		ContextPrefix:  fmt.Sprintf("GitHub PR in %s: %s", repo, strings.TrimSpace(pr.Title)),
		Scope:          scopeForRepo(isPrivate),
	}, true
}

// RenderIssue converts an Issue into an events.Event.
func RenderIssue(repo string, isPrivate bool, iss Issue, opts filterOptions) (events.Event, bool) {
	if opts.skipAuthor(iss.Author) {
		return events.Event{}, false
	}
	repo = strings.ToLower(strings.TrimSpace(repo))
	title := fmt.Sprintf("%s#%d: %s", repo, iss.Number, strings.TrimSpace(iss.Title))

	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", title)
	state := strings.ToLower(iss.State)
	if iss.StateReason != "" {
		state += " (" + strings.ToLower(iss.StateReason) + ")"
	}
	fmt.Fprintf(&sb, "- **Type:** Issue (%s)\n", state)
	fmt.Fprintf(&sb, "- **Repository:** %s\n", repo)
	if iss.Author != nil && iss.Author.Login != "" {
		fmt.Fprintf(&sb, "- **Author:** %s\n", formatActorLabel(iss.Author))
	}
	if len(iss.Assignees) > 0 {
		fmt.Fprintf(&sb, "- **Assignees:** %s\n", strings.Join(iss.Assignees, ", "))
	}
	if len(iss.Labels) > 0 {
		fmt.Fprintf(&sb, "- **Labels:** %s\n", strings.Join(iss.Labels, ", "))
	}

	if desc := strings.TrimSpace(iss.Body); desc != "" {
		sb.WriteString("\n## Description\n\n")
		sb.WriteString(desc)
		sb.WriteByte('\n')
	}

	var comments strings.Builder
	for _, cm := range iss.Comments {
		if opts.skipAuthor(cm.Author) {
			continue
		}
		body := strings.TrimSpace(cm.Body)
		if body == "" {
			continue
		}
		fmt.Fprintf(&comments, "\n### %s (%s)\n\n%s\n",
			formatActorLabel(cm.Author), cm.CreatedAt.UTC().Format(time.DateOnly), body)
	}
	if comments.Len() > 0 {
		sb.WriteString("\n## Comments\n")
		sb.WriteString(comments.String())
	}

	body := strings.TrimSpace(sb.String())
	if strings.TrimSpace(events.SanitizeText(body)) == "" {
		return events.Event{}, false
	}

	display, canonical, actorID := actorFields(iss.Author)
	raw, _ := json.Marshal(map[string]any{
		"kind": "issue", "repo": repo, "number": iss.Number,
		"state": strings.ToLower(iss.State), "updated_at": iss.UpdatedAt.UTC(),
	})
	occurredAt := iss.UpdatedAt
	if occurredAt.IsZero() {
		occurredAt = iss.CreatedAt
	}
	return events.Event{
		Source:         ConnectorName,
		ExternalID:     IssueExternalID(repo, iss.Number),
		OccurredAt:     occurredAt.UTC(),
		Actor:          display,
		ActorCanonical: canonical,
		ActorID:        actorID,
		Title:          title,
		Body:           body,
		URL:            iss.URL,
		Raw:            raw,
		ContextPrefix:  fmt.Sprintf("GitHub issue in %s: %s", repo, strings.TrimSpace(iss.Title)),
		Scope:          scopeForRepo(isPrivate),
	}, true
}

// RenderDiscussion converts a Discussion into an events.Event.
func RenderDiscussion(repo string, isPrivate bool, d Discussion, opts filterOptions) (events.Event, bool) {
	if opts.skipAuthor(d.Author) {
		return events.Event{}, false
	}
	repo = strings.ToLower(strings.TrimSpace(repo))
	title := fmt.Sprintf("%s#%d: %s", repo, d.Number, strings.TrimSpace(d.Title))

	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", title)
	fmt.Fprintf(&sb, "- **Type:** Discussion")
	if d.Category != "" {
		fmt.Fprintf(&sb, " (%s)", d.Category)
	}
	sb.WriteByte('\n')
	fmt.Fprintf(&sb, "- **Repository:** %s\n", repo)
	if d.Author != nil && d.Author.Login != "" {
		fmt.Fprintf(&sb, "- **Author:** %s\n", formatActorLabel(d.Author))
	}

	if desc := strings.TrimSpace(d.Body); desc != "" {
		sb.WriteString("\n## Body\n\n")
		sb.WriteString(desc)
		sb.WriteByte('\n')
	}

	if d.Answer != nil && !opts.skipAuthor(d.Answer.Author) && strings.TrimSpace(d.Answer.Body) != "" {
		fmt.Fprintf(&sb, "\n## Accepted Answer\n\n### %s (%s)\n\n%s\n",
			formatActorLabel(d.Answer.Author), d.Answer.CreatedAt.UTC().Format(time.DateOnly), strings.TrimSpace(d.Answer.Body))
	}

	var comments strings.Builder
	for _, cm := range d.Comments {
		if !opts.skipAuthor(cm.Author) && strings.TrimSpace(cm.Body) != "" {
			fmt.Fprintf(&comments, "\n### %s (%s)\n\n%s\n",
				formatActorLabel(cm.Author), cm.CreatedAt.UTC().Format(time.DateOnly), strings.TrimSpace(cm.Body))
		}
		for _, rep := range cm.Replies {
			if opts.skipAuthor(rep.Author) || strings.TrimSpace(rep.Body) == "" {
				continue
			}
			fmt.Fprintf(&comments, "\n#### Reply by %s (%s)\n\n%s\n",
				formatActorLabel(rep.Author), rep.CreatedAt.UTC().Format(time.DateOnly), strings.TrimSpace(rep.Body))
		}
	}
	if comments.Len() > 0 {
		sb.WriteString("\n## Comments\n")
		sb.WriteString(comments.String())
	}

	body := strings.TrimSpace(sb.String())
	if strings.TrimSpace(events.SanitizeText(body)) == "" {
		return events.Event{}, false
	}

	display, canonical, actorID := actorFields(d.Author)
	raw, _ := json.Marshal(map[string]any{
		"kind": "discussion", "repo": repo, "number": d.Number,
		"category": d.Category, "updated_at": d.UpdatedAt.UTC(),
	})
	occurredAt := d.UpdatedAt
	if occurredAt.IsZero() {
		occurredAt = d.CreatedAt
	}
	return events.Event{
		Source:         ConnectorName,
		ExternalID:     DiscussionExternalID(repo, d.Number),
		OccurredAt:     occurredAt.UTC(),
		Actor:          display,
		ActorCanonical: canonical,
		ActorID:        actorID,
		Title:          title,
		Body:           body,
		URL:            d.URL,
		Raw:            raw,
		ContextPrefix:  fmt.Sprintf("GitHub discussion in %s: %s", repo, strings.TrimSpace(d.Title)),
		Scope:          scopeForRepo(isPrivate),
	}, true
}
