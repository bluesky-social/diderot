package github

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bluesky-social/diderot/internal/identity"
	"github.com/bluesky-social/diderot/internal/settings"
	"github.com/bluesky-social/diderot/internal/source"
	"github.com/bluesky-social/diderot/internal/worker"
)

// Info is GitHub's fixed source metadata.
func (Connector) Info() source.Info {
	return source.Info{
		EventSource:     ConnectorName,
		Title:           "GitHub",
		ResultNoun:      "GitHub",
		Summary:         "Pull requests, issues, and discussions from configured GitHub repositories.",
		ToolDescription: "GitHub pull requests (descriptions, review threads, changed file paths), issues, and discussions from indexed repositories. Use github for why changes were made, design trade-offs in PR reviews, and issue discussions.",
		ActorRole:       identity.RoleIssueCreator,
		IdentityNamespace: func(string) string {
			return "github_user"
		},
	}
}

// Run polls the configured GitHub repositories for updated PRs, Issues, and
// Discussions on the leader until ctx ends.
func (c Connector) Run(ctx context.Context, deps source.Deps, resolved settings.Resolved) error {
	cli, err := c.NewClient(resolved)
	if err != nil {
		return err
	}
	lookback := int(resolved.Int(FieldLookbackDays))
	if lookback < minLookbackDays {
		lookback = defaultLookbackDay
	}
	cfg := syncConfig{
		Repos:              resolved.List(FieldRepos),
		IncludeDiscussions: resolved.Bool(FieldIncludeDiscussions),
		LookbackDays:       lookback,
		Filter: filterOptions{
			ExcludeBots:    resolved.Bool(FieldExcludeBots),
			ExcludeAuthors: resolved.List(FieldExcludeAuthors),
		},
	}
	interval := max(resolved.Duration(FieldSyncInterval), minSyncInterval)

	sup := worker.NewSupervisor(deps.Logger, deps.Metrics)
	sup.AddRunner(worker.Runner{
		Name:     "github-sync",
		Interval: interval,
		BootTick: true,
		Run: func(ctx context.Context) error {
			return syncPass(ctx, deps, cli, cfg)
		},
	})
	sup.Run(ctx)
	return nil
}

// Expand returns the full stored Markdown body of a GitHub PR, Issue, or
// Discussion. The caller has already verified the event's visibility scope.
func (Connector) Expand(ctx context.Context, deps source.Deps, eventID int64, _ []string) (source.Expanded, error) {
	stored, err := deps.Sink.StoredBody(ctx, eventID)
	if err != nil {
		return source.Expanded{}, err
	}
	if stored.Source != ConnectorName {
		return source.Expanded{}, source.ErrNotExpandable
	}
	return source.Expanded{Content: stored.Body}, nil
}

// Backfill describes the manual re-sync form on /admin/connectors/github.
func (Connector) Backfill() source.Backfill {
	return source.Backfill{
		Summary: "Re-read pull requests, issues, and discussions from GitHub over the lookback window.",
		Confirm: "Re-read GitHub repositories on the next sync pass",
		Action:  "Start GitHub backfill",
		Fields: []settings.Field{
			{
				Key:   "repo",
				Label: "Repository (optional)",
				Kind:  settings.KindText,
				Help:  "Limit the backfill to one owner/repo, or leave blank for every configured repository.",
			},
			{
				Key:   "lookback_days",
				Label: "Lookback days (optional)",
				Kind:  settings.KindText,
				Help:  "Override how many days of history to re-read (1 to 3650). Leave blank to use the connector's default.",
			},
		},
	}
}

// RequestBackfill records a backfill request in durable source state for the
// leader's sync worker to execute on its next tick.
func (Connector) RequestBackfill(ctx context.Context, deps source.Deps, args settings.Values) (time.Time, error) {
	req := backfillRequest{RequestedAt: time.Now().UTC()}
	if rawRepo, _ := args["repo"].(string); strings.TrimSpace(rawRepo) != "" {
		slug := strings.ToLower(strings.Trim(strings.TrimSpace(rawRepo), "/"))
		if !repoNameRE.MatchString(slug) {
			return time.Time{}, fmt.Errorf("repo %q must be owner/repo", rawRepo)
		}
		req.Repo = slug
	}
	if rawDays, _ := args["lookback_days"].(string); strings.TrimSpace(rawDays) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(rawDays))
		if err != nil || n < minLookbackDays || n > maxLookbackDays {
			return time.Time{}, fmt.Errorf("lookback_days must be between %d and %d", minLookbackDays, maxLookbackDays)
		}
		req.LookbackDays = n
	}
	if err := deps.State.Set(ctx, backfillRequestKey, req); err != nil {
		return time.Time{}, fmt.Errorf("github: record backfill request: %w", err)
	}
	return req.RequestedAt, nil
}
