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
	maxPagesPerStream  = 200
)

type syncState struct {
	LastSyncAt time.Time            `json:"last_sync_at"`
	LastError  string               `json:"last_error,omitempty"`
	Repos      map[string]repoState `json:"repos,omitempty"`
}

type repoState struct {
	IsPrivate           bool      `json:"is_private"`
	VisibilityRecorded  bool      `json:"visibility_recorded,omitempty"`
	PRWatermark         time.Time `json:"pr_watermark,omitempty"`
	IssueWatermark      time.Time `json:"issue_watermark,omitempty"`
	DiscussionWatermark time.Time `json:"discussion_watermark,omitempty"`
	PRsIndexed          int64     `json:"prs_indexed"`
	IssuesIndexed       int64     `json:"issues_indexed"`
	DiscussionsIndexed  int64     `json:"discussions_indexed"`
	LastSyncedAt        time.Time `json:"last_synced_at,omitempty"`
	LastError           string    `json:"last_error,omitempty"`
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

	// Apply any pending backfill request by clearing the target watermark(s)
	// in memory; clear the durable backfill_request only after the pass saves
	// state cleanly so a mid-pass restart never loses the request.
	var bf backfillRequest
	hasBF, err := deps.State.Get(ctx, backfillRequestKey, &bf)
	if err != nil {
		return fmt.Errorf("github: load backfill request: %w", err)
	}
	pendingBackfill := hasBF && !bf.RequestedAt.IsZero()
	effectiveLookback := cfg.LookbackDays
	if pendingBackfill {
		if bf.LookbackDays > 0 {
			effectiveLookback = bf.LookbackDays
		}
		for slug, rs := range state.Repos {
			if bf.Repo == "" || strings.EqualFold(bf.Repo, slug) {
				rs.PRWatermark = time.Time{}
				rs.IssueWatermark = time.Time{}
				rs.DiscussionWatermark = time.Time{}
				state.Repos[slug] = rs
			}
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

	defaultCutoff := time.Now().UTC().Add(-time.Duration(effectiveLookback) * 24 * time.Hour)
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
		prSince := streamCutoff(rs.PRWatermark, defaultCutoff)
		prMax, prWritten, prTruncated, prErr := syncPRs(ctx, deps, cli, slug, owner, name, info.IsPrivate, prSince, cfg.Filter)
		if prErr != nil {
			repoErrs = append(repoErrs, fmt.Errorf("prs: %w", prErr))
		} else {
			if !prTruncated && prMax.After(rs.PRWatermark) {
				rs.PRWatermark = prMax
			}
			rs.PRsIndexed += prWritten
		}

		// 2. Issues
		issSince := streamCutoff(rs.IssueWatermark, defaultCutoff)
		issMax, issWritten, issTruncated, issErr := syncIssues(ctx, deps, cli, slug, owner, name, info.IsPrivate, issSince, cfg.Filter)
		if issErr != nil {
			repoErrs = append(repoErrs, fmt.Errorf("issues: %w", issErr))
		} else {
			if !issTruncated && issMax.After(rs.IssueWatermark) {
				rs.IssueWatermark = issMax
			}
			rs.IssuesIndexed += issWritten
		}

		// 3. Discussions (only when enabled in settings AND enabled on the repo)
		if cfg.IncludeDiscussions && info.HasDiscussionsEnabled {
			discSince := streamCutoff(rs.DiscussionWatermark, defaultCutoff)
			discMax, discWritten, discTruncated, discErr := syncDiscussions(ctx, deps, cli, slug, owner, name, info.IsPrivate, discSince, cfg.Filter)
			if discErr != nil {
				repoErrs = append(repoErrs, fmt.Errorf("discussions: %w", discErr))
			} else {
				if !discTruncated && discMax.After(rs.DiscussionWatermark) {
					rs.DiscussionWatermark = discMax
				}
				rs.DiscussionsIndexed += discWritten
			}
		}

		if len(repoErrs) > 0 {
			joined := errors.Join(repoErrs...)
			rs.LastError = joined.Error()
			if firstErr == nil {
				firstErr = fmt.Errorf("github: repo %s: %w", slug, joined)
			}
		} else {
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
	if pendingBackfill && firstErr == nil {
		if clrErr := deps.State.Set(ctx, backfillRequestKey, backfillRequest{}); clrErr != nil {
			return fmt.Errorf("github: clear backfill request: %w", clrErr)
		}
	}
	return firstErr
}

func streamCutoff(watermark, defaultCutoff time.Time) time.Time {
	if watermark.IsZero() {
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
	filter filterOptions,
) (maxUpdated time.Time, written int64, truncated bool, err error) {
	cursor := ""
	for page := 0; page < maxPagesPerStream; page++ {
		prs, nextCursor, hasNext, fetchErr := cli.FetchPullRequests(ctx, owner, name, cursor)
		if fetchErr != nil {
			return time.Time{}, written, false, fetchErr
		}
		stop := false
		for _, pr := range prs {
			if pr.UpdatedAt.Before(since) {
				stop = true
				break
			}
			if pr.UpdatedAt.After(maxUpdated) {
				maxUpdated = pr.UpdatedAt
			}
			ev, ok := RenderPullRequest(slug, isPrivate, pr, filter)
			if !ok {
				continue
			}
			res, upErr := deps.Sink.Upsert(ctx, ev)
			if upErr != nil {
				return time.Time{}, written, false, upErr
			}
			if !res.NoChange {
				written++
			}
		}
		if stop || !hasNext || nextCursor == "" {
			return maxUpdated, written, false, nil
		}
		cursor = nextCursor
	}
	return maxUpdated, written, true, nil
}

func syncIssues(
	ctx context.Context,
	deps source.Deps,
	cli *Client,
	slug, owner, name string,
	isPrivate bool,
	since time.Time,
	filter filterOptions,
) (maxUpdated time.Time, written int64, truncated bool, err error) {
	cursor := ""
	for page := 0; page < maxPagesPerStream; page++ {
		issues, nextCursor, hasNext, fetchErr := cli.FetchIssues(ctx, owner, name, cursor)
		if fetchErr != nil {
			return time.Time{}, written, false, fetchErr
		}
		stop := false
		for _, iss := range issues {
			if iss.UpdatedAt.Before(since) {
				stop = true
				break
			}
			if iss.UpdatedAt.After(maxUpdated) {
				maxUpdated = iss.UpdatedAt
			}
			ev, ok := RenderIssue(slug, isPrivate, iss, filter)
			if !ok {
				continue
			}
			res, upErr := deps.Sink.Upsert(ctx, ev)
			if upErr != nil {
				return time.Time{}, written, false, upErr
			}
			if !res.NoChange {
				written++
			}
		}
		if stop || !hasNext || nextCursor == "" {
			return maxUpdated, written, false, nil
		}
		cursor = nextCursor
	}
	return maxUpdated, written, true, nil
}

func syncDiscussions(
	ctx context.Context,
	deps source.Deps,
	cli *Client,
	slug, owner, name string,
	isPrivate bool,
	since time.Time,
	filter filterOptions,
) (maxUpdated time.Time, written int64, truncated bool, err error) {
	cursor := ""
	for page := 0; page < maxPagesPerStream; page++ {
		discs, nextCursor, hasNext, fetchErr := cli.FetchDiscussions(ctx, owner, name, cursor)
		if fetchErr != nil {
			return time.Time{}, written, false, fetchErr
		}
		stop := false
		for _, d := range discs {
			if d.UpdatedAt.Before(since) {
				stop = true
				break
			}
			if d.UpdatedAt.After(maxUpdated) {
				maxUpdated = d.UpdatedAt
			}
			ev, ok := RenderDiscussion(slug, isPrivate, d, filter)
			if !ok {
				continue
			}
			res, upErr := deps.Sink.Upsert(ctx, ev)
			if upErr != nil {
				return time.Time{}, written, false, upErr
			}
			if !res.NoChange {
				written++
			}
		}
		if stop || !hasNext || nextCursor == "" {
			return maxUpdated, written, false, nil
		}
		cursor = nextCursor
	}
	return maxUpdated, written, true, nil
}
