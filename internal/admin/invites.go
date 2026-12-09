package admin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/auth/builtin"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// DefaultInviteTTL is the invite lifetime when --expires is not given.
const DefaultInviteTTL = 72 * time.Hour

// InviteStore is the part of the Postgres store that invite management needs.
type InviteStore interface {
	CreateInvite(ctx context.Context, i postgres.Invite) error
	ListInvites(ctx context.Context, realm int64) ([]postgres.Invite, error)
	RevokeInvite(ctx context.Context, realm int64, id string, at time.Time) error
}

// ParseInviteTTL parses a Go duration or <n>d; empty is DefaultInviteTTL. The
// result must be positive and at most builtin.MaxTTL.
func ParseInviteTTL(s string) (time.Duration, error) {
	if s == "" {
		return DefaultInviteTTL, nil
	}
	var d time.Duration
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseInt(days, 10, 64)
		if err != nil || n <= 0 || n > int64(builtin.MaxTTL/(24*time.Hour)) {
			return 0, fmt.Errorf("invalid expiry %q: must be positive and at most %s", s, builtin.MaxTTL)
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil || d <= 0 || d > builtin.MaxTTL {
			return 0, fmt.Errorf("invalid expiry %q: must be positive and at most %s", s, builtin.MaxTTL)
		}
	}
	return d, nil
}

// CreatedInvite is the result of CreateInvite. Code is shown once and not stored.
type CreatedInvite struct {
	ID, Code  string
	ExpiresAt time.Time
}

// CreateInvite stores an invite for subject on team. An unknown team is an error.
func CreateInvite(ctx context.Context, s InviteStore, now time.Time, team, subject, createdBy string, ttl time.Duration) (CreatedInvite, error) {
	if team == "" || subject == "" {
		return CreatedInvite{}, errors.New("team and subject are required")
	}
	if err := ValidSubject(subject); err != nil {
		return CreatedInvite{}, err
	}
	if createdBy == "" {
		createdBy = "admin"
	}
	code, hash, err := builtin.NewInviteCode()
	if err != nil {
		return CreatedInvite{}, err
	}
	id, exp := builtin.NewID(), now.Add(ttl)
	err = s.CreateInvite(ctx, postgres.Invite{
		ID: id, RealmID: auth.DefaultRealmID, Team: team, Subject: subject, CodeHash: hash,
		CreatedBy: createdBy, CreatedAt: now, ExpiresAt: exp,
	})
	if errors.Is(err, postgres.ErrNotFound) {
		return CreatedInvite{}, fmt.Errorf("unknown team %s", team)
	}
	if err != nil {
		return CreatedInvite{}, err
	}
	return CreatedInvite{ID: id, Code: code, ExpiresAt: exp}, nil
}

// InviteRow is one listed invite. It carries no code or hash.
type InviteRow struct {
	ID, Team, Subject, CreatedBy string
	CreatedAt, ExpiresAt         time.Time
	Status, UsedTokenID          string
}

// InviteStatus is revoked, used, expired or pending as of now.
func InviteStatus(i postgres.Invite, now time.Time) string {
	switch {
	case i.RevokedAt != nil:
		return "revoked"
	case i.UsedAt != nil:
		return "used"
	case !now.Before(i.ExpiresAt):
		return "expired"
	}
	return "pending"
}

// ListInvites returns the default realm's invites with their status.
func ListInvites(ctx context.Context, s InviteStore, now time.Time) ([]InviteRow, error) {
	is, err := s.ListInvites(ctx, auth.DefaultRealmID)
	if err != nil {
		return nil, err
	}
	rows := make([]InviteRow, 0, len(is))
	for _, i := range is {
		r := InviteRow{ID: i.ID, Team: i.Team, Subject: i.Subject, CreatedBy: i.CreatedBy,
			CreatedAt: i.CreatedAt, ExpiresAt: i.ExpiresAt, Status: InviteStatus(i, now), UsedTokenID: "-"}
		if i.UsedTokenID != nil && *i.UsedTokenID != "" {
			r.UsedTokenID = *i.UsedTokenID
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// RevokeInvite revokes the invite with id; an unknown id is an error.
func RevokeInvite(ctx context.Context, s InviteStore, now time.Time, id string) error {
	err := s.RevokeInvite(ctx, auth.DefaultRealmID, id, now)
	if errors.Is(err, postgres.ErrNotFound) {
		return fmt.Errorf("unknown invite id: %s", id)
	}
	return err
}
