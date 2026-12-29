package oidcdev

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A Source with Load set shares its saved login with other processes, which
// renew it in turn: take the renewal lock, read the login again, renew only if
// no one else has, and save before releasing.

// ErrLoginReplaced is what Load returns when the saved login is now another
// kind of credential, or for another issuer or client.
var ErrLoginReplaced = errors.New("oidcdev: the saved login was replaced with another credential")

// ErrRetired means a retired source was asked to renew its login.
var ErrRetired = errors.New("oidcdev: the source was retired")

var errLockHeld = errors.New("oidcdev: another process holds the renewal lock")

// Retire saves unsaved tokens, waiting for a renewal in progress, and once none
// are unsaved stops the source renewing. Unlike Flush, a save that fails keeps
// the renewal lock and the background save.
func (s *Source) Retire(ctx context.Context) (unsaved bool, err error) {
	s.dropped.Store(true)
	if err := s.lock(ctx); err != nil {
		return true, err
	}
	defer s.unlock()
	if s.dirty && !s.holdForSave(ctx) {
		return true, errLockHeld
	}
	if err := s.persistLocked(ctx); err != nil && !errors.Is(err, ErrLoginReplaced) {
		s.startRetry()
		return true, s.hide(err)
	}
	s.failing = false
	s.settle()
	s.retired = true
	return false, nil
}

const (
	defaultRefusedWait = 3 * time.Second
	refusedPoll        = 250 * time.Millisecond
	defaultRetryEvery  = 5 * time.Second
	defaultWarnAfter   = 10 * time.Second

	loadTimeout     = 5 * time.Second
	discoverTimeout = 10 * time.Second
	tokenTimeout    = 10 * time.Second
	saveTimeout     = 5 * time.Second
)

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (t Tokens) valid() bool {
	return t.Access != "" && (t.Expiry.IsZero() || time.Until(t.Expiry) > refreshWindow)
}

func same(a, b Tokens) bool { return a.Access == b.Access && a.Refresh == b.Refresh }

// newer reports a saved login this process has neither read nor written.
func (s *Source) newer(stored Tokens) bool { return !same(stored, s.base) }

func (s *Source) adopt(t Tokens) {
	s.t, s.base, s.dirty = t, t, false
	s.gen.Add(1)
}

func (s *Source) load(ctx context.Context) (Tokens, error) {
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()
	return s.Load(ctx)
}

func (s *Source) warn(msg string, args ...any) {
	if s.Log != nil {
		s.Log.Warn(msg, args...)
	}
}

// renewLocked replaces the token in memory, taking turns when the login is shared.
func (s *Source) renewLocked(ctx context.Context) error {
	if s.retired {
		return ErrRetired
	}
	if s.Load == nil {
		return s.refreshLocked(ctx)
	}
	if s.release == nil {
		if err := s.acquire(ctx); err != nil {
			return err
		}
	}
	// An unsaved login keeps the lock: the stored refresh token is spent.
	defer func() {
		if !s.dirty {
			s.settle()
		}
	}()
	stored, err := s.load(ctx)
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("oidcdev: read saved login: %w", ctx.Err())
	case errors.Is(err, ErrLoginReplaced):
		return err
	case err != nil && s.dropped.Load():
		return fmt.Errorf("oidcdev: read saved login: %w", err)
	case err == nil && s.newer(stored):
		s.adopt(stored)
		if s.t.valid() {
			return nil
		}
	}
	err = s.refreshLocked(ctx)
	if !errors.Is(err, ErrRefreshRejected) {
		return err
	}
	if stored, err = s.awaitNewer(ctx); err != nil {
		return err
	}
	s.adopt(stored)
	if s.t.valid() {
		return nil
	}
	return s.refreshLocked(ctx)
}

// awaitNewer reads the store until another login appears, for a relay that
// takes no lock and saves only after the issuer has answered.
func (s *Source) awaitNewer(ctx context.Context) (Tokens, error) {
	deadline := time.Now().Add(or(s.RefusedWait, defaultRefusedWait))
	for {
		stored, err := s.load(ctx)
		switch {
		case ctx.Err() != nil:
			return Tokens{}, fmt.Errorf("oidcdev: read saved login: %w", ctx.Err())
		case errors.Is(err, ErrLoginReplaced):
			return Tokens{}, err
		case err == nil && s.newer(stored):
			return stored, nil
		case !time.Now().Before(deadline):
			return Tokens{}, ErrRefreshRejected
		}
		select {
		case <-ctx.Done():
		case <-time.After(refusedPoll):
		}
	}
}

// acquire takes the renewal lock. A lock that cannot be taken for another
// reason than a context ending is done without.
func (s *Source) acquire(ctx context.Context) error {
	if s.RenewLock == nil {
		return nil
	}
	limited := ctx
	if s.LockWait > 0 {
		var cancel context.CancelFunc
		limited, cancel = context.WithTimeout(ctx, s.LockWait)
		defer cancel()
	}
	first, cancel := context.WithTimeout(limited, or(s.WarnAfter, defaultWarnAfter))
	release, err := s.RenewLock(first)
	long := err != nil && errors.Is(first.Err(), context.DeadlineExceeded)
	cancel()
	if long && limited.Err() == nil {
		s.warn("waiting for another process to renew the login")
		release, err = s.RenewLock(limited)
	}
	switch {
	case err == nil:
		s.release = release
	case ctx.Err() != nil:
		return fmt.Errorf("oidcdev: waiting for another process to renew the login: %w", ctx.Err())
	case limited.Err() != nil:
		return fmt.Errorf("oidcdev: gave up after %s waiting for another process to renew the login: %w", s.LockWait, limited.Err())
	case !s.unlockable:
		s.unlockable = true
		s.warn("cannot take the renewal lock; renewing without it", "err", err)
	}
	return nil
}

// holdForSave reports whether unsaved tokens may be saved now: not while
// another process holds the lock, as after a Flush that failed.
func (s *Source) holdForSave(ctx context.Context) bool {
	if s.Load == nil || s.RenewLock == nil || s.release != nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	release, err := s.RenewLock(ctx)
	if err == nil {
		s.release = release
		return true
	}
	return ctx.Err() == nil
}

// settle ends the background save and releases the renewal lock.
func (s *Source) settle() {
	if s.stopRetry != nil {
		close(s.stopRetry)
		s.stopRetry = nil
	}
	if s.release != nil {
		s.release()
		s.release = nil
	}
}

// startRetry saves in the background, so a holder with nothing to send does
// not keep the others waiting.
func (s *Source) startRetry() {
	if s.Load == nil || s.stopRetry != nil {
		return
	}
	stop := make(chan struct{})
	s.stopRetry = stop
	every := or(s.RetryEvery, defaultRetryEvery)
	go func() {
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			select {
			case <-stop:
				return
			case s.sem <- struct{}{}:
			}
			if s.stopRetry == stop {
				_ = s.saveLocked(context.Background())
			}
			s.unlock()
		}
	}()
}

// hidden is an error whose message had a token in it.
type hidden struct {
	msg string
	err error
}

func (h *hidden) Error() string { return h.msg }
func (h *hidden) Unwrap() error { return h.err }

// hide removes the tokens from err's message, which an issuer or a transport
// may repeat. Strings under 8 bytes are not real tokens.
func (s *Source) hide(err error) error {
	msg := err.Error()
	for _, t := range []string{s.t.Access, s.t.Refresh, s.base.Access, s.base.Refresh} {
		if len(t) >= 8 {
			msg = strings.ReplaceAll(msg, t, "[redacted]")
		}
	}
	if msg == err.Error() {
		return err
	}
	return &hidden{msg: msg, err: err}
}
