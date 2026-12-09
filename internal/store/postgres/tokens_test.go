package postgres_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func relayTok(id string, now time.Time) postgres.Token {
	t := tok(id, "h-"+id, now)
	t.Name, t.RepoKey, t.ParentTokenID = "relay:r1", "github.com/x/y", "par"
	return t
}

func mintParent(t *testing.T, s *postgres.Store, now time.Time) {
	t.Helper()
	if err := s.CreateToken(ctx, tok("par", "h-par", now)); err != nil {
		t.Fatal(err)
	}
}

func rawCount(t *testing.T, dsn, q string, args ...any) int {
	t.Helper()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var n int
	if err := c.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTokenMigrationSchema(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]int{
		`select count(*) from information_schema.columns where table_name='tokens' and column_name in ('repo_key','parent_token_id') and is_nullable='YES'`:                                                                                                 2,
		`select count(*) from information_schema.columns where table_name='tokens' and column_name='expires_at' and is_nullable='NO'`:                                                                                                                       1,
		`select count(*) from pg_indexes where indexname='tokens_parent_idx' and indexdef like '%(parent_token_id)'`:                                                                                                                                        1,
		`select count(*) from pg_indexes where indexname='tokens_relay_live_idx' and indexdef = 'CREATE UNIQUE INDEX tokens_relay_live_idx ON public.tokens USING btree (realm_id, subject, name) WHERE ((revoked_at IS NULL) AND (repo_key IS NOT NULL))'`: 1,
		`select count(*) from information_schema.columns where table_name='invites'`:                                                                                                                                                                        11,
		`select count(*) from pg_indexes where tablename='invites' and indexdef like '%UNIQUE%code_hash%'`:                                                                                                                                                  1,
		`select count(*) from pg_constraint where conrelid='tokens'::regclass and contype='f' and confrelid='tokens'::regclass`:                                                                                                                             1,
	} {
		if got := rawCount(t, dsn, q); got != want {
			t.Errorf("%s: got %d want %d", q, got, want)
		}
	}
}

func TestTokenRevokeCascadesToChildren(t *testing.T) {
	s := pgtest.New(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.CreateToken(ctx, tok("p", "hp", now)); err != nil {
		t.Fatal(err)
	}
	early := now.Add(-time.Hour)
	for _, id := range []string{"c1", "c2", "c3"} {
		c := tok(id, "h"+id, now)
		c.ParentTokenID, c.RepoKey, c.Name = "p", "r", "relay:"+id
		if id == "c3" {
			c.RevokedAt = &early
		}
		if err := s.CreateToken(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RevokeToken(ctx, 1, "p", now); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]time.Time{"p": now, "c1": now, "c2": now, "c3": early} {
		got, err := s.TokenByHash(ctx, "h"+id)
		if err != nil || got.RevokedAt == nil || !got.RevokedAt.Equal(want) {
			t.Errorf("%s: %+v %v", id, got, err)
		}
	}
	// Revoking a child leaves the parent alone.
	if err := s.CreateToken(ctx, tok("p2", "hp2", now)); err != nil {
		t.Fatal(err)
	}
	c := tok("k", "hk", now)
	c.ParentTokenID = "p2"
	if err := s.CreateToken(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeToken(ctx, 1, "k", now); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.TokenByHash(ctx, "hp2"); got.RevokedAt != nil {
		t.Fatalf("parent revoked: %+v", got)
	}
}

func TestTokenMintRelayReplaces(t *testing.T) {
	s := pgtest.New(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	mintParent(t, s, now)
	for _, id := range []string{"a", "b"} {
		if err := s.MintRelayToken(ctx, 1, relayTok(id, now)); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := s.TokenByHash(ctx, "h-a")
	b, _ := s.TokenByHash(ctx, "h-b")
	if a.RevokedAt == nil || b.RevokedAt != nil {
		t.Fatalf("a=%+v b=%+v", a, b)
	}
}

func TestTokenMintRelayConcurrent(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	mintParent(t, s, now)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.MintRelayToken(ctx, 1, relayTok(fmt.Sprint("m", i), now))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("mint: %v", err)
		}
	}
	if n := rawCount(t, dsn, `select count(*) from tokens where revoked_at is null and parent_token_id is not null`); n != 1 {
		t.Fatalf("%d live tokens", n)
	}
}

// Distinct parents bypass the parent row lock, so only the advisory lock
// keeps the live-index from raising 23505.
func TestTokenMintRelayConcurrentDistinctParents(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		p := fmt.Sprint("p", i)
		if err := s.CreateToken(ctx, tok(p, "h-"+p, now)); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := relayTok(fmt.Sprint("m", i), now)
			r.ParentTokenID = p
			errs <- s.MintRelayToken(ctx, 1, r)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("mint: %v", err)
		}
	}
	if n := rawCount(t, dsn, `select count(*) from tokens where revoked_at is null and repo_key is not null`); n != 1 {
		t.Fatalf("%d live relay tokens", n)
	}
}

func TestRelayTokenLookup(t *testing.T) {
	s := pgtest.New(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	mintParent(t, s, now)
	if err := s.MintRelayToken(ctx, 1, relayTok("r", now)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateToken(ctx, tok("plain", "hplain", now)); err != nil {
		t.Fatal(err)
	}
	got, err := s.RelayToken(ctx, 1, "r")
	if err != nil || got.RepoKey != "github.com/x/y" || got.Name != "relay:r1" {
		t.Fatalf("%+v %v", got, err)
	}
	for _, id := range []string{"plain", "nope"} {
		if _, err := s.RelayToken(ctx, 1, id); !errors.Is(err, postgres.ErrNotFound) {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestTokenMintRelayParentGuards(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	mintParent(t, s, now)
	if err := s.MintRelayToken(ctx, 1, relayTok("live", now)); err != nil {
		t.Fatal(err)
	}
	noParent := relayTok("np", now)
	noParent.ParentTokenID = ""
	if err := s.MintRelayToken(ctx, 1, noParent); err == nil {
		t.Fatal("empty parent accepted")
	}
	// Expired parent: mint after its expires_at.
	if err := s.MintRelayToken(ctx, 1, relayTok("late", now.Add(2*time.Hour))); !errors.Is(err, postgres.ErrParentRevoked) {
		t.Fatalf("expired parent: %v", err)
	}
	if err := s.RevokeToken(ctx, 1, "par", now); err != nil {
		t.Fatal(err)
	}
	if err := s.MintRelayToken(ctx, 1, relayTok("after", now)); !errors.Is(err, postgres.ErrParentRevoked) {
		t.Fatalf("revoked parent: %v", err)
	}
	if n := rawCount(t, dsn, `select count(*) from tokens where id in ('np','late','after')`); n != 0 {
		t.Fatalf("%d rows inserted", n)
	}
}

func TestTokenMintRelayExpiredParentRevokesNothing(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	mintParent(t, s, now)
	if err := s.MintRelayToken(ctx, 1, relayTok("live", now)); err != nil {
		t.Fatal(err)
	}
	if err := s.MintRelayToken(ctx, 1, relayTok("late", now.Add(2*time.Hour))); !errors.Is(err, postgres.ErrParentRevoked) {
		t.Fatalf("got %v", err)
	}
	if n := rawCount(t, dsn, `select count(*) from tokens where id='live' and revoked_at is null`); n != 1 {
		t.Fatal("existing token was revoked")
	}
}

func TestTokenMintRelayRevokeRace(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	for i := range 20 {
		pid := fmt.Sprint("par", i)
		p := tok(pid, "h-"+pid, now)
		if err := s.CreateToken(ctx, p); err != nil {
			t.Fatal(err)
		}
		m := relayTok(fmt.Sprint("m", i), now)
		m.ParentTokenID = pid
		var wg sync.WaitGroup
		var mintErr, revErr error
		wg.Add(2)
		go func() { defer wg.Done(); mintErr = s.MintRelayToken(ctx, 1, m) }()
		go func() { defer wg.Done(); revErr = s.RevokeToken(ctx, 1, pid, now) }()
		wg.Wait()
		if revErr != nil || (mintErr != nil && !errors.Is(mintErr, postgres.ErrParentRevoked)) {
			t.Fatalf("round %d: mint %v revoke %v", i, mintErr, revErr)
		}
		if n := rawCount(t, dsn, `select count(*) from tokens c join tokens p on c.parent_token_id=p.id
			where p.id=$1 and p.revoked_at is not null and c.revoked_at is null`, pid); n != 0 {
			t.Fatalf("round %d: live child under revoked parent", i)
		}
	}
}
