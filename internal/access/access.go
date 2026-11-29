// Package access holds the one visibility rule shared by every read endpoint.
package access

import (
	"context"

	"github.com/AindriuB/rig-hq/internal/auth"
)

// TeamLookup returns the sorted teams a subject belongs to.
type TeamLookup func(ctx context.Context, realm int64, subject string) ([]string, error)

// Scope is what a principal's reads cover: every team (All) or Teams.
type Scope struct {
	All   bool
	Teams []string
}

// Resolve turns p into its read scope. rig.admin reads org-wide, and so does
// rig.read together with rig.read:org.
func Resolve(ctx context.Context, l TeamLookup, p auth.Principal) (Scope, error) {
	if p.HasScope(auth.ScopeAdmin) || (p.HasScope(auth.ScopeRead) && p.HasScope(auth.ScopeReadOrg)) {
		return Scope{All: true}, nil
	}
	teams, err := l(ctx, p.RealmID, p.Subject)
	if err != nil {
		return Scope{}, err
	}
	if teams == nil {
		teams = []string{}
	}
	return Scope{Teams: teams}, nil
}

// ResolveCost turns p into its cost scope: every team for rig.admin, the
// caller's teams for rig.cost:read, and ok == false otherwise. No read scope
// grants it.
func ResolveCost(ctx context.Context, l TeamLookup, p auth.Principal) (Scope, bool, error) {
	if p.HasScope(auth.ScopeAdmin) {
		return Scope{All: true}, true, nil
	}
	if !p.HasScope(auth.ScopeCostRead) {
		return Scope{}, false, nil
	}
	teams, err := l(ctx, p.RealmID, p.Subject)
	if err != nil {
		return Scope{}, false, err
	}
	if teams == nil {
		teams = []string{}
	}
	return Scope{Teams: teams}, true, nil
}

// TeamFilter is nil for an org-wide scope, else Teams (non-nil, so a caller in
// no team sees nothing).
func (s Scope) TeamFilter() []string {
	if s.All {
		return nil
	}
	if s.Teams == nil {
		return []string{}
	}
	return s.Teams
}
