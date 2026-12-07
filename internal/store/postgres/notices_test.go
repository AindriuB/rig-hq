package postgres_test

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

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

func TestNoticeMigrationAndPublish(t *testing.T) {
	s := noticeStore(t, "a", "b")
	n, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "ann", Title: "t", Body: "b",
		SubjectDependency: "sdk", Audience: []string{"b", "a"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.ID) != 32 || n.Pos == 0 || !reflect.DeepEqual(n.Audience, []string{"a", "b"}) {
		t.Fatalf("notice: %+v", n)
	}
	got, err := s.ListNotices(ctx, 1, nil, "x", 0, 10)
	if err != nil || len(got) != 1 || got[0].SubjectDependency != "sdk" || got[0].SubjectRepo != "" ||
		!reflect.DeepEqual(got[0].Audience, []string{"a", "b"}) {
		t.Fatalf("list: %+v %v", got, err)
	}
}

func TestNoticeUnknownTeamWritesNothing(t *testing.T) {
	s := noticeStore(t, "a")
	_, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "ann", Title: "t", Body: "b",
		Audience: []string{"a", "ghost"}})
	if !errors.Is(err, postgres.ErrUnknownTeam) {
		t.Fatalf("unknown team: %v", err)
	}
	got, _ := s.ListNotices(ctx, 1, nil, "x", 0, 10)
	if len(got) != 0 {
		t.Fatalf("failed publish wrote a notice: %+v", got)
	}
}

func TestNoticeListScope(t *testing.T) {
	s := noticeStore(t, "a", "b", "c")
	if _, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "s", Title: "1", Audience: []string{"a", "b"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "s", Title: "2", Audience: []string{"c"}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListNotices(ctx, 1, []string{"a"}, "x", 0, 10)
	if err != nil || len(got) != 1 || got[0].Title != "1" || !reflect.DeepEqual(got[0].Audience, []string{"a"}) {
		t.Fatalf("scoped: %+v %v", got, err)
	}
	if got, _ = s.ListNotices(ctx, 1, []string{}, "x", 0, 10); len(got) != 0 {
		t.Fatalf("empty teams: %+v", got)
	}
	if got, _ = s.ListNotices(ctx, 1, nil, "x", 0, 10); len(got) != 2 {
		t.Fatalf("org-wide: %+v", got)
	}
}

func TestNoticeAck(t *testing.T) {
	s := noticeStore(t, "a", "b")
	n, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "s", Title: "t", Audience: []string{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	first, created, err := s.AckNotice(ctx, 1, n.ID, []string{"a"}, postgres.AckInput{Subject: "bob", Task: "t1"})
	if err != nil || !created {
		t.Fatalf("first ack: %v %v", created, err)
	}
	second, created, err := s.AckNotice(ctx, 1, n.ID, []string{"a"}, postgres.AckInput{Subject: "bob"})
	if err != nil || created || !second.AckedAt.Equal(first.AckedAt) || second.Task != "t1" {
		t.Fatalf("second ack: %+v %v %v", second, created, err)
	}
	got, _ := s.ListNotices(ctx, 1, []string{"a"}, "bob", 0, 10)
	if len(got) != 1 || got[0].AckedAt == nil {
		t.Fatalf("AckedAt not set: %+v", got)
	}
	if _, _, err := s.AckNotice(ctx, 1, n.ID, []string{"b"}, postgres.AckInput{Subject: "bob"}); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("out of scope: %v", err)
	}
	if _, _, err := s.AckNotice(ctx, 1, "nope", nil, postgres.AckInput{Subject: "bob"}); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
}

func TestNoticePagingConcurrent(t *testing.T) {
	s := noticeStore(t, "a")
	const pubs = 20
	var wg sync.WaitGroup
	published := make(chan string, pubs)
	done := make(chan struct{})
	for i := 0; i < pubs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			n, err := s.PublishNotice(ctx, 1, postgres.NoticeInput{Sender: "s", Title: fmt.Sprint(i), Audience: []string{"a"}})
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
		got, err := s.ListNotices(ctx, 1, nil, "x", since, 3)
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
