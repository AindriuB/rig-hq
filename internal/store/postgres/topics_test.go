package postgres_test

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

var topicConns sync.Map // *postgres.Store -> *pgx.Conn

// topicStore is noticeStore plus a side connection for row counts.
func topicStore(t *testing.T, teams ...string) *postgres.Store {
	t.Helper()
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(ctx) })
	topicConns.Store(s, c)
	for _, tm := range teams {
		if err := s.CreateTeam(ctx, 1, tm); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func count(t *testing.T, s *postgres.Store, q string, args ...any) int {
	t.Helper()
	c, _ := topicConns.Load(s)
	var n int
	if err := c.(*pgx.Conn).QueryRow(ctx, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTopicLifecycle(t *testing.T) {
	s := topicStore(t)
	if err := s.CreateTopic(ctx, 1, "b"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTopic(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTopic(ctx, 1, "a"); !errors.Is(err, postgres.ErrExists) {
		t.Fatalf("dup: %v", err)
	}
	l, err := s.ListTopics(ctx, 1, "ann", nil)
	if err != nil || len(l) != 2 || l[0].Name != "a" || l[1].Name != "b" || l[0].Teams == nil {
		t.Fatalf("list %+v %v", l, err)
	}
	if err := s.RetireTopic(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if l, _ = s.ListTopics(ctx, 1, "ann", nil); len(l) != 1 || l[0].Name != "b" {
		t.Fatalf("after retire %+v", l)
	}
	err = s.CreateTopic(ctx, 1, "a")
	if !errors.Is(err, postgres.ErrExists) || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("retired create: %v", err)
	}
}

func TestTopicRetireRemovesSubscriptionsKeepsNotices(t *testing.T) {
	s := topicStore(t, "a")
	member(t, s, "ann", "a")
	mkTopic(t, s, "x", false)
	if err := s.SubscribeSelf(ctx, 1, "x", "bob"); err != nil {
		t.Fatal(err)
	}
	if err := s.SubscribeTeam(ctx, 1, "a", "x", "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "ann", Title: "t", Body: "b", To: []string{"topic/x"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RetireTopic(ctx, 1, "x"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `select count(*) from topic_subscriptions`) + count(t, s, `select count(*) from team_topics`); n != 0 {
		t.Fatalf("subscriptions left: %d", n)
	}
	if n := count(t, s, `select count(*) from notices`); n != 1 {
		t.Fatalf("notices: %d", n)
	}
	if n := count(t, s, `select count(*) from notice_addresses where address='topic/x'`); n != 1 {
		t.Fatalf("addresses: %d", n)
	}
	for _, name := range []string{"x", "nope"} {
		if err := s.RetireTopic(ctx, 1, name); !errors.Is(err, postgres.ErrUnknownTopic) {
			t.Fatalf("retire %s: %v", name, err)
		}
	}
}

func TestTopicSubscribeIdempotentAndErrors(t *testing.T) {
	s := topicStore(t, "a")
	mkTopic(t, s, "x", false)
	mkTopic(t, s, "old", true)
	for i := 0; i < 2; i++ {
		if err := s.SubscribeSelf(ctx, 1, "x", "ann"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SubscribeTeam(ctx, 1, "a", "x", "first"); err != nil {
		t.Fatal(err)
	}
	if err := s.SubscribeTeam(ctx, 1, "a", "x", "second"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `select count(*) from team_topics where subscribed_by='first'`); n != 1 {
		t.Fatalf("subscribed_by: %d", n)
	}
	for _, topic := range []string{"old", "nope"} {
		for name, err := range map[string]error{
			"self":   s.SubscribeSelf(ctx, 1, topic, "ann"),
			"unself": s.UnsubscribeSelf(ctx, 1, topic, "ann"),
			"team":   s.SubscribeTeam(ctx, 1, "a", topic, "r"),
			"unteam": s.UnsubscribeTeam(ctx, 1, "a", topic),
		} {
			if !errors.Is(err, postgres.ErrUnknownTopic) {
				t.Fatalf("%s %s: %v", name, topic, err)
			}
		}
	}
	if err := s.SubscribeTeam(ctx, 1, "zz", "x", "r"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("sub missing team: %v", err)
	}
	if err := s.UnsubscribeTeam(ctx, 1, "zz", "x"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unsub missing team: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := s.UnsubscribeSelf(ctx, 1, "x", "ann"); err != nil {
			t.Fatal(err)
		}
		if err := s.UnsubscribeTeam(ctx, 1, "a", "x"); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, s, `select count(*) from topic_subscriptions`) + count(t, s, `select count(*) from team_topics`); n != 0 {
		t.Fatalf("left: %d", n)
	}
}

func TestTopicListSelfAndTeams(t *testing.T) {
	s := topicStore(t, "a", "b", "c")
	mkTopic(t, s, "x", false)
	mkTopic(t, s, "y", false)
	_ = s.SubscribeSelf(ctx, 1, "x", "ann")
	_ = s.SubscribeTeam(ctx, 1, "b", "x", "r")
	_ = s.SubscribeTeam(ctx, 1, "a", "x", "r")
	_ = s.SubscribeTeam(ctx, 1, "c", "x", "r")
	l, err := s.ListTopics(ctx, 1, "ann", []string{"b", "a"})
	if err != nil || len(l) != 2 {
		t.Fatalf("%+v %v", l, err)
	}
	if !l[0].Self || !reflect.DeepEqual(l[0].Teams, []string{"a", "b"}) {
		t.Fatalf("x: %+v", l[0])
	}
	if l[1].Self || l[1].Teams == nil || len(l[1].Teams) != 0 {
		t.Fatalf("y: %+v", l[1])
	}
	got, err := s.TeamTopics(ctx, 1, "a")
	if err != nil || !reflect.DeepEqual(got, []string{"x"}) {
		t.Fatalf("team topics %v %v", got, err)
	}
}

func TestTopicDeleteTeamRemovesSubscriptions(t *testing.T) {
	s := topicStore(t, "a")
	mkTopic(t, s, "x", false)
	if err := s.SubscribeTeam(ctx, 1, "a", "x", "r"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `select count(*) from team_topics`); n != 0 {
		t.Fatalf("left: %d", n)
	}
}

func TestTopicSubscribeRetireRace(t *testing.T) {
	s := topicStore(t, "a")
	for i := 0; i < 60; i++ {
		// A retired name cannot be reused, so use a fresh name per round.
		name := "race" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		if err := s.CreateTopic(ctx, 1, name); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); _ = s.SubscribeSelf(ctx, 1, name, "ann") }()
		go func() { defer wg.Done(); _ = s.SubscribeTeam(ctx, 1, "a", name, "r") }()
		go func() { defer wg.Done(); _ = s.RetireTopic(ctx, 1, name) }()
		wg.Wait()
		if n := count(t, s, `select count(*) from topic_subscriptions where topic=$1`, name) +
			count(t, s, `select count(*) from team_topics where topic=$1`, name); n != 0 {
			t.Fatalf("round %d: %d subscription rows left", i, n)
		}
	}
}

func TestTopicAddressSet(t *testing.T) {
	s := topicStore(t, "a")
	mkTopic(t, s, "x", false)
	mkTopic(t, s, "y", false)
	_ = s.SubscribeSelf(ctx, 1, "x", "ann")
	_ = s.SubscribeTeam(ctx, 1, "a", "y", "r")
	got, err := s.AddressSet(ctx, 1, "ann", []string{"a"})
	if err != nil || !reflect.DeepEqual(got, []string{"team/a", "topic/x", "topic/y"}) {
		t.Fatalf("%v %v", got, err)
	}
	_ = s.RetireTopic(ctx, 1, "x")
	_ = s.RetireTopic(ctx, 1, "y")
	got, _ = s.AddressSet(ctx, 1, "ann", []string{"a"})
	if !reflect.DeepEqual(got, []string{"team/a"}) {
		t.Fatalf("after retire %v", got)
	}
}
