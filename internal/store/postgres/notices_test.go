package postgres_test

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func noticeStore(t *testing.T, teams ...string) *postgres.Store {
	t.Helper()
	s := pgtest.New(t)
	for _, tm := range teams {
		if err := s.CreateTeam(ctx, 1, tm); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// member makes sub a member of each team.
func member(t *testing.T, s *postgres.Store, sub string, teams ...string) {
	t.Helper()
	for _, tm := range teams {
		if err := s.AddMember(ctx, 1, tm, sub); err != nil {
			t.Fatal(err)
		}
	}
}

func mkTopic(t *testing.T, s *postgres.Store, name string, retired bool) {
	t.Helper()
	del := "null"
	if retired {
		del = "now()"
	}
	if _, err := s.PoolExec(ctx, `insert into topics (realm_id, name, deleted_at) values (1,$1,`+del+`)`, name); err != nil {
		t.Fatal(err)
	}
}

func TestNoticeMigrationAndPublish(t *testing.T) {
	s := noticeStore(t, "a", "b")
	member(t, s, "ann", "a", "b")
	n, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "ann", Title: "t", Body: "b",
		SubjectDependency: "sdk", To: []string{"team/b", "team/a", "team/a"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"team/a", "team/b"}
	if len(n.ID) != 32 || n.Pos == 0 || !reflect.DeepEqual(n.To, want) {
		t.Fatalf("notice: %+v", n)
	}
	got, err := s.ListNotices(ctx, 1, true, nil, nil, "x", 0, 10)
	if err != nil || len(got) != 1 || got[0].SubjectDependency != "sdk" || got[0].SubjectRepo != "" ||
		!reflect.DeepEqual(got[0].To, want) {
		t.Fatalf("list: %+v %v", got, err)
	}
}

func TestNoticeAudienceMigration(t *testing.T) { // AC1
	s := pgtest.Open(t, pgtest.DSN(t))
	if err := s.MigrateTo(ctx, 13); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`insert into teams (realm_id, name) values (1,'a'),(1,'b')`,
		`insert into notices (realm_id, id, sender, title, body) values (1,'n1','s','one',''),(1,'n2','s','two','')`,
		`insert into notice_audience (realm_id, notice_id, team) values (1,'n1','a'),(1,'n1','b')`,
		`insert into notice_acks (realm_id, notice_id, subject) values (1,'n1','bob')`,
	} {
		if _, err := s.PoolExec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	teams := []string{"a"}
	addrs, err := s.AddressSet(ctx, 1, "bob", teams)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ListNotices(ctx, 1, false, addrs, teams, "bob", 0, 10)
	if err != nil || len(got) != 1 || got[0].ID != "n1" || !reflect.DeepEqual(got[0].To, []string{"team/a"}) || got[0].AckedAt == nil {
		t.Fatalf("member: %+v %v", got, err)
	}
	if got, _ = s.ListNotices(ctx, 1, true, nil, nil, "bob", 0, 10); len(got) != 2 {
		t.Fatalf("all: %+v", got)
	}
	bTeams := []string{"b"}
	bAddrs, err := s.AddressSet(ctx, 1, "carl", bTeams)
	if err != nil {
		t.Fatal(err)
	}
	got, err = s.ListNotices(ctx, 1, false, bAddrs, bTeams, "carl", 0, 10)
	if err != nil || len(got) != 1 || got[0].ID != "n1" || !reflect.DeepEqual(got[0].To, []string{"team/b"}) {
		t.Fatalf("b-only: %+v %v", got, err)
	}
	if _, err := s.PoolExec(ctx, `select 1 from notice_audience`); err == nil {
		t.Fatal("notice_audience still exists")
	}
}

// publishRace holds a row lock on topic x in a second transaction, starts a
// publish to topic/x, waits until it is blocked on a lock, then retires x and
// commits (or rolls back). rows counts notices and addresses left behind.
func publishRace(t *testing.T, retire bool) (n postgres.Notice, rows int, err error) {
	t.Helper()
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mkTopic(t, s, "x", false)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `select 1 from topics where realm_id=1 and name='x' for update`); err != nil {
		t.Fatal(err)
	}
	mon, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer mon.Close(ctx)
	type res struct {
		n   postgres.Notice
		err error
	}
	done := make(chan res, 1)
	go func() {
		n, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "s", Title: "t", To: []string{"topic/x"}})
		done <- res{n, err}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := mon.QueryRow(ctx, `select count(*) from pg_stat_activity
			where datname=current_database() and wait_event_type='Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case r := <-done:
			t.Fatalf("publish finished without blocking: %+v %v", r.n, r.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("publish never blocked on a lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if retire {
		if _, err := tx.Exec(ctx, `update topics set deleted_at=now() where realm_id=1 and name='x'`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	} else if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if err := mon.QueryRow(ctx, `select (select count(*) from notices)+(select count(*) from notice_addresses)`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return r.n, rows, r.err
}

func TestNoticePublishRacesTopicRetire(t *testing.T) { // AC2, AC3
	n, rows, err := publishRace(t, true)
	if !errors.Is(err, postgres.ErrUnknownTopic) {
		t.Fatalf("want ErrUnknownTopic, got %+v %v", n, err)
	}
	if rows != 0 {
		t.Fatalf("rows left: %d", rows)
	}
}

func TestNoticePublishRacesTopicRollback(t *testing.T) { // AC4
	n, _, err := publishRace(t, false)
	if err != nil || !reflect.DeepEqual(n.To, []string{"topic/x"}) {
		t.Fatalf("got %+v %v", n, err)
	}
}

func TestNoticeMigrationLockKey(t *testing.T) { // AC2
	body, err := os.ReadFile("migrations/0014_notice_addresses.sql")
	if err != nil {
		t.Fatal(err)
	}
	src := string(body)
	lock := fmt.Sprintf("select pg_advisory_xact_lock(%d);", postgres.NoticeLockKey)
	share := "lock table notice_audience in share mode;"
	li, si, ci := strings.Index(src, lock), strings.Index(src, share), strings.Index(src, "insert into notice_addresses")
	if li < 0 || si < li || ci < si {
		t.Fatalf("0014 must take %q then %q before copying (%d %d %d)", lock, share, li, si, ci)
	}
}

func TestNoticePublishRules(t *testing.T) { // AC3
	s := noticeStore(t, "a", "b", "c", "d")
	member(t, s, "one", "a")
	member(t, s, "two", "a", "b")
	member(t, s, "tri", "a", "b", "c")
	mkTopic(t, s, "live", false)
	mkTopic(t, s, "gone", true)
	for _, q := range []string{
		`insert into team_repos (realm_id, team, repo_key) values (1,'b','r1'),(1,'d','r2'),(1,'a','r3'),(1,'b','r3')`,
	} {
		if _, err := s.PoolExec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	pub := func(sender, repo string, to ...string) ([]string, error) {
		n, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: sender, Title: "t", SubjectRepo: repo, To: to})
		return n.To, err
	}
	cases := []struct {
		name, sender, repo string
		to                 []string
		want               []string
		err                error
	}{
		{"non-member", "one", "", []string{"team/b"}, nil, postgres.ErrNotMember},
		{"missing team", "one", "", []string{"team/ghost"}, nil, postgres.ErrNotMember},
		{"missing topic", "one", "", []string{"topic/nope"}, nil, postgres.ErrUnknownTopic},
		{"retired topic", "one", "", []string{"topic/gone"}, nil, postgres.ErrUnknownTopic},
		{"no team to topic", "nobody", "", []string{"topic/live"}, []string{"topic/live"}, nil},
		{"one team", "one", "", nil, []string{"team/a"}, nil},
		{"repo mapped to sender team only", "two", "r1", nil, []string{"team/b"}, nil},
		{"repo mapped to non-sender team only", "two", "r2", nil, nil, postgres.ErrAudienceRequired},
		{"repo mapped to both", "two", "r3", nil, nil, postgres.ErrAudienceRequired},
		{"repo mapped to neither", "two", "r9", nil, nil, postgres.ErrAudienceRequired},
		{"no repo, two teams", "tri", "", nil, nil, postgres.ErrAudienceRequired},
		{"no team", "nobody", "", nil, nil, postgres.ErrNotMember},
	}
	for _, c := range cases {
		got, err := pub(c.sender, c.repo, c.to...)
		if !errors.Is(err, c.err) || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, %v want %v, %v", c.name, got, err, c.want, c.err)
		}
	}
	if all, _ := s.ListNotices(ctx, 1, true, nil, nil, "x", 0, 50); len(all) != 3 {
		t.Errorf("failed publishes wrote notices: %d", len(all))
	}
}

func TestNoticeFailedPublishWritesNothing(t *testing.T) {
	s := noticeStore(t, "a")
	member(t, s, "ann", "a")
	_, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "ann", Title: "t", To: []string{"team/a", "topic/ghost"}})
	if !errors.Is(err, postgres.ErrUnknownTopic) {
		t.Fatalf("unknown topic: %v", err)
	}
	got, err := s.ListNotices(ctx, 1, true, nil, nil, "x", 0, 10)
	if err != nil || len(got) != 0 {
		t.Fatalf("failed publish wrote a notice: %+v %v", got, err)
	}
}

func TestNoticeListScope(t *testing.T) {
	s := noticeStore(t, "a", "b", "c")
	member(t, s, "s", "a", "b", "c")
	mkTopic(t, s, "t/x", false)
	pub := func(title string, to ...string) {
		t.Helper()
		if _, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "s", Title: title, To: to}); err != nil {
			t.Fatal(err)
		}
	}
	pub("1", "team/a", "team/b")
	pub("2", "team/c")
	pub("3", "team/b", "team/c", "topic/t/x")
	// Reader in a, subscribed to t/x: sees 1 (trimmed to a) and 3 (b,c trimmed, topic kept).
	addrs := []string{"team/a", "topic/t/x"}
	got, err := s.ListNotices(ctx, 1, false, addrs, []string{"a"}, "x", 0, 10)
	if err != nil || len(got) != 2 || got[0].Title != "1" || !reflect.DeepEqual(got[0].To, []string{"team/a"}) ||
		!reflect.DeepEqual(got[0].Via, []string{"team/a"}) ||
		!reflect.DeepEqual(got[1].To, []string{"topic/t/x"}) || !reflect.DeepEqual(got[1].Via, []string{"topic/t/x"}) {
		t.Fatalf("scoped: %+v %v", got, err)
	}
	if got, _ = s.ListNotices(ctx, 1, false, []string{}, []string{}, "x", 0, 10); len(got) != 0 {
		t.Fatalf("empty set: %+v", got)
	}
	// A notice matching two addresses appears once.
	if got, _ = s.ListNotices(ctx, 1, false, []string{"team/b", "team/c", "topic/t/x"}, []string{"b", "c"}, "x", 0, 10); len(got) != 3 {
		t.Fatalf("dedup: %+v", got)
	}
	// Org-wide: untrimmed To, empty Via when matched through all only.
	got, _ = s.ListNotices(ctx, 1, true, []string{}, []string{}, "x", 0, 10)
	if len(got) != 3 || len(got[0].To) != 2 || len(got[0].Via) != 0 {
		t.Fatalf("org-wide: %+v", got)
	}
	// Single address: every notice to it, Via is [addr], To trimmed.
	at, err := s.ListNoticesAt(ctx, 1, "topic/t/x", false, []string{"a"}, "x", 0, 10)
	if err != nil || len(at) != 1 || at[0].Title != "3" || !reflect.DeepEqual(at[0].Via, []string{"topic/t/x"}) ||
		!reflect.DeepEqual(at[0].To, []string{"topic/t/x"}) {
		t.Fatalf("at: %+v %v", at, err)
	}
}

func TestNoticeAddressSet(t *testing.T) {
	s := noticeStore(t, "a", "b")
	mkTopic(t, s, "self", false)
	mkTopic(t, s, "viateam", false)
	mkTopic(t, s, "other", false)
	mkTopic(t, s, "retired", true)
	for _, q := range []string{
		`insert into topic_subscriptions (realm_id, topic, subject) values (1,'self','bob'),(1,'viateam','bob'),(1,'retired','bob')`,
		`insert into team_topics (realm_id, team, topic, subscribed_by) values (1,'a','viateam','x'),(1,'b','other','x')`,
	} {
		if _, err := s.PoolExec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.AddressSet(ctx, 1, "bob", []string{"a"})
	if err != nil || !reflect.DeepEqual(got, []string{"team/a", "topic/self", "topic/viateam"}) {
		t.Fatalf("set: %v %v", got, err)
	}
	if live, _ := s.TopicLive(ctx, 1, "retired"); live {
		t.Fatal("retired topic live")
	}
	if k, _ := s.TeamAddressKnown(ctx, 1, "a"); !k {
		t.Fatal("team a unknown")
	}
	if k, _ := s.TeamAddressKnown(ctx, 1, "zzz"); k {
		t.Fatal("team zzz known")
	}
}

func TestNoticeAck(t *testing.T) {
	s := noticeStore(t, "a", "b")
	member(t, s, "s", "a")
	mkTopic(t, s, "gone", true)
	n, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "s", Title: "t", To: []string{"team/a"}})
	if err != nil {
		t.Fatal(err)
	}
	first, created, err := s.AckNotice(ctx, 1, n.ID, false, []string{"team/a"}, postgres.AckInput{Subject: "bob", Task: "t1"})
	if err != nil || !created {
		t.Fatalf("first ack: %v %v", created, err)
	}
	second, created, err := s.AckNotice(ctx, 1, n.ID, false, []string{"team/a"}, postgres.AckInput{Subject: "bob"})
	if err != nil || created || !second.AckedAt.Equal(first.AckedAt) || second.Task != "t1" {
		t.Fatalf("second ack: %+v %v %v", second, created, err)
	}
	got, _ := s.ListNotices(ctx, 1, false, []string{"team/a"}, []string{"a"}, "bob", 0, 10)
	if len(got) != 1 || got[0].AckedAt == nil {
		t.Fatalf("AckedAt not set: %+v", got)
	}
	if _, _, err := s.AckNotice(ctx, 1, n.ID, false, []string{"team/b"}, postgres.AckInput{Subject: "bob"}); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("out of scope: %v", err)
	}
	if _, _, err := s.AckNotice(ctx, 1, n.ID, true, nil, postgres.AckInput{Subject: "root"}); err != nil {
		t.Fatalf("org-wide: %v", err)
	}
	if _, _, err := s.AckNotice(ctx, 1, "nope", true, nil, postgres.AckInput{Subject: "bob"}); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	// Any topic address is ackable, even a retired topic, without subscription.
	if _, err := s.PoolExec(ctx, `insert into notices (realm_id, id, sender, title, body) values (1,'tn','s','t','')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PoolExec(ctx, `insert into notice_addresses (realm_id, notice_id, address) values (1,'tn','topic/gone')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AckNotice(ctx, 1, "tn", false, []string{}, postgres.AckInput{Subject: "eve"}); err != nil {
		t.Fatalf("topic ack: %v", err)
	}
}

func TestNoticePagingConcurrent(t *testing.T) {
	s := noticeStore(t, "a")
	member(t, s, "s", "a")
	const pubs = 20
	var wg sync.WaitGroup
	published := make(chan string, pubs)
	done := make(chan struct{})
	for i := 0; i < pubs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			n, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "s", Title: fmt.Sprint(i), To: []string{"team/a"}})
			if err != nil {
				t.Error(err)
				return
			}
			published <- n.ID
		}(i)
	}
	go func() { wg.Wait(); close(done) }()

	seen := map[string]bool{}
	var since int64
	page := func() {
		got, err := s.ListNotices(ctx, 1, true, nil, nil, "x", since, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range got {
			if seen[n.ID] || n.Pos <= since {
				t.Fatalf("duplicate or out-of-order %s pos %d since %d", n.ID, n.Pos, since)
			}
			seen[n.ID] = true
			since = n.Pos
		}
	}
	for finished := false; !finished; {
		select {
		case <-done:
			finished = true
		default:
		}
		page()
	}
	for len(seen) < pubs {
		before := len(seen)
		page()
		if len(seen) == before {
			break
		}
	}
	close(published)
	for id := range published {
		if !seen[id] {
			t.Fatalf("published %s never listed", id)
		}
	}
	if len(seen) != pubs {
		t.Fatalf("saw %d of %d", len(seen), pubs)
	}
}
