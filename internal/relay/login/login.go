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
	"sync/atomic"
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
	// Repo is the key a service token is for; "" in an entry that does not say.
	Repo string `json:"repo,omitempty"`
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
		src := oidcSource(st, account, cred, o, func() (secret.Store, error) { return st, nil })
		return src, src.Flush, nil
	}
	return nil, nil, ErrUnknownKind
}

// oidcSource renews under st's renewal lock and reads and saves the login in
// the store that current returns.
func oidcSource(st secret.Store, account string, cred Credential, o Options, current func() (secret.Store, error)) *oidcdev.Source {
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
			to, err := current()
			if err != nil {
				return err
			}
			return to.Set(ctx, account, string(b))
		})
	src.Load = func(ctx context.Context) (oidcdev.Tokens, error) {
		from, err := current()
		if err != nil {
			return oidcdev.Tokens{}, err
		}
		c, err := Read(ctx, from, account)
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

// entry holds the source of one key.
type entry struct {
	// making is a one-slot lock, held while the source is made.
	making chan struct{}
	cur    atomic.Pointer[source]
}

type source struct {
	tokens client.TokenSource
	oidc   *oidcdev.Source // nil for a stored token
	// dropped makes the source read through a freshly opened store.
	dropped atomic.Bool
	// try is a one-slot lock, held by the caller that tries the store after a
	// Drop.
	try chan struct{}
}

// lock takes a one-slot lock, or gives up when ctx ends first. A free one is
// taken even if ctx has ended.
func lock(ctx context.Context, slot chan struct{}) error {
	select {
	case slot <- struct{}{}:
		return nil
	default:
	}
	select {
	case slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// forget lets go of old, unless a newer source has taken its place.
func (e *entry) forget(old *source) { e.cur.CompareAndSwap(old, nil) }

// Source returns the shared source of server and account. It reads nothing
// until a token is asked for, and it stays usable after a Drop.
func (s *Sources) Source(server, account string) client.TokenSource {
	return &shared{s: s, key: sourceKey{server, account}}
}

// Drop forgets the source once it holds nothing unsaved, so that the next use
// reads the store again. A renewal that cannot be saved is kept and returned
// as an error; it gives way to another login in the recorded store, or none.
func (s *Sources) Drop(ctx context.Context, server, account string) error {
	s.mu.Lock()
	e := s.m[sourceKey{server, account}]
	s.mu.Unlock()
	if e == nil {
		return nil
	}
	// A source being made may hold the old login: wait for it.
	if err := lock(ctx, e.making); err != nil {
		return err
	}
	cur := e.cur.Load()
	<-e.making
	if cur == nil {
		return nil
	}
	// Set first, so that a renewal in progress sees it.
	cur.dropped.Store(true)
	if cur.oidc != nil {
		if err := lock(ctx, cur.try); err != nil {
			return err
		}
		unsaved, err := cur.oidc.Retire(ctx)
		<-cur.try
		if unsaved {
			return err
		}
	}
	e.forget(cur)
	return nil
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
		if cur := e.cur.Load(); cur != nil && cur.oidc != nil {
			errs = append(errs, cur.oidc.Flush(ctx))
		}
	}
	return errors.Join(errs...)
}

// get returns the source of key, reading the store if there is none or the
// dropped one has nothing left to save.
//
// A dropped source with an unsaved renewal, by what the store then says:
// unreadable, the held login is used while valid and never renewed or written;
// no login or another kind, it is discarded; newer, that one is adopted;
// unchanged, it is saved, or kept and renewed as before. One caller at a time
// tries the store. With held set, the others get the held login while it is
// valid; otherwise they wait. A source not dropped is unaffected.
func (s *Sources) get(ctx context.Context, key sourceKey, held bool) (client.TokenSource, error) {
	s.mu.Lock()
	e := s.m[key]
	if e == nil {
		if s.m == nil {
			s.m = map[sourceKey]*entry{}
		}
		e = &entry{making: make(chan struct{}, 1)}
		s.m[key] = e
	}
	s.mu.Unlock()

	for {
		cur, err := s.make(ctx, e, key)
		if err != nil {
			return nil, err
		}
		if !cur.dropped.Load() {
			return cur.tokens, nil
		}
		if cur.oidc != nil {
			select {
			case cur.try <- struct{}{}:
			default:
				if held {
					if tok, ok := cur.oidc.Held(); ok {
						return Static(tok), nil
					}
				}
				if err := lock(ctx, cur.try); err != nil {
					return nil, err
				}
			}
			unsaved, _ := cur.oidc.Retire(ctx)
			<-cur.try
			if unsaved {
				return cur.tokens, nil
			}
		}
		e.forget(cur)
	}
}

// make returns e's source, reading the store if there is none. A failure is
// not kept.
func (s *Sources) make(ctx context.Context, e *entry, key sourceKey) (*source, error) {
	if cur := e.cur.Load(); cur != nil {
		return cur, nil
	}
	if err := lock(ctx, e.making); err != nil {
		return nil, err
	}
	defer func() { <-e.making }()
	if cur := e.cur.Load(); cur != nil {
		return cur, nil
	}
	st, err := s.Store(key.server)
	if err != nil {
		return nil, err
	}
	cred, err := Read(ctx, st, key.account)
	if err != nil {
		return nil, err
	}
	cur := &source{try: make(chan struct{}, 1)}
	if cred.Kind != "oidc" {
		cur.tokens, _, err = TokenSource(st, key.account, cred, s.Options)
		if err != nil {
			return nil, err
		}
		e.cur.Store(cur)
		return cur, nil
	}
	src := oidcSource(st, key.account, cred, s.Options, func() (secret.Store, error) {
		if cur.dropped.Load() {
			return s.Store(key.server)
		}
		return st, nil
	})
	// A login that was removed is neither renewed nor written back.
	load := src.Load
	src.Load = func(ctx context.Context) (oidcdev.Tokens, error) {
		t, err := load(ctx)
		if errors.Is(err, secret.ErrNotFound) {
			err = oidcdev.ErrLoginReplaced
		}
		return t, err
	}
	cur.tokens, cur.oidc = src, src
	e.cur.Store(cur)
	return cur, nil
}

// withSource runs use on the source of key, and again on a new one if a Drop
// retired it in between.
func (s *Sources) withSource(ctx context.Context, key sourceKey, held bool, use func(client.TokenSource) error) error {
	for {
		src, err := s.get(ctx, key, held)
		if err != nil {
			return err
		}
		if err = use(src); !errors.Is(err, oidcdev.ErrRetired) || ctx.Err() != nil {
			return err
		}
	}
}

// shared is the handle every user of one server and account holds.
type shared struct {
	s   *Sources
	key sourceKey
	// last is the token last handed out, the one a 401 refused.
	last atomic.Pointer[string]
}

// Token returns the access token, renewing it first when needed.
func (h *shared) Token(ctx context.Context) (tok string, err error) {
	err = h.s.withSource(ctx, h.key, true, func(src client.TokenSource) error {
		tok, err = src.Token(ctx)
		return err
	})
	if err == nil {
		h.last.Store(&tok)
	}
	return tok, err
}

// Refresh renews the login after the server answered 401.
func (h *shared) Refresh(ctx context.Context) error {
	var refused string
	if last := h.last.Load(); last != nil {
		refused = *last
	}
	return h.s.withSource(ctx, h.key, false, func(src client.TokenSource) error { return refresh(ctx, src, refused) })
}

// refresh renews src, unless it has moved on from the refused token. A retired one needs no renewal: the next use reads the
// store.
func refresh(ctx context.Context, src client.TokenSource, refused string) error {
	r, ok := src.(interface {
		RefreshRefused(context.Context, string) error
	})
	if !ok {
		return errors.New("a stored token cannot be refreshed")
	}
	if err := r.RefreshRefused(ctx, refused); !errors.Is(err, oidcdev.ErrRetired) {
		return err
	}
	return nil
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
