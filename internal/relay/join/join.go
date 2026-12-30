// Package join registers a repo with a team and gets its token where the server
// gives one per repo. It logs nothing, and no error or result carries a token.
package join

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

// Status is where the join ended.
type Status string

// The statuses of a Result.
const (
	Ready       Status = "ready"
	Waiting     Status = "waiting for approval"
	SignIn      Status = "sign-in needed"
	NoAccess    Status = "no access"
	Unreachable Status = "unreachable"
)

// A mint that was sent is finished, so these outlive the caller's context.
// Tests shorten them.
var mintTimeout, storeTimeout, revokeTimeout = 30 * time.Second, 30 * time.Second, 30 * time.Second

// Request is one repo to join.
type Request struct {
	// Client calls HQ with the developer login. It must have a Gate, whose key
	// is the one sent.
	Client *onboard.Client
	// Repo is the repo key; the gate's key is sent in its place.
	Repo, CloneID string
	// Store and Account hold the repo's token; an empty Account is
	// "svc:<clone-id>@<server>".
	Store   secret.Store
	Account string
	// Team chooses the team for the key being sent.
	Team func(key string, me onboard.Me) (string, error)
	// NoToken forbids a repo token; NewToken asks for one although a valid one
	// is stored.
	NoToken, NewToken bool
	// NamedOnly trusts a stored token only if its entry names the repo: a
	// first join, where nothing else says which repo an unnamed one is for.
	NamedOnly bool
	// BeforeToken, if set, runs once the repo needs no approval, before the
	// token step; Stored runs once a new token is stored, before the one it
	// replaces is revoked. Their errors are returned as they are.
	BeforeToken func(context.Context) error
	Stored      func(ctx context.Context, tokenID string) error
}

// Result is where the join ended and what it learned.
type Result struct {
	Status Status // "" when Join returns an error
	// Account is the credential the relay sends with, when Ready.
	Account string
	Me      *onboard.Me // the last /v1/me answer
	Team    string
	// Cred is how HQ left the developer login.
	Cred        onboard.CredState
	Unreachable error
	// Refused is the step HQ refused for a missing scope, with NoAccess.
	Refused                            error
	RegistrationAttempted, MintRefused bool
	// TokenPresent says a valid repo token is stored; Minted that it is new.
	TokenPresent, Minted bool
	TokenID              string
	TokenExpires         time.Time
	// UnrevokedID is a replaced token that could not be revoked, and why.
	UnrevokedID, UnrevokedError string
}

// StepError is a failed step.
type StepError struct {
	Step string
	Err  error
}

func (e *StepError) Error() string { return e.Step + ": " + e.Err.Error() }
func (e *StepError) Unwrap() error { return e.Err }

// Join runs the steps for one repo. An error is a join that stopped for a
// reason no Status names: the gate, the store, a hook or an HQ answer.
func Join(ctx context.Context, r Request) (Result, error) {
	res := Result{Cred: onboard.CredOK}
	if r.Client == nil || r.Client.Gate == nil {
		return res, errors.New("join: the client has no gate")
	}
	// The team belongs to the key, so the key must not change part way.
	c, gate, pinned := *r.Client, r.Client.Gate, ""
	c.Gate = func(ctx context.Context) (string, error) {
		key, err := gate(ctx)
		if err != nil {
			return "", err
		}
		if pinned == "" {
			pinned = key
		}
		if key != pinned {
			return "", errors.New("the repo key changed while joining")
		}
		return key, nil
	}
	fail := func(step string, err error) (Result, error) {
		// A gate cut short by an ended context is not a refusal.
		if ctx.Err() != nil {
			return res, &StepError{step, ctx.Err()}
		}
		if !res.classify(step, err) {
			return res, &StepError{step, err}
		}
		return res, nil
	}

	// Step 1.
	me, err := c.Me(ctx, r.Repo)
	if err != nil {
		return fail("me", err)
	}
	res.Me = &me
	if !slices.Contains(me.Scopes, "rig.read") {
		res.Status, res.Cred = NoAccess, onboard.CredNoRead
		return res, nil
	}
	team, err := r.Team(pinned, me)
	if err != nil {
		return res, err
	}
	if team == "" {
		return res, errors.New("join: no team for the repo")
	}
	res.Team = team

	// Steps 2 and 3.
	member := slices.Contains(me.Teams, team)
	state, pendingTeam := repoState(me)
	doRegister := state == "not_registered" ||
		(state == "pending" && ((pendingTeam != "" && pendingTeam != team) || member))
	doJoin := (state == "not_registered" || state == "pending") && !member && !joinPending(me, team)
	if doRegister {
		res.RegistrationAttempted = true
		if _, err := c.Register(ctx, team, r.Repo); err != nil {
			return fail("register repo", err)
		}
	}
	if doJoin {
		if _, err := c.Join(ctx, team); err != nil {
			return fail("join team", err)
		}
	}

	// Step 4.
	if doRegister || doJoin {
		again, err := c.Me(ctx, r.Repo)
		if err != nil {
			return fail("me", err)
		}
		me = again
		res.Me = &again
	}
	state, pendingTeam = repoState(me)
	visible := state == "visible" || state == "registered_empty"
	if (!visible && joinPending(me, team)) || state == "pending" {
		res.Status = Waiting
		return res, nil
	}

	// Step 5.
	if me.Mode != "oidc" && me.Mode != "builtin" {
		res.Status = NoAccess
		return res, nil
	}
	if r.BeforeToken != nil {
		if err := r.BeforeToken(ctx); err != nil {
			return res, err
		}
	}
	if me.Mode == "oidc" {
		res.Status, res.Account = Ready, r.Client.Server
		return res, nil
	}
	account := r.Account
	if account == "" {
		account = "svc:" + r.CloneID + "@" + r.Client.Server
	}
	// Only a missing or unreadable value may be replaced: a store that fails to
	// read may hold a valid token.
	old, err := login.Read(ctx, r.Store, account)
	if err != nil && !errors.Is(err, secret.ErrNotFound) && !errors.Is(err, login.ErrUnreadable) {
		return res, &StepError{"read the stored token", err}
	}
	// An entry that names no repo is trusted unless NamedOnly; one for another
	// repo is replaced.
	valid := err == nil && old.Kind == "bearer" && old.Token != "" && (old.Repo == pinned || old.Repo == "" && !r.NamedOnly) &&
		(old.ExpiresAt.IsZero() || old.ExpiresAt.After(time.Now()))
	if valid {
		res.TokenPresent, res.TokenID, res.TokenExpires = true, old.ID, old.ExpiresAt
	}
	if r.NoToken || (valid && !r.NewToken) {
		res.Status, res.Account = Ready, account
		return res, nil
	}
	res.TokenPresent, res.TokenID, res.TokenExpires = false, "", time.Time{}
	tok, err := mintToken(ctx, c, r.Repo, r.CloneID)
	if err != nil {
		return fail("service token", err)
	}
	revoke := func(token, id string) error {
		rctx, cancel := detached(ctx, revokeTimeout)
		defer cancel()
		rc := c
		rc.Token = login.Static(token).Token
		return rc.RevokeServiceToken(rctx, id)
	}
	b, err := json.Marshal(login.Credential{Kind: "bearer", Token: tok.Token, ID: tok.ID, ExpiresAt: tok.ExpiresAt, Repo: pinned})
	if err == nil {
		sctx, cancel := detached(ctx, storeTimeout)
		defer cancel()
		err = r.Store.Set(sctx, account, string(b))
	}
	if err != nil {
		msg := onboard.Redact(err.Error(), tok.Token)
		// A token may always delete itself, so its 404 means it is gone.
		if rerr := revoke(tok.Token, tok.ID); rerr != nil && status(rerr) != http.StatusNotFound {
			return res, fmt.Errorf("store service token: %s; the new token %s could not be revoked (%s); run rig-hq admin token revoke %s", msg, tok.ID, onboard.Redact(rerr.Error(), tok.Token), tok.ID)
		}
		return res, fmt.Errorf("store service token: %s; the new token was revoked, rerun install", msg)
	}
	res.TokenPresent, res.Minted, res.TokenID, res.TokenExpires = true, true, tok.ID, tok.ExpiresAt
	if r.Stored != nil {
		if err := r.Stored(ctx, tok.ID); err != nil {
			return res, err
		}
	}
	if old.ID != "" && old.ID != tok.ID {
		// 404 and 401 (the server revoked it at the mint) need no word.
		if err := revoke(old.Token, old.ID); err != nil && status(err) != http.StatusNotFound && status(err) != http.StatusUnauthorized {
			res.UnrevokedID, res.UnrevokedError = old.ID, onboard.Redact(err.Error(), old.Token, tok.Token)
		}
	}
	res.Status, res.Account = Ready, account
	return res, nil
}

// detached outlives ctx, for at most d.
func detached(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// mintToken asks for a token. A request that was sent is finished even if ctx ends,
// since the server ends the old token. The gate and the login fetch still obey
// ctx, and nothing is sent once it has ended.
func mintToken(ctx context.Context, c onboard.Client, repo, cloneID string) (onboard.ServiceToken, error) {
	gate, token := c.Gate, c.Token
	c.Gate = func(context.Context) (string, error) { return gate(ctx) }
	c.Token = func(context.Context) (string, error) {
		tok, err := token(ctx)
		if err == nil {
			err = ctx.Err()
		}
		return tok, err
	}
	mctx, cancel := detached(ctx, mintTimeout)
	defer cancel()
	return c.MintServiceToken(mctx, repo, cloneID)
}

// classify sets the status an HQ call's error names and reports whether it
// names one.
func (res *Result) classify(step string, err error) bool {
	var ae *onboard.APIError
	code := ""
	if errors.As(err, &ae) {
		code = ae.Code
	}
	switch st := status(err); {
	case errors.Is(err, onboard.ErrHeld):
		return false
	case errors.Is(err, secret.ErrNotFound):
		res.Status, res.Cred = SignIn, onboard.CredMissing
	case errors.Is(err, oidcdev.ErrNoRefreshToken):
		res.Status, res.Cred = SignIn, onboard.CredExpired
	case errors.Is(err, oidcdev.ErrRefreshRejected), errors.Is(err, oidcdev.ErrLoginReplaced),
		errors.Is(err, login.ErrUnreadable), errors.Is(err, login.ErrUnknownKind), st == http.StatusUnauthorized:
		res.Status, res.Cred = SignIn, onboard.CredRejected
	case errors.Is(err, oidcdev.ErrIssuerUnreachable), errors.Is(err, onboard.ErrUnreachable):
		res.Status, res.Unreachable = Unreachable, err
	case st == http.StatusForbidden && step == "me":
		res.Status, res.Cred = NoAccess, onboard.CredNoRead
	case st == http.StatusForbidden && code == "INSUFFICIENT_SCOPE":
		res.Status, res.Refused = NoAccess, &StepError{step, err}
	case st == http.StatusForbidden && step == "service token" && code == "REPO_NOT_REGISTERED":
		res.Status, res.MintRefused = NoAccess, true
	default:
		return false
	}
	return true
}

func status(err error) int {
	var ae *onboard.APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

func repoState(me onboard.Me) (state, pendingTeam string) {
	if me.Repo == nil || me.Repo.State == "" {
		return "not_registered", ""
	}
	return me.Repo.State, me.Repo.PendingTeam
}

func joinPending(me onboard.Me, team string) bool {
	return slices.ContainsFunc(me.JoinRequests, func(j onboard.JoinRequest) bool { return j.Team == team })
}
