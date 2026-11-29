package install

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestID(t *testing.T) {
	// sha256("/a") = 6d8c6e3e... computed once; the id is its first 12 hex chars.
	if got := ID("/a"); len(got) != 12 || got != ID("/a") || got == ID("/b") {
		t.Fatalf("ID = %q", got)
	}
	if got := ID(""); got != "e3b0c44298fc" { // sha256 of the empty string
		t.Fatalf("ID(\"\") = %q", got)
	}
}

type fakePlat struct{}

func (fakePlat) Install(context.Context, Spec, Env) error     { return nil }
func (fakePlat) Uninstall(context.Context, string, Env) error { return nil }

func TestRegistry(t *testing.T) {
	if _, err := For("linux"); err != nil {
		t.Fatal(err)
	}
	Register("plan9", fakePlat{})
	if p, err := For("plan9"); err != nil || p == nil {
		t.Fatalf("For(plan9) = %v, %v", p, err)
	}
	_, err := For("windows")
	if err == nil || err.Error() != "install is not supported on windows" {
		t.Fatalf("err = %v", err)
	}
}

func TestArgs(t *testing.T) {
	s := Spec{Repo: "/r", Rig: "/bin/rig", Interval: "5s", Server: "http://s", Config: "/c", Store: "file", StoreFile: "/f"}
	want := []string{"run", "--repo", "/r", "--rig", "/bin/rig", "--interval", "5s", "--server", "http://s", "--config", "/c", "--store", "file", "--store-file", "/f"}
	if got := Args(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("Args = %v", got)
	}
	s = Spec{Repo: "/r", Rig: "/bin/rig", Timer: 15 * time.Minute}
	if got := strings.Join(Args(s), " "); got != "run --repo /r --rig /bin/rig --once" {
		t.Fatalf("timer Args = %q", got)
	}
}

func TestCheckPath(t *testing.T) {
	if CheckPath("/tmp/a\nb") == nil || CheckPath("/tmp/ok dir") != nil {
		t.Fatal("CheckPath")
	}
}

func TestResolveWithRejoinsMissingTail(t *testing.T) {
	fake := func(p string) (string, error) {
		switch p {
		case "/a/B":
			return "/a/b", nil
		case "/a":
			return "/a", nil
		}
		return "", os.ErrNotExist
	}
	if got := resolveWith("/a/B/gone/x", fake); got != "/a/b/gone/x" {
		t.Fatalf("got %q", got)
	}
	if got := resolveWith("/zzz/q", func(string) (string, error) { return "", os.ErrNotExist }); got != "/zzz/q" {
		t.Fatalf("unresolvable: %q", got)
	}
}
