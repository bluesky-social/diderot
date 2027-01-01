// Package github is the GitHub source: it indexes pull requests (with
// descriptions, reviews, review comments, and changed file paths), issues
// (with comments), and discussions (with answers and replies) for explicitly
// configured repositories. Releases are intentionally omitted.
package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bluesky-social/diderot/internal/settings"
)

// ConnectorName is the GitHub connector's connector_settings row and its
// events.source value.
const ConnectorName = "github"

// GitHub connector fields. The token secret variable is DIDEROT_GITHUB_TOKEN.
const (
	FieldToken              = "token"
	FieldRepos              = "repos"
	FieldIncludeDiscussions = "include_discussions"
	FieldExcludeBots        = "exclude_bots"
	FieldExcludeAuthors     = "exclude_authors"
	FieldSyncInterval       = "sync_interval"
	FieldLookbackDays       = "lookback_days"
)

const (
	defaultAPIBaseURL  = "https://api.github.com"
	defaultSyncEvery   = "5m"
	minSyncInterval    = time.Minute
	defaultLookbackDay = 90
	minLookbackDays    = 1
	maxLookbackDays    = 3650
)

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

var errNoToken = errors.New("github: no personal access token or installation token configured")

// Connector is the GitHub source: its admin page fields, validation, and
// pre-flight Test; in source.go, its source Info, leader sync loop, Backfiller,
// and Expand; in status.go, its StatusReporter.
type Connector struct {
	// HTTP overrides the HTTP client used for GitHub API calls (for tests).
	// When nil, NewClient builds a safehttp client that refuses redirects.
	HTTP *http.Client
	// BaseURL overrides the GitHub API base URL in tests. Production always
	// pins requests to https://api.github.com so an admin form edit can never
	// redirect a deployment token to an arbitrary host.
	BaseURL string
}

func (Connector) Name() string { return ConnectorName }

func (Connector) Fields() []settings.Field {
	return []settings.Field{
		{
			Key:   FieldToken,
			Label: "Access token",
			Kind:  settings.KindSecret,
			Help:  "A fine-grained GitHub personal access token or GitHub App installation token with read access to Pull requests, Issues, and (optionally) Discussions for the repositories below.",
		},
		{
			Key:      FieldRepos,
			Label:    "Repositories",
			Kind:     settings.KindList,
			Required: true,
			Help:     "Repositories to index, one per line as owner/repo (for example bluesky-social/diderot). Only listed repositories are synced.",
		},
		{
			Key:     FieldIncludeDiscussions,
			Label:   "Index Discussions",
			Kind:    settings.KindBool,
			Default: true,
			Help:    "Index GitHub Discussions and their answers/replies in repositories that have Discussions enabled.",
		},
		{
			Key:     FieldExcludeBots,
			Label:   "Skip bot noise",
			Kind:    settings.KindBool,
			Default: true,
			Help:    "Skip pull requests, issues, discussions, and comments authored by automated bots (such as dependabot[bot], renovate[bot], and github-actions[bot]).",
		},
		{
			Key:   FieldExcludeAuthors,
			Label: "Additional authors to skip",
			Kind:  settings.KindList,
			Help:  "Extra GitHub logins (without '@') whose items and comments should be left out.",
		},
		{
			Key:      FieldSyncInterval,
			Label:    "Sync every",
			Kind:     settings.KindDuration,
			Required: true,
			Default:  defaultSyncEvery,
			Help:     "How often to poll GitHub for updated pull requests, issues, and discussions. At least 1 minute.",
		},
		{
			Key:      FieldLookbackDays,
			Label:    "Initial lookback (days)",
			Kind:     settings.KindInt,
			Required: true,
			Default:  defaultLookbackDay,
			Help:     "How many days of updated history to read on the first sync of a repository (1 to 3650).",
		},
	}
}

// Validate normalizes repository slugs and author logins and verifies bounds.
// Secrets are not visible here; authentication is checked in Test.
func (Connector) Validate(values settings.Values) error {
	errs := settings.FieldErrors{}

	repos, _ := values[FieldRepos].([]string)
	normalizedRepos := make([]string, 0, len(repos))
	for _, raw := range repos {
		r := strings.ToLower(strings.Trim(strings.TrimSpace(raw), "/"))
		if r == "" {
			continue
		}
		if !repoNameRE.MatchString(r) {
			errs[FieldRepos] = fmt.Sprintf("%q must be owner/repo", strings.TrimSpace(raw))
			break
		}
		if !slices.Contains(normalizedRepos, r) {
			normalizedRepos = append(normalizedRepos, r)
		}
	}
	if len(normalizedRepos) == 0 && errs[FieldRepos] == "" {
		errs[FieldRepos] = "add at least one owner/repo"
	}
	values[FieldRepos] = normalizedRepos

	if authors, _ := values[FieldExcludeAuthors].([]string); authors != nil {
		normAuthors := make([]string, 0, len(authors))
		for _, a := range authors {
			login := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(a), "@"))
			if login == "" {
				continue
			}
			if strings.ContainsAny(login, " \t/") {
				errs[FieldExcludeAuthors] = fmt.Sprintf("%q is not a valid GitHub login", strings.TrimSpace(a))
				break
			}
			if !slices.Contains(normAuthors, login) {
				normAuthors = append(normAuthors, login)
			}
		}
		values[FieldExcludeAuthors] = normAuthors
	}

	if interval, _ := values[FieldSyncInterval].(string); interval != "" {
		if d, err := time.ParseDuration(interval); err == nil && d < minSyncInterval {
			errs[FieldSyncInterval] = "must be at least 1 minute"
		}
	}

	if days, ok := intValue(values[FieldLookbackDays]); ok {
		if days < minLookbackDays || days > maxLookbackDays {
			errs[FieldLookbackDays] = fmt.Sprintf("must be between %d and %d", minLookbackDays, maxLookbackDays)
		}
	}

	if len(errs) > 0 {
		return errs
	}
	return nil
}

func intValue(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

// NewClient constructs a GitHub GraphQL/REST client from resolved settings.
func (c Connector) NewClient(r settings.Resolved) (*Client, error) {
	token := strings.TrimSpace(r.Secret(FieldToken))
	if token == "" {
		return nil, errNoToken
	}
	baseURL := strings.TrimSpace(c.BaseURL)
	if baseURL == "" {
		baseURL = defaultAPIBaseURL
	}
	return NewClient(ClientConfig{
		BaseURL: baseURL,
		Token:   token,
		HTTP:    c.HTTP,
	}), nil
}

// Test verifies the access token and confirms every configured repository is
// reachable and readable without writing any state.
func (c Connector) Test(ctx context.Context, r settings.Resolved) settings.TestReport {
	var report settings.TestReport
	add := func(check settings.Check) { report.Checks = append(report.Checks, check) }

	cli, err := c.NewClient(r)
	if err != nil {
		add(settings.Check{
			Name:   "Authentication",
			Detail: "No GitHub access token is set.",
			Remedy: "Paste a GitHub access token or set DIDEROT_GITHUB_TOKEN.",
		})
		return report
	}

	remaining, limit, err := cli.CheckRateLimit(ctx)
	if err != nil {
		add(settings.Check{
			Name:   "Authentication",
			Detail: describeAPIError(err),
			Remedy: "Check that the token is valid and has not expired.",
		})
		return report
	}
	add(settings.Check{
		Name:   "Authentication",
		Passed: true,
		Detail: fmt.Sprintf("Authenticated (GraphQL/REST rate limit %d/%d remaining).", remaining, limit),
	})

	repos := r.List(FieldRepos)
	if len(repos) == 0 {
		add(settings.Check{
			Name:   "Repositories",
			Detail: "No repositories configured.",
			Remedy: "Add at least one owner/repo.",
		})
		return report
	}

	var readable, failed []string
	includeDiscussions := r.Bool(FieldIncludeDiscussions)
	for _, slug := range repos {
		owner, name, ok := splitRepo(slug)
		if !ok {
			failed = append(failed, slug+" (invalid format)")
			continue
		}
		info, repoErr := cli.GetRepo(ctx, owner, name)
		if repoErr == nil {
			repoErr = cli.VerifyRepoAccess(ctx, owner, name, includeDiscussions && info.HasDiscussionsEnabled)
		}
		if repoErr != nil {
			failed = append(failed, slug+" ("+describeAPIError(repoErr)+")")
			continue
		}
		vis := "public"
		if info.IsPrivate {
			vis = "private"
		}
		readable = append(readable, fmt.Sprintf("%s (%s)", info.NameWithOwner, vis))
	}
	if len(failed) > 0 {
		add(settings.Check{
			Name:   "Repositories",
			Detail: "Could not read: " + strings.Join(failed, "; ") + ".",
			Remedy: "Confirm each repository exists and the token has read permission for Pull requests and Issues.",
		})
		return report
	}
	add(settings.Check{
		Name:   "Repositories",
		Passed: true,
		Detail: fmt.Sprintf("Verified %d repository(s): %s.", len(readable), strings.Join(readable, ", ")),
	})
	return report
}

func splitRepo(slug string) (owner, name string, ok bool) {
	owner, name, ok = strings.Cut(strings.ToLower(strings.TrimSpace(slug)), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", false
	}
	return owner, name, true
}
