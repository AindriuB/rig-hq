package postgres_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func inviteStore(t *testing.T) (*postgres.Store, string) {
	t.Helper()
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	return s, dsn
}

func inv(id, hash string, now time.Time) postgres.Invite {
	return postgres.Invite{ID: id, RealmID: 1, Team: "a", Subject: "bob", CodeHash: hash,
		CreatedBy: "admin", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
}

func TestInviteCreateListRevoke(t *testing.T) {
	s, _ := inviteStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	bad := inv("x", "hx", now)
	bad.Team = "nope"
	if err := s.CreateInvite(ctx, bad); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unknown team: %v", err)
	}
	for i, id := range []string{"i1", "i2"} {
		if err := s.CreateInvite(ctx, inv(id, "h"+id, now.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.ListInvites(ctx, 1)
	if err != nil || len(list) != 2 || list[0].ID != "i1" || list[1].ID != "i2" {
		t.Fatalf("%+v %v", list, err)
	}
	if err := s.RevokeInvite(ctx, 1, "i1", now); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeInvite(ctx, 1, "i1", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeInvite(ctx, 1, "zz", now); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	list, _ = s.ListInvites(ctx, 1)
	if list[0].RevokedAt == nil || !list[0].RevokedAt.Equal(now) {
		t.Fatalf("%+v", list[0])
	}
}

func TestInviteRedeem(t *testing.T) {
	s, dsn := inviteStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.CreateInvite(ctx, inv("i1", "h1", now)); err != nil {
		t.Fatal(err)
	}
	dev := tok("d1", "hd1", now)
	dev.Subject, dev.RealmID = "ignored", 99
	got, err := s.RedeemInvite(ctx, "h1", now, dev)
	if err != nil {
		t.Fatal(err)
	}
	if got.UsedAt == nil || got.UsedTokenID == nil || *got.UsedTokenID != "d1" {
		t.Fatalf("%+v", got)
	}
	if n := rawCount(t, dsn, `select count(*) from team_members where realm_id=1 and team='a' and subject='bob'`); n != 1 {
		t.Fatalf("members %d", n)
	}
	if n := rawCount(t, dsn, `select count(*) from tokens where id='d1' and realm_id=1 and subject='bob'`); n != 1 {
		t.Fatalf("token %d", n)
	}
	if n := rawCount(t, dsn, `select count(*) from tokens where id='d1' and name='invite:i1'`); n != 1 {
		t.Fatalf("token name: %d", n)
	}
	if n := rawCount(t, dsn, `select count(*) from invites where id='i1' and used_at is not null and used_token_id='d1'`); n != 1 {
		t.Fatalf("invite %d", n)
	}
}

func TestInviteRedeemErrors(t *testing.T) {
	s, dsn := inviteStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, id := range []string{"used", "exp", "rev", "both", "ok"} {
		if err := s.CreateInvite(ctx, inv(id, "h-"+id, now)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RedeemInvite(ctx, "h-used", now, tok("u0", "hu0", now)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RedeemInvite(ctx, "h-both", now, tok("u1", "hu1", now)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"rev", "both"} {
		if err := s.RevokeInvite(ctx, 1, id, now); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		hash string
		at   time.Time
		want error
	}{
		{"h-used", now, postgres.ErrInviteUsed},
		{"h-exp", now.Add(2 * time.Hour), postgres.ErrInviteExpired},
		{"h-rev", now, postgres.ErrInviteRevoked},
		{"h-both", now, postgres.ErrInviteRevoked}, // used then revoked: revoked wins
		{"h-none", now, postgres.ErrInviteNotFound},
	}
	for i, c := range cases {
		_, err := s.RedeemInvite(ctx, c.hash, c.at, tok(fmt.Sprint("x", i), fmt.Sprint("hx", i), now))
		if !errors.Is(err, c.want) {
			t.Errorf("%s: got %v want %v", c.hash, err, c.want)
		}
	}
	if n := rawCount(t, dsn, `select count(*) from tokens`); n != 2 {
		t.Fatalf("%d tokens, want only the two successful redeems'", n)
	}
}

func TestInviteRedeemConcurrent(t *testing.T) {
	s, dsn := inviteStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.CreateInvite(ctx, inv("i1", "h1", now)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.RedeemInvite(ctx, "h1", now, tok(fmt.Sprint("d", i), fmt.Sprint("hd", i), now))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	ok := 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, postgres.ErrInviteUsed):
			t.Errorf("unexpected %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d successes", ok)
	}
	if n := rawCount(t, dsn, `select count(*) from tokens`); n != 1 {
		t.Fatalf("%d tokens", n)
	}
}
