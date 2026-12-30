package migrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/install"
)

func (b box) systemctlCalls(t *testing.T) []string {
	t.Helper()
	data, _ := os.ReadFile(b.log)
	os.Remove(b.log)
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if l != "" {
			out = append(out, strings.TrimPrefix(l, "--user "))
		}
	}
	return out
}

func stopStart(t *testing.T, m install.Services, b box, s Service) {
	t.Helper()
	if err := Stop(context.Background(), m, s, b.env); err != nil {
		t.Fatal(err)
	}
	if err := Start(context.Background(), m, s, b.env); err != nil {
		t.Fatal(err)
	}
}

func TestOldServiceStopDisablesByItsOwnLabel(t *testing.T) {
	b := newBox(t, "darwin")
	write(t, b.file("any-file-name"), plist("com.me.own", run(), nil, ""), 0o644)
	s := b.one(t)
	var c calls
	stopStart(t, &c, b, s)
	if want := (calls{"disable com.me.own", "start com.me.own"}); !slices.Equal(c, want) {
		t.Errorf("got %v want %v", c, want)
	}
}

// The real systemd platform with a fake systemctl.
func TestOldServiceStopAndStartAUnitAndItsTimer(t *testing.T) {
	p, err := install.For("linux")
	if err != nil {
		t.Fatal(err)
	}
	m := p.(install.Services)
	b := newBox(t, "linux")
	b.put(t, svc{name: "mine", argv: run()})
	stopStart(t, m, b, b.one(t))
	want := []string{"disable --now mine.service", "daemon-reload", "enable mine.service", "start mine.service"}
	if got := b.systemctlCalls(t); !slices.Equal(got, want) {
		t.Errorf("got %v want %v", got, want)
	}

	// Timers of its own name and of another; a timer-run unit is not installable.
	write(t, b.file("mine"), "[Service]\nType=oneshot\nExecStart=/opt/bin/rig-relay run --once --repo /src/app --server https://hq.example\n", 0o644)
	write(t, filepath.Join(b.dir(), "mine.timer"), timerUnitText, 0o644)
	write(t, filepath.Join(b.dir(), "other.timer"), "[Timer]\nUnit=other.service\n", 0o644)
	s := b.one(t)
	stopStart(t, m, b, s)
	want = []string{"disable --now mine.timer", "disable --now mine.service", "daemon-reload", "enable mine.timer", "start mine.timer"}
	if got := b.systemctlCalls(t); !slices.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

// refusing fails every call, and records it.
type refusing struct{ calls }

var errRefused = errors.New("refused")

func (r *refusing) DisableService(ctx context.Context, n string, env install.Env) error {
	_ = r.calls.DisableService(ctx, n, env)
	return errRefused
}
func (r *refusing) StartService(ctx context.Context, n string, env install.Env) error {
	_ = r.calls.StartService(ctx, n, env)
	return errRefused
}

// A service that did not stop or start must not be taken as if it had.
func TestOldServiceStopAndStartReportAFailure(t *testing.T) {
	s := Service{Name: "x.service", Timers: []string{"x.timer"}}
	var r refusing
	if err := Stop(context.Background(), &r, s, install.Env{}); !errors.Is(err, errRefused) {
		t.Errorf("Stop: %v", err)
	}
	if err := Start(context.Background(), &r, s, install.Env{}); !errors.Is(err, errRefused) {
		t.Errorf("Start: %v", err)
	}
	if want := (calls{"disable x.timer", "start x.timer"}); !slices.Equal(r.calls, want) {
		t.Errorf("got %v want %v", r.calls, want)
	}
}

func TestOldServiceFindRefusesWhatItCannotPlace(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		if _, err := Find(context.Background(), "windows", b.env, nil); err == nil {
			t.Error("windows: no error")
		}
		rel := install.Env{Getenv: func(string) string { return "relative" }}
		if _, err := Find(context.Background(), goos, rel, nil); err == nil || !strings.Contains(err.Error(), "HOME") {
			t.Errorf("%s: %v", goos, err)
		}
	}
}
