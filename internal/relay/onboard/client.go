// Package onboard talks to the HQ onboarding routes and turns what a command
// learned into one of the relay onboarding states. It never reads stdin and
// never prints; commands gather facts and show the result.
package onboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
)

// ErrUnreachable marks a transport failure: no answer from HQ.
var ErrUnreachable = errors.New("HQ unreachable")

// ErrHeld means the gate refused the call: no token was fetched, nothing sent.
var ErrHeld = errors.New("held by the gate")

// credentialError is a failed token fetch. Its text is scrubbed; Unwrap keeps
// the cause for errors.Is and errors.As.
type credentialError struct {
	msg string
	err error
}

func (e *credentialError) Error() string { return e.msg }
func (e *credentialError) Unwrap() error { return e.err }

// APIError is any non-2xx answer from HQ.
type APIError struct {
	Status        int
	Code, Message string
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("HQ answered %d", e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

var codeRE = regexp.MustCompile(`^rhqi_[A-Z2-7]{26,}$`)

// ParseInvite splits "<server>#<code>". Its errors never contain the code.
func ParseInvite(s string) (server, code string, err error) {
	raw, code, ok := strings.Cut(strings.TrimSpace(s), "#")
	if !ok {
		return "", "", errors.New("invalid invite: missing '#' between server and code")
	}
	server, nerr := relayconf.NormaliseServer(raw)
	if nerr != nil {
		return "", "", fmt.Errorf("invalid invite: server: %v", nerr)
	}
	if code == "" {
		return "", "", errors.New("invalid invite: empty code")
	}
	if !codeRE.MatchString(code) {
		return "", "", errors.New("invalid invite: code is malformed")
	}
	return server, code, nil
}

// Client calls the HQ onboarding routes. Server is a normalised base URL.
type Client struct {
	Server string
	HTTP   *http.Client
	Token  func(ctx context.Context) (string, error)
	// Gate is asked before each call that names a repo or a team, and before
	// its token fetch. The repo key it returns is sent in place of the caller's.
	Gate func(ctx context.Context) (repoKey string, err error)
}

// Redeemed is the result of redeeming an invite code.
type Redeemed struct {
	Token, Subject, Team string
	ExpiresAt            time.Time
}

// JoinRequest is a pending team join request on /v1/me.
type JoinRequest struct {
	Team string
}

// RepoView is the caller's view of one repo on /v1/me.
type RepoView struct {
	State       string
	Teams       []string
	PendingTeam string
}

// Me is the /v1/me response.
type Me struct {
	Subject, Mode string
	Scopes, Teams []string
	JoinRequests  []JoinRequest
	Repo          *RepoView
	UIURL         string
}

// Outcome is the status of a register or join call.
type Outcome struct {
	Status         int
	ApproveCommand string
}

// ServiceToken is a minted relay service token.
type ServiceToken struct {
	ID, Token string
	ExpiresAt time.Time
}

const maxResponse = 1 << 20

var shapeRE = regexp.MustCompile(`rhqi_[A-Za-z0-9]+|\b[0-9a-fA-F]{64}\b`)

// Redact hides each secret and its SHA-256 hex in msg, in order. An empty
// secret is skipped.
func Redact(msg string, secrets ...string) string {
	for _, s := range secrets {
		if s == "" {
			continue
		}
		sum := sha256.Sum256([]byte(s))
		h := hex.EncodeToString(sum[:])
		msg = strings.ReplaceAll(msg, s, "[redacted]")
		msg = strings.ReplaceAll(msg, h, "[redacted]")
		msg = strings.ReplaceAll(msg, strings.ToUpper(h), "[redacted]")
	}
	return msg
}

// scrub is Redact, then hides anything shaped like an invite code or a SHA-256 hex.
func scrub(msg string, secrets ...string) string {
	msg = Redact(msg, secrets...)
	return shapeRE.ReplaceAllString(msg, "[redacted]")
}

func (c *Client) do(ctx context.Context, method, path string, body any, auth bool, out any, secrets ...string) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Server, "/")+path, rd)
	if err != nil {
		return 0, errors.New("bad request: " + scrub(err.Error(), secrets...))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if auth {
		if c.Token == nil {
			return 0, errors.New("no credential available")
		}
		tok, err := c.Token(ctx)
		if err != nil {
			return 0, &credentialError{msg: "credential: " + scrub(err.Error(), secrets...), err: err}
		}
		secrets = append(secrets, tok)
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	if c.Gate != nil {
		// A redirect would be a request the gate was not asked about.
		direct := *hc
		direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &direct
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: %s", ErrUnreachable, scrub(err.Error(), secrets...))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("%w: reading response: %s", ErrUnreachable, scrub(err.Error(), secrets...))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var p struct{ Code, Detail, Title string }
		_ = json.Unmarshal(data, &p)
		msg := p.Detail
		if msg == "" {
			msg = p.Title
		}
		return resp.StatusCode, &APIError{Status: resp.StatusCode, Code: scrub(p.Code, secrets...), Message: scrub(msg, secrets...)}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, errors.New("unreadable response from HQ")
		}
	}
	return resp.StatusCode, nil
}

// gated asks the gate, if any, and returns the repo key to send.
func (c *Client) gated(ctx context.Context, repo string) (string, error) {
	if c.Gate == nil {
		return repo, nil
	}
	key, err := c.Gate(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrHeld, err)
	}
	return key, nil
}

// Redeem exchanges an invite code for a developer token. It sends no bearer.
func (c *Client) Redeem(ctx context.Context, code string) (Redeemed, error) {
	var r struct {
		Token     string    `json:"token"`
		Subject   string    `json:"subject"`
		Team      string    `json:"team"`
		ServerURL string    `json:"server_url"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if _, err := c.do(ctx, http.MethodPost, "/v1/invites/redeem", map[string]string{"code": code}, false, &r, code); err != nil {
		return Redeemed{}, err
	}
	return Redeemed{Token: r.Token, Subject: r.Subject, Team: r.Team, ExpiresAt: r.ExpiresAt}, nil
}

// Me fetches /v1/me, with the repo's view when repo is not empty.
func (c *Client) Me(ctx context.Context, repo string) (Me, error) {
	path := "/v1/me"
	if repo != "" {
		repo, err := c.gated(ctx, repo)
		if err != nil {
			return Me{}, err
		}
		path += "?repo=" + url.QueryEscape(repo)
	}
	var r struct {
		Subject      string   `json:"subject"`
		Mode         string   `json:"mode"`
		Scopes       []string `json:"scopes"`
		Teams        []string `json:"teams"`
		JoinRequests []struct {
			Team string `json:"team"`
		} `json:"join_requests"`
		Repo *struct {
			State       string   `json:"state"`
			Teams       []string `json:"teams"`
			PendingTeam string   `json:"pending_team"`
		} `json:"repo"`
		UIURL string `json:"ui_url"`
	}
	if _, err := c.do(ctx, http.MethodGet, path, nil, true, &r); err != nil {
		return Me{}, err
	}
	m := Me{Subject: r.Subject, Mode: r.Mode, Scopes: r.Scopes, Teams: r.Teams, UIURL: r.UIURL}
	for _, j := range r.JoinRequests {
		m.JoinRequests = append(m.JoinRequests, JoinRequest{Team: j.Team})
	}
	if r.Repo != nil {
		m.Repo = &RepoView{State: r.Repo.State, Teams: r.Repo.Teams, PendingTeam: r.Repo.PendingTeam}
	}
	return m, nil
}

func (c *Client) outcome(ctx context.Context, path string, body any) (Outcome, error) {
	var r struct {
		ApproveCommand string `json:"approve_command"`
	}
	st, err := c.do(ctx, http.MethodPost, path, body, true, &r)
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Status: st, ApproveCommand: r.ApproveCommand}, nil
}

// Register files a repo registration for team.
func (c *Client) Register(ctx context.Context, team, repo string) (Outcome, error) {
	repo, err := c.gated(ctx, repo)
	if err != nil {
		return Outcome{}, err
	}
	return c.outcome(ctx, "/v1/repo-registrations", map[string]string{"repo": repo, "team": team})
}

// Join files a join request for team.
func (c *Client) Join(ctx context.Context, team string) (Outcome, error) {
	if _, err := c.gated(ctx, ""); err != nil {
		return Outcome{}, err
	}
	return c.outcome(ctx, "/v1/join-requests", map[string]string{"team": team})
}

// MintServiceToken asks for a write-only token bound to repo and clone.
func (c *Client) MintServiceToken(ctx context.Context, repo, cloneID string) (ServiceToken, error) {
	var r struct {
		ID        string    `json:"id"`
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	repo, err := c.gated(ctx, repo)
	if err != nil {
		return ServiceToken{}, err
	}
	if _, err := c.do(ctx, http.MethodPost, "/v1/relay-tokens", map[string]string{"repo": repo, "clone_id": cloneID}, true, &r); err != nil {
		return ServiceToken{}, err
	}
	return ServiceToken{ID: r.ID, Token: r.Token, ExpiresAt: r.ExpiresAt}, nil
}

// RevokeServiceToken revokes a service token. A 404 is an *APIError: the server
// answers it both for a gone token and for one the caller may not delete, so the
// caller decides by the credential it used.
func (c *Client) RevokeServiceToken(ctx context.Context, id string) error {
	_, err := c.do(ctx, http.MethodDelete, "/v1/relay-tokens/"+url.PathEscape(id), nil, true, nil)
	return err
}
