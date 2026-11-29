package access

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/AindriuB/rig-hq/internal/auth"
)

func TestResolve(t *testing.T) {
	ctx := context.Background()
	look := func(teams []string, err error) TeamLookup {
		return func(_ context.Context, realm int64, subject string) ([]string, error) {
			if realm != 1 || subject != "ann" {
				t.Errorf("lookup %d %q", realm, subject)
			}
			return teams, err
		}
	}
	p := func(scope string) auth.Principal {
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{scope}}
	}
	t.Run("admin", func(t *testing.T) {
		s, err := Resolve(ctx, look(nil, errors.New("must not be called")), p(auth.ScopeAdmin))
		if err != nil || !s.All || s.TeamFilter() != nil {
			t.Fatalf("%+v %v", s, err)
		}
	})
	t.Run("read with teams", func(t *testing.T) {
		s, err := Resolve(ctx, look([]string{"a", "b"}, nil), p(auth.ScopeRead))
		if err != nil || s.All || !reflect.DeepEqual(s.TeamFilter(), []string{"a", "b"}) {
			t.Fatalf("%+v %v", s, err)
		}
	})
	t.Run("no team", func(t *testing.T) {
		s, err := Resolve(ctx, look(nil, nil), p(auth.ScopeRead))
		f := s.TeamFilter()
		if err != nil || s.All || f == nil || len(f) != 0 {
			t.Fatalf("%+v %v", s, err)
		}
	})
	t.Run("lookup error", func(t *testing.T) {
		boom := errors.New("boom")
		if _, err := Resolve(ctx, look(nil, boom), p(auth.ScopeRead)); !errors.Is(err, boom) {
			t.Fatal(err)
		}
	})
}

func TestResolveOrgAndCost(t *testing.T) {
	ctx := context.Background()
	look := func(_ context.Context, _ int64, _ string) ([]string, error) { return []string{"a"}, nil }
	p := func(scopes ...string) auth.Principal {
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: scopes}
	}
	for _, sc := range [][]string{{auth.ScopeRead, auth.ScopeReadOrg}, {auth.ScopeAdmin}} {
		if s, err := Resolve(ctx, look, p(sc...)); err != nil || !s.All {
			t.Errorf("%v: %+v %v", sc, s, err)
		}
	}
	if s, err := Resolve(ctx, look, p(auth.ScopeRead, auth.ScopeCostRead)); err != nil || s.All || !reflect.DeepEqual(s.Teams, []string{"a"}) {
		t.Errorf("cost: %+v %v", s, err)
	}
	// OIDC-mode principal: no TokenID, scopes from the token.
	oidc := auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeReadOrg}}
	if s, err := Resolve(ctx, look, oidc); err != nil || !s.All {
		t.Errorf("oidc: %+v %v", s, err)
	}
	for _, sc := range [][]string{{auth.ScopeRead}, {auth.ScopeRead, auth.ScopeReadOrg}, {auth.ScopeReadOrg}} {
		if _, ok, err := ResolveCost(ctx, look, p(sc...)); ok || err != nil {
			t.Errorf("%v: ok=%v err=%v", sc, ok, err)
		}
	}
	if s, ok, err := ResolveCost(ctx, look, p(auth.ScopeCostRead)); !ok || err != nil || s.All || !reflect.DeepEqual(s.Teams, []string{"a"}) {
		t.Errorf("cost: %+v %v %v", s, ok, err)
	}
	if s, ok, err := ResolveCost(ctx, look, p(auth.ScopeAdmin)); !ok || err != nil || !s.All {
		t.Errorf("admin: %+v %v %v", s, ok, err)
	}
}
