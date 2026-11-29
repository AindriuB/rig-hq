//go:build compose

// Package compose drives the real compose stack built from the Dockerfile.
package compose

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const repoKey = "example.com/acme/app"

func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// compose runs docker compose in the repo root with extra env entries.
func compose(t *testing.T, env []string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), env...)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	return so.String(), se.String(), err
}

func mustCompose(t *testing.T, env []string, args ...string) string {
	t.Helper()
	so, se, err := compose(t, env, args...)
	if err != nil {
		t.Fatalf("docker compose %v: %v\n%s", args, err, se)
	}
	return so
}

func TestComposeConfigNeedsPassword(t *testing.T) {
	// An empty value counts as unset for compose's :? check.
	_, se, err := compose(t, []string{"RIGHQ_DB_PASSWORD="}, "-f", "compose.yaml", "config")
	if err == nil {
		t.Fatal("config succeeded without RIGHQ_DB_PASSWORD")
	}
	if !strings.Contains(se, "RIGHQ_DB_PASSWORD") {
		t.Errorf("stderr does not name RIGHQ_DB_PASSWORD: %s", se)
	}
	if _, se, err := compose(t, []string{"RIGHQ_DB_PASSWORD=abc"}, "-f", "compose.yaml", "config"); err != nil {
		t.Errorf("config with password: %v %s", err, se)
	}
}

func get(url, token string) (int, []byte, error) {
	req, _ := http.NewRequest("GET", url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c := http.Client{Timeout: 5 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, nil
}

func waitReady(t *testing.T, base string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		c, _, err := get(base+"/readyz", "")
		if err == nil && c == 200 {
			return
		}
		last = fmt.Sprintf("%d %v", c, err)
	}
	t.Fatalf("%s/readyz not ready within 120s: %s", base, last)
}

func evJSON(seq int, id, kind, data string) string {
	return fmt.Sprintf(`{"v":1,"id":%q,"seq":%d,"time":"2026-11-28T10:%02d:00Z","actor":"a","kind":%q,"data":%s}`,
		id, seq, seq%60, kind, data)
}

func batch() string {
	items := []string{
		evJSON(1, "T1", "created", `{"short":"t-1","slug":"s","title":"T","state":"new","workflow":{"name":"kit-loop","version":1}}`),
		evJSON(2, "E2", "transition", `{"from":"new","to":"doing"}`),
		evJSON(3, "F1", "finding", `{"id":"F1","short":"f-1","severity":"P1","key":"k1","summary":"x"}`),
	}
	var parts []string
	for _, e := range items {
		parts = append(parts, `{"task":"T1","event":`+e+`}`)
	}
	return `{"source":{"repo":"` + repoKey + `","clone":"c1","workflow":{"name":"kit-loop","version":1}},"events":[` + strings.Join(parts, ",") + `]}`
}

type taskView struct {
	State string
	Count int
}

// taskOn polls the task on base until it shows three events.
func taskOn(t *testing.T, base, token string) taskView {
	t.Helper()
	var last string
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		c, b, err := get(base+"/v1/tasks/T1", token)
		last = fmt.Sprintf("%d %v %s", c, err, b)
		if err != nil || c != 200 {
			continue
		}
		var d map[string]any
		if json.Unmarshal(b, &d) != nil {
			continue
		}
		c, b, err = get(base+"/v1/tasks/T1/events", token)
		if err != nil || c != 200 {
			continue
		}
		var ev struct{ Items []any }
		if json.Unmarshal(b, &ev) != nil || len(ev.Items) != 3 {
			continue
		}
		s, _ := d["state"].(string)
		return taskView{State: s, Count: len(ev.Items)}
	}
	t.Fatalf("task T1 on %s not at 3 events: %s", base, last)
	return taskView{}
}

type frame struct{ id, data string }

func openStream(t *testing.T, ctx context.Context, url, token string) <-chan frame {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("stream: %d %s", resp.StatusCode, b)
	}
	frames := make(chan frame, 64)
	go func() {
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
	return frames
}

func TestComposeStack(t *testing.T) {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Fatalf("docker compose is required: %v", err)
	}
	pa, pb := freePort(t), freePort(t)
	for pb == pa {
		pb = freePort(t)
	}
	version := "smoke-" + randHex(t, 6)
	env := []string{
		"RIGHQ_VERSION=" + version,
		"RIGHQ_DB_PASSWORD=" + randHex(t, 24),
		fmt.Sprintf("RIGHQ_PORT=%d", pa),
		fmt.Sprintf("RIGHQ_PORT_B=%d", pb),
	}
	base := []string{"-p", "righq-smoke-" + randHex(t, 4), "-f", "compose.yaml", "-f", "compose.multinode.yaml"}
	dc := func(args ...string) string {
		return mustCompose(t, env, append(append([]string{}, base...), args...)...)
	}
	t.Cleanup(func() {
		if _, se, err := compose(t, env, append(append([]string{}, base...), "down", "-v", "--remove-orphans")...); err != nil {
			t.Errorf("down: %v %s", err, se)
		}
		// Best effort: drop the run-unique image tag this run built.
		_ = exec.Command("docker", "rmi", "ghcr.io/aindriub/rig-hq:"+version).Run()
	})

	dc("up", "-d", "--build")
	a := fmt.Sprintf("http://127.0.0.1:%d", pa)
	b := fmt.Sprintf("http://127.0.0.1:%d", pb)
	waitReady(t, a)
	waitReady(t, b)

	// AC3
	for _, svc := range []string{"rig-hq", "rig-hq-b"} {
		if out := strings.TrimSpace(dc("port", svc, "8080")); !strings.HasPrefix(out, "127.0.0.1:") {
			t.Errorf("%s published on %q, want 127.0.0.1:", svc, out)
		}
	}

	// AC4
	admin := func(args ...string) string {
		return dc(append([]string{"exec", "-T", "rig-hq", "/rig-hq", "admin"}, args...)...)
	}
	admin("team", "create", "a")
	admin("repo", "map", "a", repoKey)
	admin("member", "add", "a", "ann")
	admin("member", "add", "a", "pm")
	write := strings.SplitN(admin("token", "create", "--subject", "ann", "--scope", "rig.events:write", "--scope", "rig.read"), "\n", 2)[0]
	read := write
	if write == "" {
		t.Fatal("empty token")
	}

	// AC5: stream on B before the POST.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	frames := openStream(t, ctx, b+"/v1/events/stream", read)

	req, _ := http.NewRequest("POST", a+"/v1/events", strings.NewReader(batch()))
	req.Header.Set("Authorization", "Bearer "+write)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var res struct{ Accepted, Duplicates int }
	if resp.StatusCode != 200 || json.Unmarshal(body, &res) != nil || res.Accepted != 3 || res.Duplicates != 0 {
		t.Fatalf("ingest: %d %s", resp.StatusCode, body)
	}

	deadline := time.After(15 * time.Second)
	for i, want := range []string{"T1", "E2", "F1"} {
		select {
		case f := <-frames:
			var m map[string]any
			if err := json.Unmarshal([]byte(f.data), &m); err != nil {
				t.Fatalf("frame %d: %v: %s", i, err, f.data)
			}
			if !strings.Contains(f.data, `"`+want+`"`) {
				t.Errorf("frame %d = %s, want event %s", i, f.data, want)
			}
		case <-deadline:
			t.Fatalf("no stream frame %d within 15s of the ingest", i)
		}
	}
	onB := taskOn(t, b, read)
	if onB.State != "doing" || onB.Count != 3 {
		t.Errorf("node B task = %+v, want doing/3", onB)
	}
	onA := taskOn(t, a, read)

	// AC6
	// down without -v removes the containers and keeps only named volumes.
	cancel()
	dc("down", "--remove-orphans")
	dc("up", "-d")
	waitReady(t, a)
	waitReady(t, b)
	if after := taskOn(t, a, read); after != onA {
		t.Errorf("task after down/up = %+v, before %+v", after, onA)
	}
	c, fb, err := get(a+"/v1/events", read)
	var feed struct{ Items []any }
	if err != nil || c != 200 || json.Unmarshal(fb, &feed) != nil || len(feed.Items) != 3 {
		t.Errorf("GET /v1/events after down/up: %d %v %s, want 3 items", c, err, fb)
	}
}
