package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

type twoNodes struct {
	a, b        string
	write, read string
	env         map[string]string
}

func setupTwoNodes(t *testing.T) twoNodes {
	t.Helper()
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	mustCLI(t, env, "admin", "team", "create", "a")
	mustCLI(t, env, "admin", "repo", "map", "a", v1Repo)
	mustCLI(t, env, "admin", "member", "add", "a", "ann")
	mustCLI(t, env, "admin", "member", "add", "a", "pm")
	n := twoNodes{env: env}
	n.write = mkToken(t, env, "ann", "rig.events:write")
	n.read = mkToken(t, env, "pm", "rig.read")
	n.a, _ = startServe(t, env)
	n.b, _ = startServe(t, env)
	return n
}

type frame struct{ id, data string }

// openStream opens the stream and delivers its frames until the body ends.
func openStream(t *testing.T, ctx context.Context, url, token, lastID string) (<-chan frame, <-chan struct{}) {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("stream: %d %s %s", resp.StatusCode, resp.Header.Get("Content-Type"), b)
	}
	frames := make(chan frame, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var f frame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "id: "):
				f.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			case line == "" && f.id != "":
				frames <- f
				f = frame{}
			}
		}
	}()
	return frames, done
}

func nextFrame(t *testing.T, ch <-chan frame) frame {
	t.Helper()
	select {
	case f := <-ch:
		return f
	case <-time.After(10 * time.Second):
		t.Fatal("no stream frame within 10s")
	}
	return frame{}
}

// feedItems polls GET /v1/events until it shows n items.
func feedItems(t *testing.T, base, token string, n int) []any {
	t.Helper()
	var got []any
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		got = items(t, getJSON(t, base+"/v1/events", token, 200))
		if len(got) >= n {
			return got
		}
	}
	t.Fatalf("feed has %d items, want %d", len(got), n)
	return nil
}

func decode(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return v
}

func TestStreamAcrossNodes(t *testing.T) {
	n := setupTwoNodes(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	frames, _ := openStream(t, ctx, n.b+"/v1/events/stream", n.read, "")
	if c, _, b := call(t, "POST", n.a+"/v1/events", n.write, v1Batch()); c != 200 {
		t.Fatalf("ingest: %d %s", c, b)
	}
	feed := feedItems(t, n.a, n.read, 3)
	for i := 0; i < 3; i++ {
		f := nextFrame(t, frames)
		if !reflect.DeepEqual(decode(t, f.data), feed[i]) {
			t.Errorf("frame %d data %s, feed %v", i, f.data, feed[i])
		}
	}
}

func TestStreamResumeOnOtherNode(t *testing.T) {
	n := setupTwoNodes(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	framesB, _ := openStream(t, ctx, n.b+"/v1/events/stream", n.read, "")
	if c, _, b := call(t, "POST", n.a+"/v1/events", n.write, v1Batch()); c != 200 {
		t.Fatalf("ingest: %d %s", c, b)
	}
	feed := feedItems(t, n.a, n.read, 3)
	first := nextFrame(t, framesB)
	frames, _ := openStream(t, ctx, n.a+"/v1/events/stream", n.read, first.id)
	for i := 1; i < 3; i++ {
		f := nextFrame(t, frames)
		if !reflect.DeepEqual(decode(t, f.data), feed[i]) {
			t.Errorf("resumed frame %d data %s, feed %v", i, f.data, feed[i])
		}
	}
	select {
	case f := <-frames:
		t.Errorf("extra frame %v", f)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestIngestBothNodes(t *testing.T) {
	n := setupTwoNodes(t)
	type res struct{ Accepted, Duplicates int }
	out := make([]res, 2)
	var wg sync.WaitGroup
	for i, base := range []string{n.a, n.b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _, b := call(t, "POST", base+"/v1/events", n.write, v1Batch())
			if c != 200 {
				t.Errorf("ingest %d: %d %s", i, c, b)
				return
			}
			_ = json.Unmarshal(b, &out[i])
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	if acc := out[0].Accepted + out[1].Accepted; acc != 3 {
		t.Errorf("accepted sum %d, want 3", acc)
	}
	if dup := out[0].Duplicates + out[1].Duplicates; dup != 3 {
		t.Errorf("duplicates sum %d, want 3", dup)
	}
	feedItems(t, n.a, n.read, 3)
	feedItems(t, n.b, n.read, 3)
	ta := getJSON(t, n.a+"/v1/tasks/T1", n.read, 200)
	tb := getJSON(t, n.b+"/v1/tasks/T1", n.read, 200)
	if !reflect.DeepEqual(ta, tb) {
		t.Errorf("task differs\nA %v\nB %v", ta, tb)
	}
	ea := items(t, getJSON(t, n.a+"/v1/tasks/T1/events", n.read, 200))
	eb := items(t, getJSON(t, n.b+"/v1/tasks/T1/events", n.read, 200))
	if len(ea) != 3 || len(eb) != 3 {
		t.Errorf("event counts A=%d B=%d, want 3", len(ea), len(eb))
	}
}

func TestServeStopsWithOpenStream(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t), "RIGHQ_LISTEN": "127.0.0.1:0"}
	mustCLI(t, env, "admin", "team", "create", "a")
	mustCLI(t, env, "admin", "member", "add", "a", "pm")
	read := mkToken(t, env, "pm", "rig.read")

	sctx, stop := context.WithCancel(context.Background())
	logs := newSyncBuf()
	done := make(chan int, 1)
	go func() { done <- run(sctx, []string{"serve"}, envOf(env), io.Discard, logs) }()
	defer stop()
	var base string
	for deadline := time.Now().Add(10 * time.Second); base == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if s := logs.String(); strings.Contains(s, `"addr":"`) {
			rest := s[strings.Index(s, `"addr":"`)+8:]
			base = "http://" + rest[:strings.Index(rest, `"`)]
		}
	}
	if base == "" {
		t.Fatalf("serve never listened: %s", logs.String())
	}
	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, ended := openStream(t, cctx, base+"/v1/events/stream", read, "")

	stop()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("run returned %d, logs %s", code, logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return within 5s with an open stream")
	}
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Error("client body did not end")
	}
}

func TestStreamNeedsReadScope(t *testing.T) {
	n := setupTwoNodes(t)
	for _, tc := range []struct {
		token string
		want  int
	}{{"", 401}, {n.write, 403}} {
		c, h, b := call(t, "GET", n.a+"/v1/events/stream", tc.token, "")
		if c != tc.want || !strings.HasPrefix(h.Get("Content-Type"), "application/problem+json") {
			t.Errorf("token %q: %d %s %s", tc.token, c, h.Get("Content-Type"), b)
		}
	}
}
