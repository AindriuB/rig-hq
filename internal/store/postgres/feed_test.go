package postgres_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func feedRec(repo, id, kind string) postgres.EventRecord {
	e := ev(id, 1)
	e.Kind = kind
	return postgres.EventRecord{RepoKey: repo, TaskID: "t1", CloneID: "c", Developer: "d", Event: e}
}

// feedSettle waits until the feed shows n events: xmin is cluster-wide, so a
// transaction in another database on a shared server can briefly hold it back.
func feedSettle(t *testing.T, s *postgres.Store, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		items, err := s.Feed(ctx, 1, postgres.FeedFilter{Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		if len(items) >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("feed shows %d of %d events", len(items), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func feedIDs(t *testing.T, items []postgres.FeedItem) []string {
	t.Helper()
	var out []string
	for _, it := range items {
		var e eventlog.Event
		if err := json.Unmarshal(it.Raw, &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e.ID)
	}
	return out
}

func feedEq(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %v want %v", what, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: got %v want %v", what, got, want)
		}
	}
}

func TestFeedOrderAndCursor(t *testing.T) {
	s := pgtest.New(t)
	for _, b := range [][]postgres.EventRecord{
		{feedRec("r", "01A", "note"), feedRec("r", "01B", "note")},
		{feedRec("r", "01C", "note")},
		{feedRec("r", "01D", "note"), feedRec("r", "01E", "note")},
	} {
		if _, _, err := s.AppendEvents(ctx, 1, b); err != nil {
			t.Fatal(err)
		}
	}
	feedSettle(t, s, 5)
	var all []string
	var cur postgres.FeedCursor
	pages := 0
	for {
		items, err := s.Feed(ctx, 1, postgres.FeedFilter{After: cur, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		if len(items) == 0 {
			break
		}
		if len(items) > 2 {
			t.Fatalf("page of %d", len(items))
		}
		all = append(all, feedIDs(t, items)...)
		cur = items[len(items)-1].Cursor
		pages++
	}
	feedEq(t, "all", all, []string{"01A", "01B", "01C", "01D", "01E"})
	if pages != 3 {
		t.Fatalf("pages %d", pages)
	}
}

func TestFeedNoLossOutOfOrder(t *testing.T) {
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
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	e := ev("01A", 1)
	raw, _ := json.Marshal(e)
	if _, err := tx.Exec(ctx, `insert into events (realm_id,id,repo_key,task_id,clone_id,developer,seq,v,kind,actor,time,raw)
		values (1,'01A','r','t1','c','d',1,1,'note','a',$1,$2)`, e.Time, raw); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{feedRec("r", "01B", "note")}); err != nil {
		t.Fatal(err)
	}
	items, err := s.Feed(ctx, 1, postgres.FeedFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("saw %v while T1 open", feedIDs(t, items))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	feedSettle(t, s, 2)
	items, err = s.Feed(ctx, 1, postgres.FeedFilter{})
	if err != nil {
		t.Fatal(err)
	}
	feedEq(t, "after commit", feedIDs(t, items), []string{"01A", "01B"})
	// The lower pos committed first-visible order: a cursor past the first
	// item still yields the second.
	rest, err := s.Feed(ctx, 1, postgres.FeedFilter{After: items[0].Cursor})
	if err != nil {
		t.Fatal(err)
	}
	feedEq(t, "rest", feedIDs(t, rest), []string{"01B"})
}

func TestFeedKinds(t *testing.T) {
	s := pgtest.New(t)
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{
		feedRec("r", "01A", "transition"), feedRec("r", "01B", "claim"),
		feedRec("r", "01C", "note"), feedRec("r", "01D", "claim"),
	}); err != nil {
		t.Fatal(err)
	}
	feedSettle(t, s, 4)
	items, err := s.Feed(ctx, 1, postgres.FeedFilter{Kinds: []string{"transition", "note"}})
	if err != nil {
		t.Fatal(err)
	}
	feedEq(t, "kinds", feedIDs(t, items), []string{"01A", "01C"})
	next, err := s.Feed(ctx, 1, postgres.FeedFilter{Kinds: []string{"transition", "note"}, After: items[1].Cursor})
	if err != nil || len(next) != 0 {
		t.Fatalf("after last: %v %v", next, err)
	}
	all, _ := s.Feed(ctx, 1, postgres.FeedFilter{})
	if len(all) != 4 {
		t.Fatalf("no kinds: %d", len(all))
	}
}

func TestFeedScope(t *testing.T) {
	s := pgtest.New(t)
	for _, team := range []string{"a", "b"} {
		if err := s.CreateTeam(ctx, 1, team); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MapRepo(ctx, 1, "a", "ra"); err != nil {
		t.Fatal(err)
	}
	if err := s.MapRepo(ctx, 1, "b", "rb"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{
		feedRec("ra", "01A", "note"), feedRec("rb", "01B", "note"), feedRec("rc", "01C", "note"),
	}); err != nil {
		t.Fatal(err)
	}
	feedSettle(t, s, 3)
	get := func(teams []string) []string {
		items, err := s.Feed(ctx, 1, postgres.FeedFilter{Teams: teams})
		if err != nil {
			t.Fatal(err)
		}
		return feedIDs(t, items)
	}
	feedEq(t, "team a", get([]string{"a"}), []string{"01A"})
	feedEq(t, "team a,b", get([]string{"a", "b"}), []string{"01A", "01B"})
	feedEq(t, "org", get(nil), []string{"01A", "01B", "01C"})
	feedEq(t, "no team", get([]string{}), nil)
}

func TestFeedItemFields(t *testing.T) {
	s := pgtest.New(t)
	r := feedRec("r", "01A", "note")
	r.Raw = json.RawMessage(`{"v":1,"id":"01A","seq":1,"time":"2026-11-28T10:00:00Z","actor":"a","kind":"note",  "x":1}`)
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{r}); err != nil {
		t.Fatal(err)
	}
	feedSettle(t, s, 1)
	items, err := s.Feed(ctx, 1, postgres.FeedFilter{})
	if err != nil || len(items) != 1 {
		t.Fatalf("%v %v", items, err)
	}
	it := items[0]
	if string(it.Raw) != string(r.Raw) || it.RepoKey != "r" || it.TaskID != "t1" || it.Developer != "d" || it.CloneID != "c" {
		t.Fatalf("%+v", it)
	}
	if it.Cursor.Xact == 0 || it.Cursor.Pos == 0 || time.Since(it.ReceivedAt) > time.Minute {
		t.Fatalf("%+v", it)
	}
}

func TestFeedHeadNoLoss(t *testing.T) {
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
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	e := ev("01A", 1)
	raw, _ := json.Marshal(e)
	if _, err := tx.Exec(ctx, `insert into events (realm_id,id,repo_key,task_id,clone_id,developer,seq,v,kind,actor,time,raw)
		values (1,'01A','r','t1','c','d',1,1,'note','a',$1,$2)`, e.Time, raw); err != nil {
		t.Fatal(err)
	}
	head, err := s.FeedHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{feedRec("r", "01B", "note")}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		items, err := s.Feed(ctx, 1, postgres.FeedFilter{After: head})
		if err != nil {
			t.Fatal(err)
		}
		ids := feedIDs(t, items)
		if len(ids) >= 2 {
			feedEq(t, "after head", ids, []string{"01A", "01B"})
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("feed after head shows %v", ids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFeedWorkflowOtherRealmIgnored(t *testing.T) {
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
	if _, err := c.Exec(ctx, `insert into realms (id, name) values (2, 'other')`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `insert into tasks (realm_id,repo_key,task_id,workflow_name,workflow_version,created,updated,doc)
		values (1,'r','t1','mine',1,now(),now(),''), (2,'r','t1','theirs',2,now(),now(),'')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{feedRec("r", "01A", "note")}); err != nil {
		t.Fatal(err)
	}
	feedSettle(t, s, 1)
	items, err := s.Feed(ctx, 1, postgres.FeedFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].WorkflowName != "mine" || items[0].WorkflowVersion != 1 {
		t.Fatalf("%+v", items)
	}
}
