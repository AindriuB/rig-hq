// Package login holds the relay's stored logins: one token source for each
// server and account, shared by every repo that uses it, and the marker that
// tells the service a login changed. No error carries a token.
package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

// Credential is the JSON stored under an account: the normalised server URL for
// the developer credential, "svc:<clone-id>@<server>" for a service token.
type Credential struct {
	Kind      string    `json:"kind"`
	Token     string    `json:"token,omitempty"`
	ID        string    `json:"id,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Issuer    string    `json:"issuer,omitempty"`
	ClientID  string    `json:"clientId,omitempty"`
	Scopes    []string  `json:"scopes,omitempty"`
	Access    string    `json:"access,omitempty"`
	Refresh   string    `json:"refresh,omitempty"`
	Expiry    time.Time `json:"expiry,omitzero"`
}

// Static is a token source for a token that is never refreshed.
type Static string

// Token returns the token.
func (s Static) Token(context.Context) (string, error) { return string(s), nil }

var (
	// ErrUnreadable means the stored value is not a credential.
	ErrUnreadable = errors.New("stored credential is unreadable")
	// ErrUnknownKind means the stored credential is of a kind the relay has not.
	ErrUnknownKind = errors.New("stored credential has unknown kind")
)

// Read loads and decodes the credential under account. secret.ErrNotFound is
// returned as is.
func Read(ctx context.Context, st secret.Store, account string) (Credential, error) {
	raw, err := st.Get(ctx, account)
	if err != nil {
		return Credential{}, err
	}
	var cred Credential
	if json.Unmarshal([]byte(raw), &cred) != nil {
		return Credential{}, ErrUnreadable
	}
	return cred, nil
}

// Options set up an OIDC source; a zero wait keeps oidcdev's default.
type Options struct {
	Log                              *slog.Logger
	RefusedWait, WarnAfter, LockWait time.Duration
}

// TokenSource turns a stored credential into a token source; flush saves a
// refreshed OIDC token back under account and is nil for a bearer token. An
// OIDC login is renewed in turn with the other processes that use it.
func TokenSource(st secret.Store, account string, cred Credential, o Options) (client.TokenSource, func(context.Context) error, error) {
	switch cred.Kind {
	case "bearer":
		return Static(cred.Token), nil, nil
	case "oidc":
		src := oidcSource(st, account, cred, o)
		return src, src.Flush, nil
	}
	return nil, nil, ErrUnknownKind
}

func oidcSource(st secret.Store, account string, cred Credential, o Options) *oidcdev.Source {
	last := cred // the credential last read from the store
	src := oidcdev.NewSource(
		oidcdev.Config{Issuer: cred.Issuer, ClientID: cred.ClientID, Scopes: cred.Scopes},
		oidcdev.Tokens{Access: cred.Access, Refresh: cred.Refresh, Expiry: cred.Expiry},
		func(ctx context.Context, t oidcdev.Tokens) error {
			n := last
			n.Access, n.Refresh, n.Expiry = t.Access, t.Refresh, t.Expiry
			b, err := json.Marshal(n)
			if err != nil {
				return err
			}
			return st.Set(ctx, account, string(b))
		})
	src.Load = func(ctx context.Context) (oidcdev.Tokens, error) {
		c, err := Read(ctx, st, account)
		if err != nil {
			return oidcdev.Tokens{}, err
		}
		if c.Kind != cred.Kind || c.Issuer != cred.Issuer || c.ClientID != cred.ClientID {
			return oidcdev.Tokens{}, oidcdev.ErrLoginReplaced
		}
		last = c
		return oidcdev.Tokens{Access: c.Access, Refresh: c.Refresh, Expiry: c.Expiry}, nil
	}
	src.RenewLock = func(ctx context.Context) (func(), error) { return secret.RenewLock(ctx, st, account) }
	src.RefusedWait, src.WarnAfter, src.LockWait = o.RefusedWait, o.WarnAfter, o.LockWait
	src.Log = o.Log
	return src
}

// Sources keeps one token source for each server and account, made on first use.
type Sources struct {
	// Store opens the store that holds server's login; it is asked again for
	// each source that is made.
	Store func(server string) (secret.Store, error)
	Options

	mu sync.Mutex
	m  map[sourceKey]*entry
}

type sourceKey struct{ server, account string }

// entry is one source; mu is held while it is made.
type entry struct {
	mu    sync.Mutex
	src   client.TokenSource
	flush func(context.Context) error
}

// Source returns the shared source of server and account. It reads nothing
// until a token is asked for, and it stays usable after a Drop.
func (s *Sources) Source(server, account string) client.TokenSource {
	return &shared{s: s, key: sourceKey{server, account}}
}

// Drop forgets the source, so that the next use reads the store again. A
// renewed login that was not saved yet is saved first.
func (s *Sources) Drop(ctx context.Context, server, account string) error {
	key := sourceKey{server, account}
	s.mu.Lock()
	e := s.m[key]
	delete(s.m, key)
	s.mu.Unlock()
	return e.save(ctx)
}

// Flush saves the renewed logins of every source.
func (s *Sources) Flush(ctx context.Context) error {
	s.mu.Lock()
	all := make([]*entry, 0, len(s.m))
	for _, e := range s.m {
		all = append(all, e)
	}
	s.mu.Unlock()
	var errs []error
	for _, e := range all {
		errs = append(errs, e.save(ctx))
	}
	return errors.Join(errs...)
}

func (e *entry) save(ctx context.Context) error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.flush == nil {
		return nil
	}
	return e.flush(ctx)
}

// get returns the source of key, reading the store if there is none. A failure
// is not kept.
func (s *Sources) get(ctx context.Context, key sourceKey) (client.TokenSource, error) {
	s.mu.Lock()
	e := s.m[key]
	if e == nil {
		if s.m == nil {
			s.m = map[sourceKey]*entry{}
		}
		e = &entry{}
		s.m[key] = e
	}
	s.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.src != nil {
		return e.src, nil
	}
	st, err := s.Store(key.server)
	if err != nil {
		return nil, err
	}
	cred, err := Read(ctx, st, key.account)
	if err != nil {
		return nil, err
	}
	if cred.Kind != "oidc" {
		src, _, err := TokenSource(st, key.account, cred, s.Options)
		if err != nil {
			return nil, err
		}
		e.src = src
		return src, nil
	}
	src := oidcSource(st, key.account, cred, s.Options)
	// A login that was removed is neither renewed nor written back.
	load := src.Load
	src.Load = func(ctx context.Context) (oidcdev.Tokens, error) {
		t, err := load(ctx)
		if errors.Is(err, secret.ErrNotFound) {
			err = oidcdev.ErrLoginReplaced
		}
		return t, err
	}
	e.src, e.flush = src, src.Flush
	return src, nil
}

// shared is the handle every user of one server and account holds.
type shared struct {
	s   *Sources
	key sourceKey
}

// Token returns the access token, renewing it first when needed.
func (h *shared) Token(ctx context.Context) (string, error) {
	src, err := h.s.get(ctx, h.key)
	if err != nil {
		return "", err
	}
	return src.Token(ctx)
}

// Refresh renews the login after the server answered 401.
func (h *shared) Refresh(ctx context.Context) error {
	src, err := h.s.get(ctx, h.key)
	if err != nil {
		return err
	}
	r, ok := src.(client.Refresher)
	if !ok {
		return errors.New("a stored token cannot be refreshed")
	}
	return r.Refresh(ctx)
}

// OpenStore opens the store that machine.json records for a server.
func OpenStore(m machine.Store) (secret.Store, error) {
	switch {
	case m.Kind == "keychain":
		return secret.Keychain()
	case m.Kind == "file" && m.File != "":
		return secret.File(m.File), nil
	}
	return nil, fmt.Errorf("unknown credential store %q", m.Kind)
}

// MachineStores is the Sources.Store that reads machine.json at path. A server
// with no recorded store has no login: secret.ErrNotFound.
func MachineStores(path string) func(server string) (secret.Store, error) {
	return func(server string) (secret.Store, error) {
		f, err := machine.Load(path)
		if err != nil {
			return nil, err
		}
		m, ok := f.Stores[server]
		if !ok {
			return nil, fmt.Errorf("no login for %s: %w", server, secret.ErrNotFound)
		}
		return OpenStore(m)
	}
}

// Record writes into machine.json at path which store holds server's login.
func Record(path, server string, m machine.Store) error {
	return machine.Update(path, func(f *machine.File) error {
		if f.Stores == nil {
			f.Stores = map[string]machine.Store{}
		}
		f.Stores[server] = m
		return nil
	})
}

// MarkerPath is the login marker beside machine.json.
func MarkerPath(machinePath string) string {
	return filepath.Join(filepath.Dir(machinePath), "login-changed")
}

// Touch changes the marker. It holds only the time, never login data.
func Touch(machinePath string) error {
	marker := MarkerPath(machinePath)
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(marker), filepath.Base(marker)+".tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.WriteString(strconv.FormatInt(time.Now().UnixNano(), 10) + "\n")
	if err := errors.Join(werr, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	// A rename replaces a symlink at the marker rather than writing through it.
	if err := os.Rename(tmp.Name(), marker); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}
