package install

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// parseExec is a test parser of systemd's ExecStart quoting: double-quoted
// words, \\ and \" escapes, then %% and $$ collapsed.
func parseExec(t *testing.T, line string) []string {
	t.Helper()
	var words []string
	for i := 0; i < len(line); {
		if line[i] == ' ' {
			i++
			continue
		}
		if line[i] != '"' {
			t.Fatalf("unquoted word at %d in %q", i, line)
		}
		i++
		var b strings.Builder
		for ; ; i++ {
			if i >= len(line) {
				t.Fatalf("unterminated quote in %q", line)
			}
			c := line[i]
			if c == '"' {
				i++
				break
			}
			if c == '\\' {
				i++
				c = line[i]
			}
			b.WriteByte(c)
		}
		w := b.String()
		w = strings.ReplaceAll(strings.ReplaceAll(w, "%%", "%"), "$$", "$")
		words = append(words, w)
	}
	return words
}

func TestQuoteRoundTrip(t *testing.T) {
	repo := `/tmp/T/my repo%1$x`
	s := Spec{Repo: repo, RigRelay: "/x/rig-relay", Rig: `/a "b"\c`, Path: "/bin:/usr/bin", Server: "http://s"}
	var exec string
	for _, l := range strings.Split(serviceText(s), "\n") {
		if v, ok := strings.CutPrefix(l, "ExecStart="); ok {
			exec = v
		}
	}
	if !strings.Contains(exec, `my repo%%1$$x`) {
		t.Fatalf("ExecStart not escaped: %s", exec)
	}
	want := append([]string{s.RigRelay}, Args(s)...)
	if got := parseExec(t, exec); !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip\n got %q\nwant %q", got, want)
	}
}

func TestServiceText(t *testing.T) {
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin:/usr/bin"}
	loop := serviceText(s)
	for _, w := range []string{`Environment="PATH=/bin:/usr/bin"`, "Restart=on-failure", "RestartSec=30", "WantedBy=default.target"} {
		if !strings.Contains(loop, w) {
			t.Errorf("loop unit lacks %q:\n%s", w, loop)
		}
	}
	s.Timer = 15 * time.Minute
	svc := serviceText(s)
	if !strings.Contains(svc, "Type=oneshot") || !strings.Contains(svc, `"--once"`) || strings.Contains(svc, "Restart=") {
		t.Errorf("timer service:\n%s", svc)
	}
	if tm := timerText(s); !strings.Contains(tm, "OnUnitActiveSec=900s") || !strings.Contains(tm, "OnBootSec=1min") || !strings.Contains(tm, "WantedBy=timers.target") {
		t.Errorf("timer:\n%s", tm)
	}
}

// TestSystemdVerify runs systemd-analyze --user verify over the generated
// units when RIG_RELAY_SYSTEMD_VERIFY=1, and otherwise returns without asserting.
func TestSystemdVerify(t *testing.T) {
	if os.Getenv("RIG_RELAY_SYSTEMD_VERIFY") != "1" {
		return
	}
	bin := t.TempDir()
	for _, n := range []string{"rig-relay", "rig"} {
		if err := os.WriteFile(filepath.Join(bin, n), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	base := Spec{Repo: "/tmp/T/my repo%1$x", RigRelay: filepath.Join(bin, "rig-relay"), Rig: filepath.Join(bin, "rig"), Path: "/usr/bin:/bin"}
	timerSpec := base
	timerSpec.Timer = 15 * time.Minute
	cases := map[string][]string{"loop": {"a.service"}, "timer": {"b.service", "b.timer"}}
	for name, units := range cases {
		dir := t.TempDir()
		var paths []string
		for _, u := range units {
			s := base
			if name == "timer" {
				s = timerSpec
			}
			text := serviceText(s)
			if strings.HasSuffix(u, ".timer") {
				text = timerText(s)
			}
			p := filepath.Join(dir, u)
			if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, p)
		}
		out, err := exec.Command("systemd-analyze", append([]string{"--user", "verify"}, paths...)...).CombinedOutput()
		fmt.Printf("systemd-analyze verify %s: ran, output %q\n", name, out)
		if err != nil {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

func TestSystemdKeyringHint(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	const hint = "use --store file"
	for _, linger := range []bool{false, true} {
		for _, store := range []string{"keychain", "file"} {
			ling := t.TempDir()
			if linger {
				os.WriteFile(filepath.Join(ling, "u"), nil, 0o644)
			}
			env, _, errb := launchEnv(t.TempDir())
			base := env.Getenv
			env.Getenv = func(k string) string {
				if k == "USER" {
					return "u"
				}
				return base(k)
			}
			env.LingerDir = ling
			s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Store: store}
			if err := (systemd{}).Install(context.Background(), s, env); err != nil {
				t.Fatal(err)
			}
			n := strings.Count(errb.String(), hint)
			if want := map[bool]int{true: 1, false: 0}[store != "file"]; n != want {
				t.Errorf("store %s linger %v: hint printed %d times, want %d: %q", store, linger, n, want, errb)
			}
		}
	}
}
