// Package githubauth handles the hosted App's GitHub side (ADR-0035
// "Hundreds of concurrent users, never mixed", Jira MOD-86): minting a
// short-lived token scoped to exactly one installation per job, and
// creating/updating the single review comment on a PR. The interfaces are
// narrow so worker tests use fakes; nothing else in the service touches
// GitHub credentials.
package githubauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	_ "crypto/sha256" // Register SHA-256 for crypto.SignMessage.
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mediusfy/modulex/apperrors"
)

// GitHub API errors.
const (
	// ErrGitHubStatus marks an unexpected HTTP status from the GitHub API.
	ErrGitHubStatus apperrors.Error = "status"
	// ErrMalformedResponse marks a GitHub API response missing a field the
	// caller needs.
	ErrMalformedResponse apperrors.Error = "missing field"
	// ErrInvalidPrivateKey marks an unsuitable GitHub App signing key.
	ErrInvalidPrivateKey apperrors.Error = "invalid App private key"
	// ErrGitHubRequest marks a transport or encoding failure calling the GitHub API.
	ErrGitHubRequest apperrors.Error = "github request"
	// ErrAppJWT marks a failure signing a GitHub App JWT.
	ErrAppJWT apperrors.Error = "signing App JWT"
)

// PRHead resolves a PR's current head SHA over the GitHub REST API (it
// satisfies worker.PRReader). The worker re-anchors its review target on
// this answer because Cloud Tasks deliveries are unordered.
func (c *RESTCommenter) PRHead(ctx context.Context, token, owner, repo string, prNumber int) (string, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.BaseURL, owner, repo, prNumber)
	body, status, _, err := doGitHubRequest(ctx, githubRequest{
		client:      c.HTTP,
		method:      http.MethodGet,
		url:         url,
		bearerToken: token,
		maxBytes:    maxGitHubBodyBytes,
	})
	if err != nil {
		return "", fmt.Errorf("%w: reading PR head: %w", ErrGitHubRequest, err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("reading PR head: %w %d: %s", ErrGitHubStatus, status, body)
	}
	var out struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Head.SHA == "" {
		return "", fmt.Errorf("PR response %w: head sha", ErrMalformedResponse)
	}
	return out.Head.SHA, nil
}

// AppAuth is the production token minter (it satisfies worker.TokenMinter): a GitHub App's ID and private key
// sign a short-lived JWT, exchanged for an installation token via the REST
// API. The private key comes from Secret Manager at startup, never from
// Firestore or the environment of any per-tenant code path.
type AppAuth struct {
	AppID      string
	PrivateKey *rsa.PrivateKey
	BaseURL    string // https://api.github.com; overridable for tests
	HTTP       *http.Client
}

// ParsePrivateKey parses a PEM-encoded PKCS#1 or PKCS#8 RSA key of at least 2048 bits.
func ParsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("%w: no PEM block", ErrInvalidPrivateKey)
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return appSigningKey(key)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: parsing App private key: %w", ErrInvalidPrivateKey, err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%w: not RSA", ErrInvalidPrivateKey)
	}
	return appSigningKey(key)
}

func appSigningKey(key *rsa.PrivateKey) (*rsa.PrivateKey, error) {
	const minRS256Bits = 2048 // RFC 7518, section 3.3.
	if key == nil || key.N == nil || key.N.BitLen() < minRS256Bits {
		return nil, fmt.Errorf("%w: RS256 requires an RSA key of at least %d bits", ErrInvalidPrivateKey, minRS256Bits)
	}
	return key, nil
}

// appJWT builds the App's authentication JWT (RS256, ≤10 minutes).
func (a *AppAuth) appJWT(now time.Time) (string, error) {
	key, err := appSigningKey(a.PrivateKey)
	if err != nil {
		return "", err
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		// 60s clock-drift allowance, per GitHub's App auth docs.
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": a.AppID,
	})
	if err != nil {
		return "", err
	}
	signingInput := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	// GitHub requires RS256. A plain SHA-256 option selects PKCS#1 v1.5
	// signatures for RSA keys. PSS would produce an incompatible PS256 JWT.
	sig, err := crypto.SignMessage(key, rand.Reader, []byte(signingInput), crypto.SHA256)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrAppJWT, err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// minimalReviewPermissions returns the smallest GitHub App permission
// set this service's job actually exercises against the token it mints:
// reading the repository's code (the checkout), reading the PR (head-SHA
// re-anchoring), and writing issue comments (PR comments are posted via
// the issues API). Any installation-level permission beyond this (e.g.
// admin, workflows, other repos' contents) is deliberately never
// requested.
func minimalReviewPermissions() map[string]string {
	return map[string]string{
		"contents":      "read",
		"pull_requests": "read",
		"issues":        "write",
	}
}

// InstallationToken mints a short-lived access token for one installation.
// No job ever holds a token for any other installation.
//
// The token is additionally scoped down to exactly the one repository being
// reviewed, and to the minimum GitHub permissions this service's job
// actually needs (reading PR/repo contents and commenting on issues/PRs):
// an unscoped installation token would carry the installation's full,
// potentially multi-repo, default-permission grant, which is far more
// blast radius than any single review job requires if that token were ever
// leaked or misused.
func (a *AppAuth) InstallationToken(ctx context.Context, installationID int64, owner, repo string) (string, error) {
	jwt, err := a.appJWT(time.Now())
	if err != nil {
		return "", err
	}
	url := fmt.Sprintf("%s/app/installations/%d/access_tokens", a.BaseURL, installationID)
	// Scope the minted token down to exactly the one repository under
	// review and to minimalReviewPermissions, rather than requesting the
	// installation's full default-scoped grant (every repo and permission
	// the installation has access to): a per-job token this narrow limits
	// the blast radius of any single leaked or misused token to one repo
	// and the few permissions this job needs. owner is the repository's
	// account, implied by installationID itself in GitHub's API (the
	// "repositories" field below takes bare repo names within that
	// account), so it is not sent on the wire, but callers always know
	// which repo they're asking for by owner/repo.
	payload, err := json.Marshal(struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}{
		Repositories: []string{repo},
		Permissions:  minimalReviewPermissions(),
	})
	if err != nil {
		return "", fmt.Errorf("%w: encoding scoped token request for %s/%s: %w", ErrGitHubRequest, owner, repo, err)
	}
	body, status, _, err := doGitHubRequest(ctx, githubRequest{
		client:      a.HTTP,
		method:      http.MethodPost,
		url:         url,
		bearerToken: jwt,
		payload:     bytes.NewReader(payload),
		contentType: "application/json",
		maxBytes:    maxGitHubBodyBytes,
	})
	if err != nil {
		return "", fmt.Errorf("%w: minting installation token: %w", ErrGitHubRequest, err)
	}
	if status != http.StatusCreated {
		return "", fmt.Errorf("minting installation token: %w %d %s: %s", ErrGitHubStatus, status, http.StatusText(status), body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", fmt.Errorf("installation token response %w: token", ErrMalformedResponse)
	}
	return out.Token, nil
}

// RESTCommenter posts and updates the App's single review comment on a PR
// over the GitHub REST API (ADR-0035 "update its existing PR comment instead
// of posting a duplicate"). It satisfies worker.Commenter, worker.CommentFinder,
// and worker.PRReader.
type RESTCommenter struct {
	BaseURL string
	HTTP    *http.Client
	// AppID is the GitHub App's numeric ID. FindComment only adopts comments
	// whose performed_via_github_app.id matches AppID; when AppID <= 0,
	// FindComment returns 0 without adopting any comment.
	AppID int64
}

func (c *RESTCommenter) CreateComment(ctx context.Context, token, owner, repo string, prNumber int, body string) (int64, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", c.BaseURL, owner, repo, prNumber)
	respBody, status, err := c.do(ctx, http.MethodPost, url, token, body)
	if err != nil {
		return 0, err
	}
	if status != http.StatusCreated {
		return 0, fmt.Errorf("creating comment: %w %d: %s", ErrGitHubStatus, status, respBody)
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil || out.ID == 0 {
		return 0, fmt.Errorf("create-comment response %w: id", ErrMalformedResponse)
	}
	return out.ID, nil
}

func (c *RESTCommenter) UpdateComment(ctx context.Context, token, owner, repo string, commentID int64, body string) error {
	url := fmt.Sprintf("%s/repos/%s/%s/issues/comments/%d", c.BaseURL, owner, repo, commentID)
	respBody, status, err := c.do(ctx, http.MethodPatch, url, token, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("updating comment %d: %w %d: %s", commentID, ErrGitHubStatus, status, respBody)
	}
	return nil
}

const maxCommentPages = 20

// FindComment returns the ID of the newest issue comment on the PR authored by
// c.AppID whose body contains marker, or 0 if none matches (or c.AppID <= 0).
func (c *RESTCommenter) FindComment(ctx context.Context, token, owner, repo string, prNumber int, marker string) (int64, error) {
	if c.AppID <= 0 {
		return 0, nil
	}
	nextURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments?per_page=100", c.BaseURL, owner, repo, prNumber)
	var matchedID int64
	for page := 0; page < maxCommentPages && nextURL != ""; page++ {
		comments, linkNext, err := c.fetchCommentPage(ctx, token, nextURL)
		if err != nil {
			return 0, err
		}
		for _, cm := range comments {
			if cm.PerformedViaGitHubApp != nil && cm.PerformedViaGitHubApp.ID == c.AppID && strings.Contains(cm.Body, marker) {
				matchedID = cm.ID
			}
		}
		nextURL = ""
		if candidate := linkNext; candidate != "" && sameOrigin(c.BaseURL, candidate) {
			nextURL = candidate
		}
	}
	return matchedID, nil
}

func sameOrigin(baseRaw, nextRaw string) bool {
	base, err := url.Parse(baseRaw)
	if err != nil {
		return false
	}
	next, err := url.Parse(nextRaw)
	if err != nil {
		return false
	}
	return base.Scheme != "" && base.Host != "" &&
		strings.EqualFold(base.Scheme, next.Scheme) &&
		strings.EqualFold(base.Host, next.Host)
}

type issueComment struct {
	ID                    int64  `json:"id"`
	Body                  string `json:"body"`
	PerformedViaGitHubApp *struct {
		ID int64 `json:"id"`
	} `json:"performed_via_github_app"`
}

func (c *RESTCommenter) fetchCommentPage(ctx context.Context, token, pageURL string) ([]issueComment, string, error) {
	respBody, status, hdr, err := doGitHubRequest(ctx, githubRequest{
		client:      c.HTTP,
		method:      http.MethodGet,
		url:         pageURL,
		bearerToken: token,
		maxBytes:    4 * maxGitHubBodyBytes,
	})
	if err != nil {
		return nil, "", fmt.Errorf("%w: reading comments response: %w", ErrGitHubRequest, err)
	}
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("listing comments: %w %d: %s", ErrGitHubStatus, status, respBody)
	}
	var comments []issueComment
	if err := json.Unmarshal(respBody, &comments); err != nil {
		return nil, "", fmt.Errorf("list-comments response %w: %w", ErrMalformedResponse, err)
	}
	return comments, parseNextLink(hdr.Get("Link")), nil
}

func parseNextLink(header string) string {
	for part := range strings.SplitSeq(header, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		start := strings.IndexByte(part, '<')
		end := strings.IndexByte(part, '>')
		if start >= 0 && end > start+1 {
			return part[start+1 : end]
		}
	}
	return ""
}

const maxGitHubBodyBytes = 1 << 20

type githubRequest struct {
	client      *http.Client
	method      string
	url         string
	bearerToken string
	payload     io.Reader
	contentType string
	maxBytes    int64
}

func doGitHubRequest(ctx context.Context, cfg githubRequest) ([]byte, int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, cfg.method, cfg.url, cfg.payload)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.bearerToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	if cfg.contentType != "" {
		req.Header.Set("Content-Type", cfg.contentType)
	}
	resp, err := cfg.client.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, cfg.maxBytes))
	if err != nil {
		return nil, resp.StatusCode, resp.Header, err
	}
	return respBody, resp.StatusCode, resp.Header, nil
}

func (c *RESTCommenter) do(ctx context.Context, method, url, token, commentBody string) ([]byte, int, error) {
	payload, err := json.Marshal(map[string]string{"body": commentBody})
	if err != nil {
		return nil, 0, err
	}
	respBody, status, _, err := doGitHubRequest(ctx, githubRequest{
		client:      c.HTTP,
		method:      method,
		url:         url,
		bearerToken: token,
		payload:     bytes.NewReader(payload),
		contentType: "application/json",
		maxBytes:    maxGitHubBodyBytes,
	})
	return respBody, status, err
}
