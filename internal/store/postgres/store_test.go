package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

var ctx = context.Background()

func ev(id string, seq int) eventlog.Event {
	return eventlog.Event{V: 1, ID: id, Seq: seq, Time: time.Date(2026, 11, 28, 10, 0, 0, 123456789, time.UTC),
		Actor: "a", Kind: eventlog.KindNote, Data: json.RawMessage(`{"text":"hi"}`)}
}

func rec(e eventlog.Event) postgres.EventRecord {
	return postgres.EventRecord{RepoKey: "r", TaskID: "t1", CloneID: "c", Developer: "d", Event: e}
}

func TestRoundTripKeepsNanosCauseOnce(t *testing.T) {
	s := pgtest.New(t)
	e := ev("01A", 1)
	e.Cause = &eventlog.Cause{Event: "01X", Hook: "h", Depth: 2}
	e.Once = "k1"
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{rec(e)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.TaskEvents(ctx, 1, "r", "t1")
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
	a, _ := json.Marshal(e)
	b, _ := json.Marshal(got[0])
	if string(a) != string(b) {
		t.Fatalf("round trip differs:\n%s\n%s", a, b)
	}
	if !strings.Contains(string(b), "10:00:00.123456789Z") {
		t.Fatalf("nanoseconds lost: %s", b)
	}
}

func TestAppendTwice(t *testing.T) {
	s := pgtest.New(t)
	recs := []postgres.EventRecord{rec(ev("01A", 1)), rec(ev("01B", 2))}
	if n, d, err := s.AppendEvents(ctx, 1, recs); err != nil || n != 2 || d != 0 {
		t.Fatalf("first: %d %d %v", n, d, err)
	}
	if n, d, err := s.AppendEvents(ctx, 1, recs); err != nil || n != 0 || d != 2 {
		t.Fatalf("second: %d %d %v", n, d, err)
	}
}

func TestAppendRepeatInBatch(t *testing.T) {
	s := pgtest.New(t)
	recs := []postgres.EventRecord{rec(ev("01A", 1)), rec(ev("01A", 1))}
	if n, d, err := s.AppendEvents(ctx, 1, recs); err != nil || n != 1 || d != 1 {
		t.Fatalf("got %d %d %v", n, d, err)
	}
}

func TestAppendEmptyIDWritesNothing(t *testing.T) {
	s := pgtest.New(t)
	recs := []postgres.EventRecord{rec(ev("01A", 1)), rec(ev("", 2))}
	if _, _, err := s.AppendEvents(ctx, 1, recs); err == nil {
		t.Fatal("want error")
	}
	got, _ := s.TaskEvents(ctx, 1, "r", "t1")
	if len(got) != 0 {
		t.Fatalf("wrote %d events", len(got))
	}
}

func TestTaskEventsOrderAndScope(t *testing.T) {
	s := pgtest.New(t)
	other := rec(ev("01Z", 1))
	other.TaskID = "t2"
	recs := []postgres.EventRecord{rec(ev("01C", 2)), rec(ev("01B", 2)), rec(ev("01A", 1)), other}
	if _, _, err := s.AppendEvents(ctx, 1, recs); err != nil {
		t.Fatal(err)
	}
	got, err := s.TaskEvents(ctx, 1, "r", "t1")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	if strings.Join(ids, ",") != "01A,01B,01C" {
		t.Fatalf("order %v", ids)
	}
}

func TestUnknownRealmRejected(t *testing.T) {
	s := pgtest.New(t)
	if n, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{rec(ev("01A", 1))}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	// An unknown realm violates the foreign key.
	if _, _, err := s.AppendEvents(ctx, 99, []postgres.EventRecord{rec(ev("01A", 1))}); err == nil {
		t.Fatal("want foreign key error for unknown realm")
	}
}

func TestRawStoredVerbatim(t *testing.T) {
	s := pgtest.New(t)
	r := rec(ev("01A", 1))
	r.Raw = json.RawMessage(`{"v":1,"id":"01A","seq":1,"time":"2026-11-28T10:00:00.123456789Z","actor":"a","kind":"note","data":{"text":"hi"}, "x":1}`)
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{r}); err != nil {
		t.Fatal(err)
	}
	got, err := s.TaskEvents(ctx, 1, "r", "t1")
	if err != nil || len(got) != 1 || got[0].ID != "01A" {
		t.Fatalf("%v %v", got, err)
	}
}

func TestNulPayload(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	e := ev("01A", 1)
	e.Data = json.RawMessage(`{"text":"a\u0000b"}`)
	if n, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{rec(e)}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	got, err := s.TaskEvents(ctx, 1, "r", "t1")
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %v", got, err)
	}
	if string(got[0].Data) != string(e.Data) {
		t.Fatalf("data %s", got[0].Data)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var isNull bool
	if err := c.QueryRow(ctx, `select data is null from events where id='01A'`).Scan(&isNull); err != nil || !isNull {
		t.Fatalf("data null=%v err=%v", isNull, err)
	}
	// A normal payload is copied to data.
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{rec(ev("01B", 2))}); err != nil {
		t.Fatal(err)
	}
	if err := c.QueryRow(ctx, `select data is null from events where id='01B'`).Scan(&isNull); err != nil || isNull {
		t.Fatalf("data null=%v err=%v", isNull, err)
	}
}

func TestMigrateIdempotent(t *testing.T) {
	s := pgtest.New(t)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateConcurrent(t *testing.T) {
	dsn := pgtest.DSN(t)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		s := pgtest.Open(t, dsn)
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = s.Migrate(ctx) }()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var n, distinct int
	if err := c.QueryRow(ctx, `select count(*), count(distinct version) from schema_migrations`).Scan(&n, &distinct); err != nil {
		t.Fatal(err)
	}
	if n != 1 || distinct != 1 {
		t.Fatalf("rows=%d distinct=%d", n, distinct)
	}
}

func TestMigrateChecksumChange(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `update schema_migrations set checksum='changed' where version=1`); err != nil {
		t.Fatal(err)
	}
	err = s.Migrate(ctx)
	if err == nil || !strings.Contains(err.Error(), "version 1") {
		t.Fatalf("got %v", err)
	}
}

func TestPing(t *testing.T) {
	s := pgtest.New(t)
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

func tok(id, hash string, created time.Time) postgres.Token {
	return postgres.Token{ID: id, RealmID: 1, Subject: "u", Name: "n", Scopes: []string{"read", "write"},
		Hash: hash, CreatedAt: created, ExpiresAt: created.Add(time.Hour)}
}

func TestTokenCreateByHash(t *testing.T) {
	s := pgtest.New(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	in := tok("t1", "h1", now)
	if err := s.CreateToken(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := s.TokenByHash(ctx, "h1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "t1" || got.Subject != "u" || got.Name != "n" || strings.Join(got.Scopes, ",") != "read,write" ||
		!got.CreatedAt.Equal(now) || !got.ExpiresAt.Equal(in.ExpiresAt) || got.RevokedAt != nil || got.RealmID != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestTokenByHashNotFound(t *testing.T) {
	s := pgtest.New(t)
	if _, err := s.TokenByHash(ctx, "nope"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestTokenDuplicateHashRejected(t *testing.T) {
	s := pgtest.New(t)
	now := time.Now()
	if err := s.CreateToken(ctx, tok("t1", "h", now)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateToken(ctx, tok("t2", "h", now)); err == nil {
		t.Fatal("want unique violation")
	}
}

func TestTokenListOldestFirst(t *testing.T) {
	s := pgtest.New(t)
	base := time.Now().UTC()
	for i, id := range []string{"c", "a", "b"} {
		if err := s.CreateToken(ctx, tok(id, "h"+id, base.Add(time.Duration([]int{2, 0, 1}[i])*time.Minute))); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ListTokens(ctx, 1)
	if err != nil || len(got) != 3 {
		t.Fatalf("%v %v", got, err)
	}
	if got[0].ID != "a" || got[1].ID != "b" || got[2].ID != "c" {
		t.Fatalf("order %s %s %s", got[0].ID, got[1].ID, got[2].ID)
	}
}

func TestTokenRevoke(t *testing.T) {
	s := pgtest.New(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.CreateToken(ctx, tok("t1", "h1", now)); err != nil {
		t.Fatal(err)
	}
	first := now.Add(time.Minute)
	if err := s.RevokeToken(ctx, 1, "t1", first); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeToken(ctx, 1, "t1", first.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := s.TokenByHash(ctx, "h1")
	if err != nil || got.RevokedAt == nil || !got.RevokedAt.Equal(first) {
		t.Fatalf("got %+v %v", got, err)
	}
	if err := s.RevokeToken(ctx, 1, "missing", first); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestTokenExpiredReturnedAsStored(t *testing.T) {
	s := pgtest.New(t)
	past := time.Now().UTC().Add(-48 * time.Hour)
	if err := s.CreateToken(ctx, tok("t1", "h1", past)); err != nil {
		t.Fatal(err)
	}
	got, err := s.TokenByHash(ctx, "h1")
	if err != nil || !got.ExpiresAt.Before(time.Now()) {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestEveryTableHasRealmID(t *testing.T) {
	body, err := os.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?s)create table (\w+) \((.*?)\n\);`)
	ms := re.FindAllStringSubmatch(string(body), -1)
	if len(ms) < 3 {
		t.Fatalf("found %d tables", len(ms))
	}
	for _, m := range ms {
		if m[1] == "realms" || m[1] == "schema_migrations" {
			continue
		}
		if !regexp.MustCompile(`realm_id\s+bigint not null references realms\(id\)`).MatchString(m[2]) {
			t.Errorf("table %s lacks realm_id", m[1])
		}
	}
}
