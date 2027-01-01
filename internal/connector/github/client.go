package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bluesky-social/diderot/internal/ratelimit"
	"github.com/bluesky-social/diderot/internal/safehttp"
)

const (
	// maxResponseBytes caps GitHub API response bodies so a malformed or
	// hostile upstream cannot exhaust memory.
	maxResponseBytes = 16 << 20
	maxRetries       = 3
	pageSize         = 25
)

// ClientConfig configures a GitHub GraphQL/REST API client.
type ClientConfig struct {
	BaseURL       string
	Token         string
	TokenProvider tokenProvider
	HTTP          *http.Client
	Limiter       *ratelimit.Bucket
}

// Client talks to GitHub's GraphQL v4 and REST v3 APIs with rate limiting,
// bounded reads, and redirect refusal.
type Client struct {
	restBaseURL string
	graphqlURL  string
	tokens      tokenProvider
	http        *http.Client
	limiter     *ratelimit.Bucket
}

// NewClient builds a GitHub Client using a static token or custom TokenProvider.
func NewClient(cfg ClientConfig) *Client {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultAPIBaseURL
	}
	graphqlURL := deriveGraphQLURL(base)
	hc := cfg.HTTP
	if hc == nil {
		hc = safehttp.NewClient(safehttp.Options{
			Timeout:        30 * time.Second,
			FailOnRedirect: true,
		})
	}
	lim := cfg.Limiter
	if lim == nil {
		// Conservative steady-state pacing (~2 req/s, burst 5) keeps well
		// clear of GitHub's secondary rate limits while syncing rapidly.
		lim = ratelimit.New(2, 5)
	}
	tp := cfg.TokenProvider
	if tp == nil {
		tp = staticTokenSource{token: cfg.Token}
	}
	return &Client{
		restBaseURL: base,
		graphqlURL:  graphqlURL,
		tokens:      tp,
		http:        hc,
		limiter:     lim,
	}
}

// NewClientWithApp builds a GitHub Client that authenticates as a GitHub App
// installation by signing short-lived RS256 JWTs and caching 1-hour
// installation access tokens.
func NewClientWithApp(cfg ClientConfig, appID, installationID, privateKeyPEM string) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultAPIBaseURL
	}
	hc := cfg.HTTP
	if hc == nil {
		hc = safehttp.NewClient(safehttp.Options{
			Timeout:        30 * time.Second,
			FailOnRedirect: true,
		})
	}
	appTokens, err := newAppTokenSource(base, appID, installationID, privateKeyPEM, hc)
	if err != nil {
		return nil, err
	}
	cfg.BaseURL = base
	cfg.HTTP = hc
	cfg.TokenProvider = appTokens
	return NewClient(cfg), nil
}

// AuthMode describes the client's authentication method for pre-flight status.
func (c *Client) AuthMode() string {
	if c.tokens == nil {
		return "unknown"
	}
	return c.tokens.AuthMode()
}

func deriveGraphQLURL(restBase string) string {
	if strings.HasSuffix(restBase, "/graphql") {
		return restBase
	}
	if strings.HasSuffix(restBase, "/api/v3") {
		return strings.TrimSuffix(restBase, "/v3") + "/graphql"
	}
	return restBase + "/graphql"
}

// APIError is a non-2xx HTTP status or GraphQL error returned by GitHub.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("github api: status %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("github graphql: %s", e.Message)
}

func describeAPIError(err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusUnauthorized:
			return "HTTP 401 Unauthorized"
		case http.StatusForbidden:
			return "HTTP 403 Forbidden"
		case http.StatusNotFound:
			return "HTTP 404 Not Found"
		case http.StatusTooManyRequests:
			return "HTTP 429 Too Many Requests"
		default:
			if apiErr.Status > 0 {
				return fmt.Sprintf("HTTP %d", apiErr.Status)
			}
			return "GraphQL error: " + apiErr.Message
		}
	}
	return "request failed"
}

// CheckRateLimit verifies token authentication against GET /rate_limit (which
// works for classic PATs, fine-grained PATs, and GitHub App installation tokens).
func (c *Client) CheckRateLimit(ctx context.Context) (remaining, limit int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.restBaseURL+"/rate_limit", nil)
	if err != nil {
		return 0, 0, err
	}
	body, err := c.do(ctx, req)
	if err != nil {
		return 0, 0, err
	}
	var decoded struct {
		Resources struct {
			GraphQL struct {
				Remaining int `json:"remaining"`
				Limit     int `json:"limit"`
			} `json:"graphql"`
			Core struct {
				Remaining int `json:"remaining"`
				Limit     int `json:"limit"`
			} `json:"core"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return 0, 0, fmt.Errorf("github: decode rate_limit: %w", err)
	}
	if decoded.Resources.GraphQL.Limit > 0 {
		return decoded.Resources.GraphQL.Remaining, decoded.Resources.GraphQL.Limit, nil
	}
	return decoded.Resources.Core.Remaining, decoded.Resources.Core.Limit, nil
}

// RepoInfo holds metadata for one GitHub repository.
type RepoInfo struct {
	NameWithOwner         string `json:"nameWithOwner"`
	IsPrivate             bool   `json:"isPrivate"`
	HasDiscussionsEnabled bool   `json:"hasDiscussionsEnabled"`
	URL                   string `json:"url"`
}

// Actor represents a GitHub user or bot author returned by GraphQL.
type Actor struct {
	TypeName string `json:"__typename"`
	Login    string `json:"login"`
	Name     string `json:"name"`
	Email    string `json:"email"`
}

// Comment represents a PR, Issue, or Discussion comment.
type Comment struct {
	Author    *Actor    `json:"author"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
	Path      string    `json:"path,omitempty"`
}

// Review represents a pull request review with its inline review comments.
type Review struct {
	Author      *Actor    `json:"author"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	SubmittedAt time.Time `json:"submittedAt"`
	Comments    []Comment `json:"comments"`
}

// FileChange is one changed file path summary on a pull request.
type FileChange struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// PullRequest is one GitHub pull request with its reviews and discussion.
type PullRequest struct {
	Number         int
	Title          string
	Body           string
	URL            string
	State          string
	IsDraft        bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
	MergedAt       *time.Time
	Author         *Actor
	MergedBy       *Actor
	Labels         []string
	Files          []FileChange
	TotalFileCount int
	Comments       []Comment
	Reviews        []Review
}

// Issue is one GitHub issue with its comments.
type Issue struct {
	Number      int
	Title       string
	Body        string
	URL         string
	State       string
	StateReason string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	ClosedAt    *time.Time
	Author      *Actor
	Assignees   []string
	Labels      []string
	Comments    []Comment
}

// DiscussionComment is one top-level Discussion comment plus its replies.
type DiscussionComment struct {
	Comment
	Replies []Comment
}

// Discussion is one GitHub Discussion with its accepted answer and comments.
type Discussion struct {
	Number    int
	Title     string
	Body      string
	URL       string
	Category  string
	Closed    bool
	CreatedAt time.Time
	UpdatedAt time.Time
	Author    *Actor
	Answer    *Comment
	Comments  []DiscussionComment
}

type pageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

const repoInfoQuery = `
query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    nameWithOwner
    isPrivate
    hasDiscussionsEnabled
    url
  }
}`

// GetRepo checks repository existence, visibility, and Discussions support.
func (c *Client) GetRepo(ctx context.Context, owner, name string) (RepoInfo, error) {
	var data struct {
		Repository *RepoInfo `json:"repository"`
	}
	if err := c.graphql(ctx, repoInfoQuery, map[string]any{"owner": owner, "name": name}, &data); err != nil {
		return RepoInfo{}, err
	}
	if data.Repository == nil {
		return RepoInfo{}, &APIError{Status: http.StatusNotFound, Message: "repository not found"}
	}
	return *data.Repository, nil
}

// VerifyRepoAccess probes pullRequests, issues, and (when checkDiscussions is
// true) discussions connections so preflight Test catches metadata-only tokens
// that lack read permissions on the content sync actually indexes.
func (c *Client) VerifyRepoAccess(ctx context.Context, owner, name string, checkDiscussions bool) error {
	fields := `pullRequests(first: 1) { nodes { number } } issues(first: 1) { nodes { number } }`
	if checkDiscussions {
		fields += ` discussions(first: 1) { nodes { number } }`
	}
	query := `query($owner: String!, $name: String!) { repository(owner: $owner, name: $name) { ` + fields + ` } }`
	var data struct {
		Repository map[string]any `json:"repository"`
	}
	if err := c.graphql(ctx, query, map[string]any{"owner": owner, "name": name}, &data); err != nil {
		return err
	}
	if data.Repository == nil || data.Repository["pullRequests"] == nil || data.Repository["issues"] == nil ||
		(checkDiscussions && data.Repository["discussions"] == nil) {
		return &APIError{Status: http.StatusForbidden, Message: "required repository content permissions missing"}
	}
	return nil
}

const pullRequestsQuery = `
query($owner: String!, $name: String!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(first: $first, after: $after, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number
        title
        body
        url
        state
        isDraft
        createdAt
        updatedAt
        mergedAt
        author { __typename login ... on User { name email } }
        mergedBy { __typename login ... on User { name email } }
        labels(first: 20) { nodes { name } }
        files(first: 40) { totalCount nodes { path additions deletions } }
        comments(first: 50) {
          pageInfo { hasNextPage endCursor }
          nodes {
            body
            createdAt
            author { __typename login ... on User { name email } }
          }
        }
        reviews(first: 30, states: [APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED]) {
          pageInfo { hasNextPage endCursor }
          nodes {
            id
            state
            body
            submittedAt
            author { __typename login ... on User { name email } }
            comments(first: 30) {
              pageInfo { hasNextPage endCursor }
              nodes {
                body
                path
                createdAt
                author { __typename login ... on User { name email } }
              }
            }
          }
        }
      }
    }
  }
}`

type graphqlReviewNode struct {
	ID          string    `json:"id"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	SubmittedAt time.Time `json:"submittedAt"`
	Author      *Actor    `json:"author"`
	Comments    struct {
		PageInfo pageInfo  `json:"pageInfo"`
		Nodes    []Comment `json:"nodes"`
	} `json:"comments"`
}

// FetchPullRequests fetches one page of pull requests ordered by updatedAt DESC.
func (c *Client) FetchPullRequests(ctx context.Context, owner, name, after string) ([]PullRequest, string, bool, error) {
	vars := map[string]any{"owner": owner, "name": name, "first": pageSize}
	if after != "" {
		vars["after"] = after
	}
	var data struct {
		Repository *struct {
			PullRequests struct {
				PageInfo pageInfo `json:"pageInfo"`
				Nodes    []struct {
					Number    int        `json:"number"`
					Title     string     `json:"title"`
					Body      string     `json:"body"`
					URL       string     `json:"url"`
					State     string     `json:"state"`
					IsDraft   bool       `json:"isDraft"`
					CreatedAt time.Time  `json:"createdAt"`
					UpdatedAt time.Time  `json:"updatedAt"`
					MergedAt  *time.Time `json:"mergedAt"`
					Author    *Actor     `json:"author"`
					MergedBy  *Actor     `json:"mergedBy"`
					Labels    struct {
						Nodes []struct {
							Name string `json:"name"`
						} `json:"nodes"`
					} `json:"labels"`
					Files struct {
						TotalCount int          `json:"totalCount"`
						Nodes      []FileChange `json:"nodes"`
					} `json:"files"`
					Comments struct {
						PageInfo pageInfo  `json:"pageInfo"`
						Nodes    []Comment `json:"nodes"`
					} `json:"comments"`
					Reviews struct {
						PageInfo pageInfo            `json:"pageInfo"`
						Nodes    []graphqlReviewNode `json:"nodes"`
					} `json:"reviews"`
				} `json:"nodes"`
			} `json:"pullRequests"`
		} `json:"repository"`
	}
	if err := c.graphql(ctx, pullRequestsQuery, vars, &data); err != nil {
		return nil, "", false, err
	}
	if data.Repository == nil {
		return nil, "", false, &APIError{Status: http.StatusNotFound, Message: "repository not found"}
	}
	nodes := data.Repository.PullRequests.Nodes
	out := make([]PullRequest, 0, len(nodes))
	for _, n := range nodes {
		pr := PullRequest{
			Number:         n.Number,
			Title:          n.Title,
			Body:           n.Body,
			URL:            n.URL,
			State:          n.State,
			IsDraft:        n.IsDraft,
			CreatedAt:      n.CreatedAt,
			UpdatedAt:      n.UpdatedAt,
			MergedAt:       n.MergedAt,
			Author:         n.Author,
			MergedBy:       n.MergedBy,
			Files:          n.Files.Nodes,
			TotalFileCount: n.Files.TotalCount,
			Comments:       n.Comments.Nodes,
		}
		for _, l := range n.Labels.Nodes {
			if l.Name != "" {
				pr.Labels = append(pr.Labels, l.Name)
			}
		}
		for _, rv := range n.Reviews.Nodes {
			review, err := c.materializeReview(ctx, rv)
			if err != nil {
				return nil, "", false, err
			}
			pr.Reviews = append(pr.Reviews, review)
		}
		if n.Reviews.PageInfo.HasNextPage && n.Reviews.PageInfo.EndCursor != "" {
			more, err := c.fetchMorePRReviews(ctx, owner, name, n.Number, n.Reviews.PageInfo.EndCursor)
			if err != nil {
				return nil, "", false, err
			}
			pr.Reviews = append(pr.Reviews, more...)
		}
		if n.Comments.PageInfo.HasNextPage && n.Comments.PageInfo.EndCursor != "" {
			more, err := c.fetchMorePRComments(ctx, owner, name, n.Number, n.Comments.PageInfo.EndCursor)
			if err != nil {
				return nil, "", false, err
			}
			pr.Comments = append(pr.Comments, more...)
		}
		out = append(out, pr)
	}
	pi := data.Repository.PullRequests.PageInfo
	return out, pi.EndCursor, pi.HasNextPage, nil
}

const issuesQuery = `
query($owner: String!, $name: String!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    issues(first: $first, after: $after, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number
        title
        body
        url
        state
        stateReason
        createdAt
        updatedAt
        closedAt
        author { __typename login ... on User { name email } }
        assignees(first: 10) { nodes { login } }
        labels(first: 20) { nodes { name } }
        comments(first: 50) {
          pageInfo { hasNextPage endCursor }
          nodes {
            body
            createdAt
            author { __typename login ... on User { name email } }
          }
        }
      }
    }
  }
}`

// FetchIssues fetches one page of issues ordered by updatedAt DESC.
func (c *Client) FetchIssues(ctx context.Context, owner, name, after string) ([]Issue, string, bool, error) {
	vars := map[string]any{"owner": owner, "name": name, "first": pageSize}
	if after != "" {
		vars["after"] = after
	}
	var data struct {
		Repository *struct {
			Issues struct {
				PageInfo pageInfo `json:"pageInfo"`
				Nodes    []struct {
					Number      int        `json:"number"`
					Title       string     `json:"title"`
					Body        string     `json:"body"`
					URL         string     `json:"url"`
					State       string     `json:"state"`
					StateReason string     `json:"stateReason"`
					CreatedAt   time.Time  `json:"createdAt"`
					UpdatedAt   time.Time  `json:"updatedAt"`
					ClosedAt    *time.Time `json:"closedAt"`
					Author      *Actor     `json:"author"`
					Assignees   struct {
						Nodes []struct {
							Login string `json:"login"`
						} `json:"nodes"`
					} `json:"assignees"`
					Labels struct {
						Nodes []struct {
							Name string `json:"name"`
						} `json:"nodes"`
					} `json:"labels"`
					Comments struct {
						PageInfo pageInfo  `json:"pageInfo"`
						Nodes    []Comment `json:"nodes"`
					} `json:"comments"`
				} `json:"nodes"`
			} `json:"issues"`
		} `json:"repository"`
	}
	if err := c.graphql(ctx, issuesQuery, vars, &data); err != nil {
		return nil, "", false, err
	}
	if data.Repository == nil {
		return nil, "", false, &APIError{Status: http.StatusNotFound, Message: "repository not found"}
	}
	nodes := data.Repository.Issues.Nodes
	out := make([]Issue, 0, len(nodes))
	for _, n := range nodes {
		iss := Issue{
			Number:      n.Number,
			Title:       n.Title,
			Body:        n.Body,
			URL:         n.URL,
			State:       n.State,
			StateReason: n.StateReason,
			CreatedAt:   n.CreatedAt,
			UpdatedAt:   n.UpdatedAt,
			ClosedAt:    n.ClosedAt,
			Author:      n.Author,
			Comments:    n.Comments.Nodes,
		}
		for _, a := range n.Assignees.Nodes {
			if a.Login != "" {
				iss.Assignees = append(iss.Assignees, a.Login)
			}
		}
		for _, l := range n.Labels.Nodes {
			if l.Name != "" {
				iss.Labels = append(iss.Labels, l.Name)
			}
		}
		if n.Comments.PageInfo.HasNextPage && n.Comments.PageInfo.EndCursor != "" {
			more, err := c.fetchMoreIssueComments(ctx, owner, name, n.Number, n.Comments.PageInfo.EndCursor)
			if err != nil {
				return nil, "", false, err
			}
			iss.Comments = append(iss.Comments, more...)
		}
		out = append(out, iss)
	}
	pi := data.Repository.Issues.PageInfo
	return out, pi.EndCursor, pi.HasNextPage, nil
}

const discussionsQuery = `
query($owner: String!, $name: String!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    discussions(first: $first, after: $after, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number
        title
        body
        url
        closed
        createdAt
        updatedAt
        category { name }
        author { __typename login ... on User { name email } }
        answer {
          body
          createdAt
          author { __typename login ... on User { name email } }
        }
        comments(first: 50) {
          pageInfo { hasNextPage endCursor }
          nodes {
            id
            body
            createdAt
            author { __typename login ... on User { name email } }
            replies(first: 20) {
              pageInfo { hasNextPage endCursor }
              nodes {
                body
                createdAt
                author { __typename login ... on User { name email } }
              }
            }
          }
        }
      }
    }
  }
}`

type graphqlDiscussionCommentNode struct {
	ID        string    `json:"id"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
	Author    *Actor    `json:"author"`
	Replies   struct {
		PageInfo pageInfo  `json:"pageInfo"`
		Nodes    []Comment `json:"nodes"`
	} `json:"replies"`
}

// FetchDiscussions fetches one page of Discussions ordered by updatedAt DESC.
func (c *Client) FetchDiscussions(ctx context.Context, owner, name, after string) ([]Discussion, string, bool, error) {
	vars := map[string]any{"owner": owner, "name": name, "first": pageSize}
	if after != "" {
		vars["after"] = after
	}
	var data struct {
		Repository *struct {
			Discussions struct {
				PageInfo pageInfo `json:"pageInfo"`
				Nodes    []struct {
					Number    int       `json:"number"`
					Title     string    `json:"title"`
					Body      string    `json:"body"`
					URL       string    `json:"url"`
					Closed    bool      `json:"closed"`
					CreatedAt time.Time `json:"createdAt"`
					UpdatedAt time.Time `json:"updatedAt"`
					Category  *struct {
						Name string `json:"name"`
					} `json:"category"`
					Author   *Actor   `json:"author"`
					Answer   *Comment `json:"answer"`
					Comments struct {
						PageInfo pageInfo                       `json:"pageInfo"`
						Nodes    []graphqlDiscussionCommentNode `json:"nodes"`
					} `json:"comments"`
				} `json:"nodes"`
			} `json:"discussions"`
		} `json:"repository"`
	}
	if err := c.graphql(ctx, discussionsQuery, vars, &data); err != nil {
		return nil, "", false, err
	}
	if data.Repository == nil {
		return nil, "", false, &APIError{Status: http.StatusNotFound, Message: "repository not found"}
	}
	nodes := data.Repository.Discussions.Nodes
	out := make([]Discussion, 0, len(nodes))
	for _, n := range nodes {
		d := Discussion{
			Number:    n.Number,
			Title:     n.Title,
			Body:      n.Body,
			URL:       n.URL,
			Closed:    n.Closed,
			CreatedAt: n.CreatedAt,
			UpdatedAt: n.UpdatedAt,
			Author:    n.Author,
			Answer:    n.Answer,
		}
		if n.Category != nil {
			d.Category = n.Category.Name
		}
		for _, cm := range n.Comments.Nodes {
			dc, err := c.materializeDiscussionComment(ctx, cm)
			if err != nil {
				return nil, "", false, err
			}
			d.Comments = append(d.Comments, dc)
		}
		if n.Comments.PageInfo.HasNextPage && n.Comments.PageInfo.EndCursor != "" {
			more, err := c.fetchMoreDiscussionComments(ctx, owner, name, n.Number, n.Comments.PageInfo.EndCursor)
			if err != nil {
				return nil, "", false, err
			}
			d.Comments = append(d.Comments, more...)
		}
		out = append(out, d)
	}
	pi := data.Repository.Discussions.PageInfo
	return out, pi.EndCursor, pi.HasNextPage, nil
}

const maxCommentPages = 20

const morePRCommentsQuery = `
query($owner: String!, $name: String!, $number: Int!, $after: String!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      comments(first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes { body createdAt author { __typename login ... on User { name email } } }
      }
    }
  }
}`

func (c *Client) fetchMorePRComments(ctx context.Context, owner, name string, number int, after string) ([]Comment, error) {
	var out []Comment
	cursor := after
	for page := 0; page < maxCommentPages; page++ {
		var data struct {
			Repository *struct {
				PullRequest *struct {
					Comments struct {
						PageInfo pageInfo  `json:"pageInfo"`
						Nodes    []Comment `json:"nodes"`
					} `json:"comments"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := c.graphql(ctx, morePRCommentsQuery, map[string]any{
			"owner": owner, "name": name, "number": number, "after": cursor,
		}, &data); err != nil {
			return nil, err
		}
		if data.Repository == nil || data.Repository.PullRequest == nil {
			return out, nil
		}
		conn := data.Repository.PullRequest.Comments
		out = append(out, conn.Nodes...)
		if !conn.PageInfo.HasNextPage || conn.PageInfo.EndCursor == "" || conn.PageInfo.EndCursor == cursor {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

const moreIssueCommentsQuery = `
query($owner: String!, $name: String!, $number: Int!, $after: String!) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      comments(first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes { body createdAt author { __typename login ... on User { name email } } }
      }
    }
  }
}`

func (c *Client) fetchMoreIssueComments(ctx context.Context, owner, name string, number int, after string) ([]Comment, error) {
	var out []Comment
	cursor := after
	for page := 0; page < maxCommentPages; page++ {
		var data struct {
			Repository *struct {
				Issue *struct {
					Comments struct {
						PageInfo pageInfo  `json:"pageInfo"`
						Nodes    []Comment `json:"nodes"`
					} `json:"comments"`
				} `json:"issue"`
			} `json:"repository"`
		}
		if err := c.graphql(ctx, moreIssueCommentsQuery, map[string]any{
			"owner": owner, "name": name, "number": number, "after": cursor,
		}, &data); err != nil {
			return nil, err
		}
		if data.Repository == nil || data.Repository.Issue == nil {
			return out, nil
		}
		conn := data.Repository.Issue.Comments
		out = append(out, conn.Nodes...)
		if !conn.PageInfo.HasNextPage || conn.PageInfo.EndCursor == "" || conn.PageInfo.EndCursor == cursor {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

const morePRReviewsQuery = `
query($owner: String!, $name: String!, $number: Int!, $after: String!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviews(first: 50, after: $after, states: [APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED]) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id
          state
          body
          submittedAt
          author { __typename login ... on User { name email } }
          comments(first: 30) {
            pageInfo { hasNextPage endCursor }
            nodes { body path createdAt author { __typename login ... on User { name email } } }
          }
        }
      }
    }
  }
}`

const morePRReviewCommentsQuery = `
query($reviewID: ID!, $after: String!) {
  node(id: $reviewID) {
    ... on PullRequestReview {
      comments(first: 50, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes { body path createdAt author { __typename login ... on User { name email } } }
      }
    }
  }
}`

func (c *Client) materializeReview(ctx context.Context, rv graphqlReviewNode) (Review, error) {
	review := Review{
		Author:      rv.Author,
		State:       rv.State,
		Body:        rv.Body,
		SubmittedAt: rv.SubmittedAt,
		Comments:    rv.Comments.Nodes,
	}
	if rv.ID != "" && rv.Comments.PageInfo.HasNextPage && rv.Comments.PageInfo.EndCursor != "" {
		more, err := c.fetchMorePRReviewComments(ctx, rv.ID, rv.Comments.PageInfo.EndCursor)
		if err != nil {
			return Review{}, err
		}
		review.Comments = append(review.Comments, more...)
	}
	return review, nil
}

func (c *Client) fetchMorePRReviews(ctx context.Context, owner, name string, number int, after string) ([]Review, error) {
	var out []Review
	cursor := after
	for page := 0; page < maxCommentPages; page++ {
		var data struct {
			Repository *struct {
				PullRequest *struct {
					Reviews struct {
						PageInfo pageInfo            `json:"pageInfo"`
						Nodes    []graphqlReviewNode `json:"nodes"`
					} `json:"reviews"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := c.graphql(ctx, morePRReviewsQuery, map[string]any{
			"owner": owner, "name": name, "number": number, "after": cursor,
		}, &data); err != nil {
			return nil, err
		}
		if data.Repository == nil || data.Repository.PullRequest == nil {
			return out, nil
		}
		conn := data.Repository.PullRequest.Reviews
		for _, rv := range conn.Nodes {
			review, err := c.materializeReview(ctx, rv)
			if err != nil {
				return nil, err
			}
			out = append(out, review)
		}
		if !conn.PageInfo.HasNextPage || conn.PageInfo.EndCursor == "" || conn.PageInfo.EndCursor == cursor {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

func (c *Client) fetchMorePRReviewComments(ctx context.Context, reviewID, after string) ([]Comment, error) {
	var out []Comment
	cursor := after
	for page := 0; page < maxCommentPages; page++ {
		var data struct {
			Node *struct {
				Comments struct {
					PageInfo pageInfo  `json:"pageInfo"`
					Nodes    []Comment `json:"nodes"`
				} `json:"comments"`
			} `json:"node"`
		}
		if err := c.graphql(ctx, morePRReviewCommentsQuery, map[string]any{
			"reviewID": reviewID, "after": cursor,
		}, &data); err != nil {
			return nil, err
		}
		if data.Node == nil {
			return out, nil
		}
		conn := data.Node.Comments
		out = append(out, conn.Nodes...)
		if !conn.PageInfo.HasNextPage || conn.PageInfo.EndCursor == "" || conn.PageInfo.EndCursor == cursor {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

const moreDiscussionCommentsQuery = `
query($owner: String!, $name: String!, $number: Int!, $after: String!) {
  repository(owner: $owner, name: $name) {
    discussion(number: $number) {
      comments(first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id body createdAt author { __typename login ... on User { name email } }
          replies(first: 20) {
            pageInfo { hasNextPage endCursor }
            nodes { body createdAt author { __typename login ... on User { name email } } }
          }
        }
      }
    }
  }
}`

const moreDiscussionRepliesQuery = `
query($commentID: ID!, $after: String!) {
  node(id: $commentID) {
    ... on DiscussionComment {
      replies(first: 50, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes { body createdAt author { __typename login ... on User { name email } } }
      }
    }
  }
}`

func (c *Client) materializeDiscussionComment(ctx context.Context, cm graphqlDiscussionCommentNode) (DiscussionComment, error) {
	dc := DiscussionComment{
		Comment: Comment{Author: cm.Author, Body: cm.Body, CreatedAt: cm.CreatedAt},
		Replies: cm.Replies.Nodes,
	}
	if cm.ID != "" && cm.Replies.PageInfo.HasNextPage && cm.Replies.PageInfo.EndCursor != "" {
		more, err := c.fetchMoreDiscussionReplies(ctx, cm.ID, cm.Replies.PageInfo.EndCursor)
		if err != nil {
			return DiscussionComment{}, err
		}
		dc.Replies = append(dc.Replies, more...)
	}
	return dc, nil
}

func (c *Client) fetchMoreDiscussionReplies(ctx context.Context, commentID, after string) ([]Comment, error) {
	var out []Comment
	cursor := after
	for page := 0; page < maxCommentPages; page++ {
		var data struct {
			Node *struct {
				Replies struct {
					PageInfo pageInfo  `json:"pageInfo"`
					Nodes    []Comment `json:"nodes"`
				} `json:"replies"`
			} `json:"node"`
		}
		if err := c.graphql(ctx, moreDiscussionRepliesQuery, map[string]any{
			"commentID": commentID, "after": cursor,
		}, &data); err != nil {
			return nil, err
		}
		if data.Node == nil {
			return out, nil
		}
		conn := data.Node.Replies
		out = append(out, conn.Nodes...)
		if !conn.PageInfo.HasNextPage || conn.PageInfo.EndCursor == "" || conn.PageInfo.EndCursor == cursor {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

func (c *Client) fetchMoreDiscussionComments(ctx context.Context, owner, name string, number int, after string) ([]DiscussionComment, error) {
	var out []DiscussionComment
	cursor := after
	for page := 0; page < maxCommentPages; page++ {
		var data struct {
			Repository *struct {
				Discussion *struct {
					Comments struct {
						PageInfo pageInfo                       `json:"pageInfo"`
						Nodes    []graphqlDiscussionCommentNode `json:"nodes"`
					} `json:"comments"`
				} `json:"discussion"`
			} `json:"repository"`
		}
		if err := c.graphql(ctx, moreDiscussionCommentsQuery, map[string]any{
			"owner": owner, "name": name, "number": number, "after": cursor,
		}, &data); err != nil {
			return nil, err
		}
		if data.Repository == nil || data.Repository.Discussion == nil {
			return out, nil
		}
		conn := data.Repository.Discussion.Comments
		for _, cm := range conn.Nodes {
			dc, err := c.materializeDiscussionComment(ctx, cm)
			if err != nil {
				return nil, err
			}
			out = append(out, dc)
		}
		if !conn.PageInfo.HasNextPage || conn.PageInfo.EndCursor == "" || conn.PageInfo.EndCursor == cursor {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

func (c *Client) graphql(ctx context.Context, query string, variables map[string]any, dest any) error {
	payload, err := json.Marshal(map[string]any{
		"query":     query,
		"variables": variables,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphqlURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	body, err := c.do(ctx, req)
	if err != nil {
		return err
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("github: decode graphql envelope: %w", err)
	}
	if len(env.Errors) > 0 {
		if env.Errors[0].Type == "NOT_FOUND" {
			return &APIError{Status: http.StatusNotFound, Message: env.Errors[0].Message}
		}
		return &APIError{Message: env.Errors[0].Message}
	}
	if len(env.Data) == 0 {
		return &APIError{Message: "empty graphql data"}
	}
	if err := json.Unmarshal(env.Data, dest); err != nil {
		return fmt.Errorf("github: decode graphql data: %w", err)
	}
	return nil
}

func (c *Client) do(ctx context.Context, req *http.Request) ([]byte, error) {
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "diderot-github-connector")

	var bodyBytes []byte
	if req.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
	}

	refreshedAuth := false
	for attempt := 0; attempt <= maxRetries; attempt++ {
		tok, err := c.tokens.Token(ctx)
		if err != nil {
			return nil, err
		}
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, err
		}
		attemptReq := req.Clone(ctx)
		attemptReq.Header.Set("Authorization", "Bearer "+tok)
		if bodyBytes != nil {
			attemptReq.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}
		resp, err := c.http.Do(attemptReq)
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if len(data) > maxResponseBytes {
			return nil, fmt.Errorf("github: response exceeded %d bytes", maxResponseBytes)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return data, nil
		}
		// If a cached GitHub App installation token was rejected (clock skew or
		// early revocation), invalidate it and re-mint once without consuming a
		// rate-limit retry slot.
		if resp.StatusCode == http.StatusUnauthorized && !refreshedAuth && c.tokens.Invalidate(tok) {
			refreshedAuth = true
			attempt--
			continue
		}
		// Retry 429, 5xx, primary 403 rate limits (X-RateLimit-Remaining: 0),
		// and secondary 403 rate limits (403 carrying Retry-After).
		isRateLimited403 := resp.StatusCode == http.StatusForbidden &&
			(resp.Header.Get("X-RateLimit-Remaining") == "0" || strings.TrimSpace(resp.Header.Get("Retry-After")) != "")
		if (resp.StatusCode == http.StatusTooManyRequests || isRateLimited403 || resp.StatusCode >= 500) && attempt < maxRetries {
			delay := retryDelay(resp.Header, attempt)
			c.limiter.PauseUntil(time.Now().Add(delay))
			if err := sleepCtx(ctx, delay); err != nil {
				return nil, err
			}
			continue
		}
		return nil, &APIError{
			Status:  resp.StatusCode,
			Message: http.StatusText(resp.StatusCode),
		}
	}
	return nil, &APIError{Status: http.StatusTooManyRequests, Message: "rate limit retries exhausted"}
}

func retryDelay(h http.Header, attempt int) time.Duration {
	const maxRateLimitWait = 5 * time.Minute
	if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
		if secs, err := strconv.ParseInt(ra, 10, 64); err == nil && secs > 0 {
			return min(time.Duration(min(secs, int64(maxRateLimitWait/time.Second)))*time.Second, maxRateLimitWait)
		}
		if when, err := http.ParseTime(ra); err == nil {
			if d := time.Until(when); d > 0 {
				return min(d, maxRateLimitWait)
			}
		}
	}
	if reset := strings.TrimSpace(h.Get("X-RateLimit-Reset")); reset != "" {
		if ts, err := strconv.ParseInt(reset, 10, 64); err == nil {
			if d := time.Until(time.Unix(ts, 0)); d > 0 {
				return min(d, maxRateLimitWait)
			}
		}
	}
	return time.Duration(1<<attempt) * time.Second
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
