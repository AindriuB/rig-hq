package notice

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fake puts a recording program of each name alone on PATH and returns a
// reader of the calls made to it.
func fake(t *testing.T, os_ string, names ...string) func() [][]string {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "calls")
	for _, n := range names {
		body := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\0' \"$a\"; done >> '" + out + "'\nprintf '\\1' >> '" + out + "'\n"
		if err := os.WriteFile(filepath.Join(dir, n), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	was := goos
	goos = os_
	t.Cleanup(func() { goos = was })
	return func() [][]string {
		b, _ := os.ReadFile(out)
		var calls [][]string
		for _, c := range strings.Split(string(b), "\x01") {
			if c != "" {
				calls = append(calls, strings.Split(strings.TrimSuffix(c, "\x00"), "\x00"))
			}
		}
		return calls
	}
}

// AC7
func TestNoticeTextIsPassedAsArguments(t *testing.T) {
	const hostile = `-e "q" \back` + "\nnext\x1b[1m $(touch x)"
	const clean = `-e "q" \backnext[1m $(touch x)`
	for _, os_ := range []string{"darwin", "linux"} {
		t.Run(os_, func(t *testing.T) {
			program := map[string]string{"darwin": "osascript", "linux": "notify-send"}[os_]
			calls := fake(t, os_, program)
			if err := Show(context.Background(), "plain", []string{"one"}); err != nil {
				t.Fatal(err)
			}
			if err := Show(context.Background(), hostile, []string{hostile, "two"}); err != nil {
				t.Fatal(err)
			}
			got := calls()
			if len(got) != 2 {
				t.Fatalf("calls: %q", got)
			}
			n := len(got[0])
			if len(got[1]) != n || !slices.Equal(got[0][:n-2], got[1][:n-2]) {
				t.Fatalf("the fixed arguments differ: %q and %q", got[0], got[1])
			}
			// notify-send decodes backslash escapes in the body, not the title.
			body := clean
			if os_ == "linux" {
				body = strings.ReplaceAll(clean, `\`, `\\`)
			}
			if got[1][n-2] != clean || got[1][n-1] != body+"\ntwo" {
				t.Fatalf("text: %q", got[1][n-2:])
			}
			if got[1][n-3] != "--" {
				t.Fatalf("the text can be read as an option: %q", got[1])
			}
		})
	}
}

// A program that exits 0 showed the notice, whatever a child of it holds.
func TestNoticeProgramThatLeavesAChildSucceeds(t *testing.T) {
	fake(t, "linux", "notify-send")
	script := filepath.Join(os.Getenv("PATH"), "notify-send") // PATH is the fake's folder alone
	if err := os.WriteFile(script, []byte("#!/bin/sh\n/bin/sleep 3 &\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Show(context.Background(), "t", []string{"l"}); err != nil {
		t.Fatal(err)
	}
}

func TestNoticeWithoutAProgramIsAnError(t *testing.T) {
	for _, os_ := range []string{"darwin", "linux", "windows"} {
		calls := fake(t, os_)
		if err := Show(context.Background(), "t", []string{"l"}); err == nil {
			t.Errorf("%s: no error", os_)
		}
		if got := calls(); got != nil {
			t.Errorf("%s: calls %q", os_, got)
		}
	}
}
