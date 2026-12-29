// Package notice shows a desktop notice. The text may come from a repository,
// so it is only ever passed as arguments.
package notice

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode"
)

var goos = runtime.GOOS

// Show shows one notice with the title and the lines.
func Show(ctx context.Context, title string, lines []string) error {
	body := make([]string, len(lines))
	for i, l := range lines {
		body[i] = clean(l)
	}
	text := strings.Join(body, "\n")
	var name string
	var args []string
	switch goos {
	case "darwin":
		name = "osascript"
		args = []string{
			"-e", "on run argv",
			"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
			"-e", "end run",
		}
	case "linux":
		name = "notify-send"
		// It decodes backslash escapes in the body, after clean has run.
		text = strings.ReplaceAll(text, `\`, `\\`)
	default:
		return fmt.Errorf("no desktop notices on %s", goos)
	}
	// "--" so that text starting with "-" is not read as an option.
	args = append(args, "--", clean(title), text)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	// Exit 0 means shown, even if a child of the program holds the output.
	if err != nil &&
		!(errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success()) {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}
