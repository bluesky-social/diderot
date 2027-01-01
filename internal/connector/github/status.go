package github

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/bluesky-social/diderot/internal/settings"
	"github.com/bluesky-social/diderot/internal/source"
)

// Status reports GitHub sync progress on /admin/connectors/github from durable
// source state so every replica renders the same status.
func (Connector) Status(ctx context.Context, deps source.Deps) (settings.Status, error) {
	var state syncState
	found, err := deps.State.Get(ctx, syncStateKey, &state)
	if err != nil {
		return settings.Status{}, err
	}
	if !found || state.LastSyncAt.IsZero() {
		return settings.Status{
			Rows: []settings.StatusRow{{Label: "Last sync", Value: "not yet run"}},
		}, nil
	}

	var totalPRs, totalIssues, totalDiscussions int64
	var catchingUp []string
	repos := make([]string, 0, len(state.Repos))
	for slug, rs := range state.Repos {
		repos = append(repos, slug)
		totalPRs += rs.PRsIndexed
		totalIssues += rs.IssuesIndexed
		totalDiscussions += rs.DiscussionsIndexed
		if rs.hasPendingResume(true) {
			catchingUp = append(catchingUp, slug)
		}
	}
	sort.Strings(repos)
	sort.Strings(catchingUp)

	rows := []settings.StatusRow{
		{Label: "Last sync", Value: state.LastSyncAt.UTC().Format(time.RFC3339)},
		{Label: "Repositories", Value: fmt.Sprintf("%d (%s)", len(repos), strings.Join(repos, ", "))},
		{Label: "Pull requests written", Value: fmt.Sprintf("%d", totalPRs)},
		{Label: "Issues written", Value: fmt.Sprintf("%d", totalIssues)},
		{Label: "Discussions written", Value: fmt.Sprintf("%d", totalDiscussions)},
	}
	if len(catchingUp) > 0 {
		rows = append(rows, settings.StatusRow{
			Label: "Catch-up in progress",
			Value: fmt.Sprintf("%d (%s)", len(catchingUp), strings.Join(catchingUp, ", ")),
		})
	}
	st := settings.Status{Rows: rows}
	if state.LastError != "" {
		st.Note = "Last sync reported an error: " + state.LastError
	}
	return st, nil
}
