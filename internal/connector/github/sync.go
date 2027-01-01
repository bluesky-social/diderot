package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bluesky-social/diderot/internal/source"
)

const (
	syncStateKey       = "sync_state"
	backfillRequestKey = "backfill_request"
	watermarkOverlap   = 2 * time.Minute
)

// maxPagesPerStream bounds a single tick's pages per stream; when exceeded,
// the stream saves its GraphQL cursor and continues on the next tick. It is a
// var so tests can exercise multi-tick cursor resumption cheaply.
var maxPagesPerStream = 200

type syncState struct {
	LastSyncAt time.Time            `json:"last_sync_at"`
	LastError  string               `json:"last_error,omitempty"`
	Repos      map[string]repoState `json:"repos,omitempty"`
}

type streamResume struct {
	Cursor     string    `json:"cursor,omitempty"`
	PendingMax time.Time `json:"pending_max,omitempty"`
}

type repoState struct {
	IsPrivate           bool         `json:"is_private"`
	VisibilityRecorded  bool         `json:"visibility_recorded,omitempty"`
	PRWatermark         time.Time    `json:"pr_watermark,omitempty"`
	IssueWatermark      time.Time    `json:"issue_watermark,omitempty"`
	DiscussionWatermark time.Time    `json:"discussion_watermark,omitempty"`
	PRResume            streamResume `json:"pr_resume,omitempty"`
	IssueResume         streamResume `json:"issue_resume,omitempty"`
	DiscussionResume    streamResume `json:"discussion_resume,omitempty"`
	BackfillCutoff      time.Time    `json:"backfill_cutoff,omitempty"`
	PRsIndexed          int64        `json:"prs_indexed"`
	IssuesIndexed       int64        `json:"issues_indexed"`
	DiscussionsIndexed  int64        `json:"discussions_indexed"`
	LastSyncedAt        time.Time    `json:"last_synced_at,omitempty"`
	LastError           string       `json:"last_error,omitempty"`
}

func (rs repoState) hasPendingResume(includeDiscussions bool) bool {
	if rs.PRResume.Cursor != "" || rs.IssueResume.Cursor != "" {
		return true
	}
	return includeDiscussions && rs.DiscussionResume.Cursor != ""
}

type backfillRequest struct {
	RequestedAt  time.Time `json:"requested_at"`
	Repo         string    `json:"repo,omitempty"`
	LookbackDays int       `json:"lookback_days,omitempty"`
}

type syncConfig struct {
	Repos              []string
	IncludeDiscussions bool
	LookbackDays       int
	Filter             filterOptions
}

func syncPass(ctx context.Context, deps source.Deps, cli *Client, cfg syncConfig) error {
	var state syncState
	if _, err := deps.State.Get(ctx, syncStateKey, &state); err != nil {
		return fmt.Errorf("github: load state: %w", err)
	}
	if state.Repos == nil {
		state.Repos = make(map[string]repoState)
	}

	// Consume any pending backfill request durably up front: clear target
	// watermarks/resume cursors in syncState, persist syncState first so a
	// crash mid-pass never loses the backfill, and then clear backfill_request
	// atomically only if its RequestedAt still matches (so a newer request
	// filed while this pass runs is never clobbered, and one permanently
	// failing repo cannot force healthy repos to re-backfill on every tick).
	var bf backfillRequest
	hasBF, err := deps.State.Get(ctx, backfillRequestKey, &bf)
	if err != nil {
		return fmt.Errorf("github: load backfill request: %w", err)
	}
	if hasBF && !bf.RequestedAt.IsZero() {
		now := time.Now().UTC()
		for _, slug := range cfg.Repos {
			if bf.Repo != "" && !strings.EqualFold(bf.Repo, slug) {
				continue
			}
			rs := state.Repos[slug]
			rs.PRWatermark = time.Time{}
			rs.IssueWatermark = time.Time{}
			rs.DiscussionWatermark = time.Time{}
			rs.PRResume = streamResume{}
			rs.IssueResume = streamResume{}
			rs.DiscussionResume = streamResume{}
			if bf.LookbackDays > 0 {
				rs.BackfillCutoff = now.Add(-time.Duration(bf.LookbackDays) * 24 * time.Hour)
			} else {
				rs.BackfillCutoff = time.Time{}
			}
			state.Repos[slug] = rs
		}
		if setErr := deps.State.Set(ctx, syncStateKey, state); setErr != nil {
			return fmt.Errorf("github: persist backfill reset: %w", setErr)
		}
		var cur backfillRequest
		if clrErr := deps.State.Update(ctx, backfillRequestKey, &cur, func(found bool) error {
			if found && cur.RequestedAt.Equal(bf.RequestedAt) {
				cur = backfillRequest{}
			}
			return nil
		}); clrErr != nil {
			return fmt.Errorf("github: clear backfill request: %w", clrErr)
		}
	}

	// Tombstone events belonging to repositories removed from settings.
	for slug := range state.Repos {
		if slices.Contains(cfg.Repos, slug) {
			continue
		}
		if _, err := deps.Sink.DeletePattern(ctx, ConnectorName, slug+"/", ""); err != nil {
			return fmt.Errorf("github: delete removed repo %s: %w", slug, err)
		}
		delete(state.Repos, slug)
	}

	defaultCutoff := time.Now().UTC().Add(-time.Duration(cfg.LookbackDays) * 24 * time.Hour)
	var firstErr error

	for _, slug := range cfg.Repos {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		owner, name, ok := splitRepo(slug)
		if !ok {
			continue
		}
		rs := state.Repos[slug]
		info, repoErr := cli.GetRepo(ctx, owner, name)
		if repoErr != nil {
			rs.LastError = describeAPIError(repoErr)
			state.Repos[slug] = rs
			if firstErr == nil {
				firstErr = fmt.Errorf("github: repo %s: %w", slug, repoErr)
			}
			continue
		}

		// Always rescope existing events whenever repository visibility changed
		// (or has not yet been recorded cleanly), even if a prior sync had a
		// partial stream error. Rescope is a no-op when no rows match.
		if !rs.VisibilityRecorded || rs.IsPrivate != info.IsPrivate {
			if _, rescopeErr := deps.Sink.Rescope(ctx, ConnectorName, slug+"/", scopeForRepo(info.IsPrivate)); rescopeErr != nil {
				rs.LastError = rescopeErr.Error()
				state.Repos[slug] = rs
				if firstErr == nil {
					firstErr = fmt.Errorf("github: rescope %s: %w", slug, rescopeErr)
				}
				continue
			}
			rs.VisibilityRecorded = true
		}
		rs.IsPrivate = info.IsPrivate
		rs.LastError = ""

		var repoErrs []error

		// 1. Pull Requests
		prSince := streamCutoff(rs.PRWatermark, rs.BackfillCutoff, defaultCutoff)
		prMax, prWritten, prNextCursor, prErr := syncPRs(ctx, deps, cli, slug, owner, name, info.IsPrivate, prSince, rs.PRResume.Cursor, cfg.Filter)
		rs.PRsIndexed += prWritten
		if prErr != nil {
			if rs.PRResume.Cursor != "" && isInvalidCursorErr(prErr) {
				rs.PRResume = streamResume{}
			} else if prNextCursor != "" {
				applyStreamProgress(&rs.PRWatermark, &rs.PRResume, prMax, prNextCursor)
			}
			repoErrs = append(repoErrs, fmt.Errorf("prs: %w", prErr))
		} else {
			applyStreamProgress(&rs.PRWatermark, &rs.PRResume, prMax, prNextCursor)
		}

		// 2. Issues
		issSince := streamCutoff(rs.IssueWatermark, rs.BackfillCutoff, defaultCutoff)
		issMax, issWritten, issNextCursor, issErr := syncIssues(ctx, deps, cli, slug, owner, name, info.IsPrivate, issSince, rs.IssueResume.Cursor, cfg.Filter)
		rs.IssuesIndexed += issWritten
		if issErr != nil {
			if rs.IssueResume.Cursor != "" && isInvalidCursorErr(issErr) {
				rs.IssueResume = streamResume{}
			} else if issNextCursor != "" {
				applyStreamProgress(&rs.IssueWatermark, &rs.IssueResume, issMax, issNextCursor)
			}
			repoErrs = append(repoErrs, fmt.Errorf("issues: %w", issErr))
		} else {
			applyStreamProgress(&rs.IssueWatermark, &rs.IssueResume, issMax, issNextCursor)
		}

		// 3. Discussions (only when enabled in settings AND enabled on the repo)
		discussionsActive := cfg.IncludeDiscussions && info.HasDiscussionsEnabled
		if discussionsActive {
			discSince := streamCutoff(rs.DiscussionWatermark, rs.BackfillCutoff, defaultCutoff)
			discMax, discWritten, discNextCursor, discErr := syncDiscussions(ctx, deps, cli, slug, owner, name, info.IsPrivate, discSince, rs.DiscussionResume.Cursor, cfg.Filter)
			rs.DiscussionsIndexed += discWritten
			if discErr != nil {
				if rs.DiscussionResume.Cursor != "" && isInvalidCursorErr(discErr) {
					rs.DiscussionResume = streamResume{}
				} else if discNextCursor != "" {
					applyStreamProgress(&rs.DiscussionWatermark, &rs.DiscussionResume, discMax, discNextCursor)
				}
				repoErrs = append(repoErrs, fmt.Errorf("discussions: %w", discErr))
			} else {
				applyStreamProgress(&rs.DiscussionWatermark, &rs.DiscussionResume, discMax, discNextCursor)
			}
		} else {
			rs.DiscussionResume = streamResume{}
		}

		if len(repoErrs) > 0 {
			joined := errors.Join(repoErrs...)
			rs.LastError = joined.Error()
			if firstErr == nil {
				firstErr = fmt.Errorf("github: repo %s: %w", slug, joined)
			}
		} else if !rs.hasPendingResume(discussionsActive) {
			rs.BackfillCutoff = time.Time{}
			rs.LastSyncedAt = time.Now().UTC()
		}
		state.Repos[slug] = rs
	}

	state.LastSyncAt = time.Now().UTC()
	if firstErr != nil {
		state.LastError = firstErr.Error()
	} else {
		state.LastError = ""
	}
	if setErr := deps.State.Set(ctx, syncStateKey, state); setErr != nil {
		return errors.Join(firstErr, fmt.Errorf("github: save state: %w", setErr))
	}
	return firstErr
}

func applyStreamProgress(watermark *time.Time, resume *streamResume, batchMax time.Time, nextCursor string) {
	combinedMax := batchMax
	if resume.PendingMax.After(combinedMax) {
		combinedMax = resume.PendingMax
	}
	if nextCursor != "" {
		resume.Cursor = nextCursor
		resume.PendingMax = combinedMax
		return
	}
	if combinedMax.After(*watermark) {
		*watermark = combinedMax
	}
	*resume = streamResume{}
}

func isInvalidCursorErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "cursor")
}

func streamCutoff(watermark, backfillCutoff, defaultCutoff time.Time) time.Time {
	if watermark.IsZero() {
		if !backfillCutoff.IsZero() {
			return backfillCutoff
		}
		return defaultCutoff
	}
	return watermark.Add(-watermarkOverlap)
}

func syncPRs(
	ctx context.Context,
	deps source.Deps,
	cli *Client,
	slug, owner, name string,
	isPrivate bool,
	since time.Time,
	startCursor string,
	filter filterOptions,
) (maxUpdated time.Time, written int64, resumeCursor string, err error) {
	cursor := startCursor
	lastGoodCursor := startCursor
	var completedMax time.Time
	for page := 0; page < maxPagesPerStream; page++ {
		prs, nextCursor, hasNext, fetchErr := cli.FetchPullRequests(ctx, owner, name, cursor)
		if fetchErr != nil {
			return completedMax, written, lastGoodCursor, fetchErr
		}
		pageMax := completedMax
		stop := false
		for _, pr := range prs {
			if pr.UpdatedAt.Before(since) {
				stop = true
				break
			}
			if pr.UpdatedAt.After(pageMax) {
				pageMax = pr.UpdatedAt
			}
			ev, ok := RenderPullRequest(slug, isPrivate, pr, filter)
			if !ok {
				continue
			}
			res, upErr := deps.Sink.Upsert(ctx, ev)
			if upErr != nil {
				return completedMax, written, lastGoodCursor, upErr
			}
			if !res.NoChange {
				written++
			}
		}
		completedMax = pageMax
		if stop || !hasNext || nextCursor == "" {
			return completedMax, written, "", nil
		}
		cursor = nextCursor
		lastGoodCursor = nextCursor
	}
	return completedMax, written, cursor, nil
}

func syncIssues(
	ctx context.Context,
	deps source.Deps,
	cli *Client,
	slug, owner, name string,
	isPrivate bool,
	since time.Time,
	startCursor string,
	filter filterOptions,
) (maxUpdated time.Time, written int64, resumeCursor string, err error) {
	cursor := startCursor
	lastGoodCursor := startCursor
	var completedMax time.Time
	for page := 0; page < maxPagesPerStream; page++ {
		issues, nextCursor, hasNext, fetchErr := cli.FetchIssues(ctx, owner, name, cursor)
		if fetchErr != nil {
			return completedMax, written, lastGoodCursor, fetchErr
		}
		pageMax := completedMax
		stop := false
		for _, iss := range issues {
			if iss.UpdatedAt.Before(since) {
				stop = true
				break
			}
			if iss.UpdatedAt.After(pageMax) {
				pageMax = iss.UpdatedAt
			}
			ev, ok := RenderIssue(slug, isPrivate, iss, filter)
			if !ok {
				continue
			}
			res, upErr := deps.Sink.Upsert(ctx, ev)
			if upErr != nil {
				return completedMax, written, lastGoodCursor, upErr
			}
			if !res.NoChange {
				written++
			}
		}
		completedMax = pageMax
		if stop || !hasNext || nextCursor == "" {
			return completedMax, written, "", nil
		}
		cursor = nextCursor
		lastGoodCursor = nextCursor
	}
	return completedMax, written, cursor, nil
}

func syncDiscussions(
	ctx context.Context,
	deps source.Deps,
	cli *Client,
	slug, owner, name string,
	isPrivate bool,
	since time.Time,
	startCursor string,
	filter filterOptions,
) (maxUpdated time.Time, written int64, resumeCursor string, err error) {
	cursor := startCursor
	lastGoodCursor := startCursor
	var completedMax time.Time
	for page := 0; page < maxPagesPerStream; page++ {
		discs, nextCursor, hasNext, fetchErr := cli.FetchDiscussions(ctx, owner, name, cursor)
		if fetchErr != nil {
			return completedMax, written, lastGoodCursor, fetchErr
		}
		pageMax := completedMax
		stop := false
		for _, d := range discs {
			if d.UpdatedAt.Before(since) {
				stop = true
				break
			}
			if d.UpdatedAt.After(pageMax) {
				pageMax = d.UpdatedAt
			}
			ev, ok := RenderDiscussion(slug, isPrivate, d, filter)
			if !ok {
				continue
			}
			res, upErr := deps.Sink.Upsert(ctx, ev)
			if upErr != nil {
				return completedMax, written, lastGoodCursor, upErr
			}
			if !res.NoChange {
				written++
			}
		}
		completedMax = pageMax
		if stop || !hasNext || nextCursor == "" {
			return completedMax, written, "", nil
		}
		cursor = nextCursor
		lastGoodCursor = nextCursor
	}
	return completedMax, written, cursor, nil
}
