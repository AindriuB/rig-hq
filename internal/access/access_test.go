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
