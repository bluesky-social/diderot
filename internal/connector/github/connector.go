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

// GitHub connector fields. The secret variables are DIDEROT_GITHUB_TOKEN (PAT)
// and DIDEROT_GITHUB_PRIVATE_KEY (GitHub App RSA private key PEM).
const (
	FieldToken              = "token"
	FieldAppID              = "app_id"
	FieldInstallationID     = "installation_id"
	FieldPrivateKey         = "private_key"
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

var (
	repoNameRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	numericIDRE = regexp.MustCompile(`^[1-9][0-9]*$`)
)

var errNoToken = errors.New("github: no personal access token or GitHub App credentials configured")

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
			Help:  "A fine-grained GitHub personal access token with read access to Pull requests, Issues, and (optionally) Discussions. Leave blank when authenticating with a GitHub App below.",
		},
		{
			Key:   FieldAppID,
			Label: "GitHub App ID",
			Kind:  settings.KindText,
			Help:  "Numeric App ID of a GitHub App installed on the organization. Recommended over a personal access token: not tied to an individual account and gets higher rate limits.",
		},
		{
			Key:   FieldInstallationID,
			Label: "GitHub App Installation ID",
			Kind:  settings.KindText,
			Help:  "Numeric Installation ID from the organization's Installed GitHub Apps page (required with GitHub App ID and Private key).",
		},
		{
			Key:   FieldPrivateKey,
			Label: "GitHub App private key",
			Kind:  settings.KindSecret,
			Help:  "PEM-encoded RSA private key for the GitHub App (PKCS#1 or PKCS#8), or set DIDEROT_GITHUB_PRIVATE_KEY.",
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

	appID := strings.TrimSpace(stringValue(values[FieldAppID]))
	instID := strings.TrimSpace(stringValue(values[FieldInstallationID]))
	if appID != "" || instID != "" {
		if appID == "" {
			errs[FieldAppID] = "required when GitHub App Installation ID is set"
		} else if !numericIDRE.MatchString(appID) {
			errs[FieldAppID] = "must be a positive numeric GitHub App ID"
		}
		if instID == "" {
			errs[FieldInstallationID] = "required when GitHub App ID is set"
		} else if !numericIDRE.MatchString(instID) {
			errs[FieldInstallationID] = "must be a positive numeric Installation ID"
		}
	}
	values[FieldAppID] = appID
	values[FieldInstallationID] = instID

	if len(errs) > 0 {
		return errs
	}
	return nil
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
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
// When GitHub App settings (app_id, installation_id, private_key) are present,
// it authenticates by minting and caching 1-hour installation access tokens;
// otherwise it uses the static personal access token.
func (c Connector) NewClient(r settings.Resolved) (*Client, error) {
	baseURL := strings.TrimSpace(c.BaseURL)
	if baseURL == "" {
		baseURL = defaultAPIBaseURL
	}

	appID := strings.TrimSpace(r.String(FieldAppID))
	instID := strings.TrimSpace(r.String(FieldInstallationID))
	privateKey := strings.TrimSpace(r.Secret(FieldPrivateKey))
	token := strings.TrimSpace(r.Secret(FieldToken))

	if appID != "" && instID != "" && privateKey != "" {
		if !numericIDRE.MatchString(appID) || !numericIDRE.MatchString(instID) {
			return nil, errors.New("github: app_id and installation_id must be positive integers")
		}
		return NewClientWithApp(ClientConfig{
			BaseURL: baseURL,
			HTTP:    c.HTTP,
		}, appID, instID, privateKey)
	}
	if token != "" {
		return NewClient(ClientConfig{
			BaseURL: baseURL,
			Token:   token,
			HTTP:    c.HTTP,
		}), nil
	}
	if appID != "" || instID != "" || privateKey != "" {
		return nil, errors.New("github: GitHub App authentication requires app_id, installation_id, and private_key (DIDEROT_GITHUB_PRIVATE_KEY)")
	}
	return nil, errNoToken
}

// Test verifies authentication (PAT or GitHub App installation token minting)
// and confirms every configured repository is reachable and readable without
// writing any state.
func (c Connector) Test(ctx context.Context, r settings.Resolved) settings.TestReport {
	var report settings.TestReport
	add := func(check settings.Check) { report.Checks = append(report.Checks, check) }

	cli, err := c.NewClient(r)
	if err != nil {
		add(settings.Check{
			Name:   "Authentication",
			Detail: err.Error(),
			Remedy: "Set DIDEROT_GITHUB_TOKEN (access token) or configure GitHub App ID, Installation ID, and DIDEROT_GITHUB_PRIVATE_KEY.",
		})
		return report
	}

	remaining, limit, err := cli.CheckRateLimit(ctx)
	if err != nil {
		add(settings.Check{
			Name:   "Authentication",
			Detail: describeAPIError(err),
			Remedy: "Check that the token or GitHub App credentials (App ID, Installation ID, private key) are valid.",
		})
		return report
	}
	add(settings.Check{
		Name:   "Authentication",
		Passed: true,
		Detail: fmt.Sprintf("Authenticated via %s (GraphQL/REST rate limit %d/%d remaining).", cli.AuthMode(), remaining, limit),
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
