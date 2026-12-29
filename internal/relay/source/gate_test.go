package source

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// scratch keeps git away from the real HOME and configuration.
func scratch(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	if os.Getenv("HOME") != home {
		t.Fatal("HOME is not the scratch one")
	}
}

func newRepo(t *testing.T) string {
	t.Helper()
	scratch(t)
	d := t.TempDir()
	git(t, d, "init", "-q")
	return d
}

// rigKinds runs each kind of rig command.
func rigKinds() map[string]func(context.Context, Runner) error {
	return map[string]func(context.Context, Runner) error{
		"events": func(ctx context.Context, r Runner) error {
			return r.Scan(ctx, "c", false, func(Item) error { return nil })
		},
		"workflow show": func(ctx context.Context, r Runner) error { _, err := r.WorkflowRead(ctx); return err },
		"next":          func(ctx context.Context, r Runner) error { _, err := r.WorkflowChecks(ctx); return err },
		"task list":     func(ctx context.Context, r Runner) error { _, err := r.ReviewHeads(ctx); return err },
	}
}

// answers is a rig that answers every command.
const answers = `case "$1" in
workflow) echo '{"workflow":{"name":"w","version":1}}';;
next) echo '{"items":[]}';;
task) echo '[]';;
esac`

// AC7
func TestGateTimeLimitStartsWithTheSlot(t *testing.T) {
	scratch(t)
	bin := script(t, answers)
	for name, run := range rigKinds() {
		t.Run(name, func(t *testing.T) {
			slots := NewSlots(1)
			release, err := slots.acquire(context.Background())
			must(t, err)
			done := make(chan error, 1)
			r := Runner{Bin: bin, Repo: "/r", Slots: slots, Limit: time.Second, IdleLimit: time.Second}
			go func() { done <- run(context.Background(), r) }()
			select {
			case err := <-done:
				t.Fatalf("ran without a slot: %v", err)
			case <-time.After(1500 * time.Millisecond):
			}
			release()
			must(t, <-done)
		})
	}
}

// AC8
func TestGateHungRigIsStoppedAndFreesItsSlot(t *testing.T) {
	scratch(t)
	bin := script(t, "exec sleep 30")
	for name, run := range rigKinds() {
		t.Run(name, func(t *testing.T) {
			slots := NewSlots(1)
			r := Runner{Bin: bin, Repo: "/r", Slots: slots, Limit: 300 * time.Millisecond, IdleLimit: 300 * time.Millisecond}
			start := time.Now()
			if err := run(context.Background(), r); err == nil || time.Since(start) > 5*time.Second {
				t.Fatalf("err=%v after %v", err, time.Since(start))
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := slots.acquire(ctx); err != nil {
				t.Fatal("slot not freed")
			}
		})
	}
}

// fakeGit puts a git that runs body first on PATH.
func fakeGit(t *testing.T, body string) {
	t.Helper()
	d := t.TempDir()
	must(t, os.WriteFile(filepath.Join(d, "git"), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	t.Setenv("PATH", d+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// AC8
func TestGateHungGitIsStopped(t *testing.T) {
	scratch(t)
	fakeGit(t, "exec sleep 30")
	r := Runner{Repo: "/r", Limit: 300 * time.Millisecond}
	ctx := context.Background()
	for name, run := range map[string]func() error{
		"common dir": func() error { _, err := r.CommonDir(ctx); return err },
		"repo key":   func() error { _, err := r.RepoKey(ctx); return err },
		"remotes":    func() error { _, err := r.Remotes(ctx); return err },
	} {
		start := time.Now()
		if err := run(); err == nil || time.Since(start) > 5*time.Second {
			t.Errorf("%s: err=%v after %v", name, err, time.Since(start))
		}
	}
}

// git takes no slot.
func TestGateGitRunsWithoutASlot(t *testing.T) {
	d := newRepo(t)
	slots := NewSlots(1)
	_, err := slots.acquire(context.Background())
	must(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := Runner{Repo: d, Slots: slots}
	_, err = r.CommonDir(ctx)
	must(t, err)
	_, err = r.Remotes(ctx)
	must(t, err)
}

// AC4
func TestGateRemotesGiveEveryRewrittenKey(t *testing.T) {
	d := newRepo(t)
	git(t, d, "config", "url.https://fetch.example/.insteadOf", "short:")
	git(t, d, "config", "url.https://push.example/.pushInsteadOf", "other:")
	git(t, d, "remote", "add", "origin", "short:o/a")
	git(t, d, "remote", "set-url", "--add", "origin", "https://h.example/o/b.git")
	git(t, d, "remote", "add", "p", "other:o/c")
	git(t, d, "config", "url.other:.insteadOf", "alias:")
	git(t, d, "remote", "add", "q", "https://h.example/o/d")
	git(t, d, "remote", "set-url", "--add", "--push", "q", "https://h.example/o/e")
	git(t, d, "remote", "set-url", "--add", "--push", "q", "short:o/f")
	git(t, d, "remote", "add", "local", "/srv/git/x.git")
	git(t, d, "remote", "add", "file", "file://localhost/srv/git/x.git")
	git(t, d, "remote", "add", "mixed", "https://h.example/o/g")
	git(t, d, "remote", "set-url", "--add", "--push", "mixed", "../g.git")
	git(t, d, "remote", "add", "helper", "ext::sh -c true")
	got, err := Runner{Repo: d}.Remotes(context.Background())
	must(t, err)
	by := map[string]Remote{}
	for _, m := range got {
		slices.Sort(m.Keys)
		by[m.Name] = m
	}
	want := map[string]string{
		// pushInsteadOf rewrites only the push URL.
		"origin": "[fetch.example/o/a h.example/o/b] false",
		"p":      "[other/o/c push.example/o/c] false",
		"q":      "[fetch.example/o/f h.example/o/d h.example/o/e] false",
		"local":  "[] true",
		"file":   "[] true",
		"mixed":  "[h.example/o/g] true",
		"helper": "[] true",
	}
	for name, w := range want {
		if s := fmt.Sprint(by[name].Keys, by[name].Unusable); s != w {
			t.Errorf("%s: %s, want %s", name, s, w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d remotes", len(got))
	}
}

// AC4
func TestGateRemotesFailWhenGitFails(t *testing.T) {
	scratch(t)
	if got, err := (Runner{Repo: t.TempDir()}).Remotes(context.Background()); err == nil {
		t.Fatalf("got %v", got)
	}
	// A failure on one remote's URLs is not an empty remote.
	fakeGit(t, `case "$*" in *get-url*) echo broken >&2; exit 1;; esac; echo origin`)
	if got, err := (Runner{Repo: "/r"}).Remotes(context.Background()); err == nil {
		t.Fatalf("got %v", got)
	}
}

const password = "sEcretPw"

// AC5
func TestGateURLCredentialsNeverLeaveSource(t *testing.T) {
	d := newRepo(t)
	cred := "bob:" + password + "@"
	urls := []string{
		"https://" + cred + "h.example/o/a.git",
		"https://" + cred + "h.example:bad/o/a",
		"https://" + cred + "h.example/",
		cred + "/srv/x",
		"https://bob:12/" + password + "@h.example/o/a",
		"https://bob:12/x?" + password + "@h.example/o/a",
		"https://bob:12/x#" + password + "@h.example/o/a",
	}
	for i, u := range urls {
		git(t, d, "remote", "add", fmt.Sprintf("r%d", i), u)
	}
	// A partial clone from a URL names the remote after it.
	git(t, d, "config", "remote.https://"+cred+"h.example/o/named.promisor", "true")
	ctx := context.Background()
	got, err := Runner{Repo: d}.Remotes(ctx)
	out := fmt.Sprintf("%+v %v", got, err)
	for i := range urls {
		k, err := Runner{Repo: d, Remote: fmt.Sprintf("r%d", i)}.RepoKey(ctx)
		out += fmt.Sprintf(" %s %v", k, err)
	}
	_, err = ResolveRemote(ctx, d, "nope")
	out += fmt.Sprintf(" %v", err)
	_, err = ResolveRemote(ctx, d, "")
	out += fmt.Sprintf(" %v", err)
	fakeGit(t, `echo "fatal: unable to access 'https://`+cred+`h.example/o/a/': no" >&2; exit 128`)
	_, err = Runner{Repo: d}.Remotes(ctx)
	if err == nil {
		t.Fatal("want an error")
	}
	out += " " + err.Error()
	if strings.Contains(out, password) || strings.Contains(out, "bob") {
		t.Fatalf("credentials in %s", out)
	}
	if !strings.Contains(out, "h.example/o/a") {
		t.Fatalf("the repo is not named: %s", out)
	}
}

// doneSignal closes waiting when someone first asks for Done, as acquire does.
type doneSignal struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *doneSignal) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

// An observation is as old as its rig run, not as its wait for a slot.
func TestGateObservedAtIsTakenWithTheSlot(t *testing.T) {
	scratch(t)
	slots := NewSlots(1)
	release, err := slots.acquire(context.Background())
	must(t, err)
	ctx := &doneSignal{Context: context.Background(), waiting: make(chan struct{})}
	r := Runner{Bin: script(t, "exit 0"), Slots: slots}
	got := make(chan time.Time, 1)
	go func() {
		_, at, _ := r.rig(ctx, "version")
		got <- at
	}()
	<-ctx.waiting
	freed := time.Now()
	release()
	if at := <-got; at.Before(freed) {
		t.Fatalf("observed at %v, the slot was freed at %v", at, freed)
	}
}
