package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	appJWTClockSkew      = 60 * time.Second
	appJWTLifetime       = 9 * time.Minute
	appTokenRefreshEarly = 5 * time.Minute
	appTokenFallbackTTL  = 50 * time.Minute
)

// tokenProvider supplies Bearer tokens for GitHub API calls. Static PATs
// return one fixed token; GitHub App authentication signs short-lived RS256
// JWTs and exchanges them for cached 1-hour installation access tokens.
type tokenProvider interface {
	Token(ctx context.Context) (string, error)
	// Invalidate discards badToken if it is still cached and reports whether
	// the provider can mint a fresh token on retry.
	Invalidate(badToken string) bool
	// AuthMode returns a human-readable label for pre-flight Test output.
	AuthMode() string
}

type staticTokenSource struct {
	token string
}

func (s staticTokenSource) Token(context.Context) (string, error) { return s.token, nil }
func (staticTokenSource) Invalidate(string) bool                  { return false }
func (staticTokenSource) AuthMode() string                        { return "access token" }

// appTokenSource mints and caches GitHub App installation access tokens.
type appTokenSource struct {
	restBaseURL    string
	appID          string
	installationID string
	privateKey     *rsa.PrivateKey
	http           *http.Client
	now            func() time.Time

	mu        sync.Mutex
	cached    string
	expiresAt time.Time
}

func newAppTokenSource(restBaseURL, appID, installationID, pemText string, hc *http.Client) (*appTokenSource, error) {
	key, err := parseRSAPrivateKeyPEM(pemText)
	if err != nil {
		return nil, err
	}
	return &appTokenSource{
		restBaseURL:    strings.TrimRight(strings.TrimSpace(restBaseURL), "/"),
		appID:          strings.TrimSpace(appID),
		installationID: strings.TrimSpace(installationID),
		privateKey:     key,
		http:           hc,
		now:            time.Now,
	}, nil
}

func (a *appTokenSource) AuthMode() string {
	return fmt.Sprintf("GitHub App %s (installation %s)", a.appID, a.installationID)
}

func (a *appTokenSource) Invalidate(badToken string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if badToken == "" || a.cached == badToken {
		a.cached = ""
		a.expiresAt = time.Time{}
	}
	return true
}

func (a *appTokenSource) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.now().UTC()
	if a.cached != "" && now.Add(appTokenRefreshEarly).Before(a.expiresAt) {
		return a.cached, nil
	}

	jwtToken, err := signGitHubAppJWT(a.appID, a.privateKey, now)
	if err != nil {
		return "", fmt.Errorf("github app: sign jwt: %w", err)
	}

	endpoint := fmt.Sprintf("%s/app/installations/%s/access_tokens", a.restBaseURL, a.installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("github app: build token request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "diderot-github-connector")

	resp, err := a.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("github app: exchange installation token: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return "", fmt.Errorf("github app: read installation token response: %w", readErr)
	}
	if len(data) > maxResponseBytes {
		return "", fmt.Errorf("github app: token response exceeded %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &APIError{
			Status:  resp.StatusCode,
			Message: http.StatusText(resp.StatusCode),
		}
	}

	var decoded struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return "", fmt.Errorf("github app: decode installation token: %w", err)
	}
	if strings.TrimSpace(decoded.Token) == "" {
		return "", errors.New("github app: installation token response contained empty token")
	}
	expiresAt := decoded.ExpiresAt.UTC()
	if expiresAt.IsZero() {
		expiresAt = now.Add(appTokenFallbackTTL)
	}
	a.cached = decoded.Token
	a.expiresAt = expiresAt
	return a.cached, nil
}

// parseRSAPrivateKeyPEM decodes a PKCS#1 ("RSA PRIVATE KEY", GitHub's default
// download format) or PKCS#8 ("PRIVATE KEY") RSA private key PEM. It accepts:
//   - standard multiline PEM,
//   - single-line env/secret values with literal "\n" escapes, and
//   - PEM pasted into a single-line <input type="password"> where the browser
//     stripped newlines or replaced them with spaces.
func parseRSAPrivateKeyPEM(raw string) (*rsa.PrivateKey, error) {
	normalized := strings.TrimSpace(raw)
	if normalized == "" {
		return nil, errors.New("github app: private key is empty")
	}
	if strings.Contains(normalized, `\n`) && !strings.Contains(normalized, "\n") {
		normalized = strings.ReplaceAll(normalized, `\n`, "\n")
	}
	block, _ := pem.Decode([]byte(normalized))
	if block == nil {
		if der, ok := decodeFlattenedPEM(normalized); ok {
			block = &pem.Block{Bytes: der}
		}
	}
	if block == nil {
		return nil, errors.New("github app: private key is not valid PEM")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("github app: parse private key: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github app: private key must be RSA")
	}
	return rsaKey, nil
}

// decodeFlattenedPEM extracts DER bytes when a PEM block had its newlines
// stripped or turned into spaces (for example by a browser <input type="password">).
func decodeFlattenedPEM(s string) ([]byte, bool) {
	beginStart := strings.Index(s, "-----BEGIN ")
	if beginStart < 0 {
		return nil, false
	}
	beginEndRel := strings.Index(s[beginStart+len("-----BEGIN "):], "-----")
	if beginEndRel < 0 {
		return nil, false
	}
	bodyStart := beginStart + len("-----BEGIN ") + beginEndRel + len("-----")
	endStartRel := strings.Index(s[bodyStart:], "-----END ")
	if endStartRel < 0 {
		return nil, false
	}
	b64 := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, s[bodyStart:bodyStart+endStartRel])
	if b64 == "" {
		return nil, false
	}
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, false
	}
	return der, true
}

// signGitHubAppJWT signs an RS256 JWT for GitHub App authentication using the
// standard library alone.
func signGitHubAppJWT(appID string, key *rsa.PrivateKey, now time.Time) (string, error) {
	headerJSON := `{"alg":"RS256","typ":"JWT"}`
	claimsJSON, err := json.Marshal(struct {
		IAT int64  `json:"iat"`
		EXP int64  `json:"exp"`
		ISS string `json:"iss"`
	}{
		IAT: now.Add(-appJWTClockSkew).Unix(),
		EXP: now.Add(appJWTLifetime).Unix(),
		ISS: appID,
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString([]byte(headerJSON)) + "." + enc.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}
