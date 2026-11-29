package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func init() { Register("darwin", launchd{}) }

type launchd struct{}

const labelPrefix = "io.github.aindriub.rig-relay."

// launchdUID is the uid of the gui/<uid> domain; tests replace it.
var launchdUID = os.Getuid

var xmlReplacer = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")

func xmlEscape(s string) string { return xmlReplacer.Replace(s) }

func home(env Env) (string, error) {
	h := env.Getenv("HOME")
	if !filepath.IsAbs(h) {
		return "", errors.New("HOME is not set to an absolute path")
	}
	return h, nil
}

func plistPath(h, id string) string {
	return filepath.Join(h, "Library", "LaunchAgents", labelPrefix+id+".plist")
}

func logPath(h, id string) string {
	return filepath.Join(h, "Library", "Logs", "rig-relay", id+".log")
}

func plistText(s Spec, logFile string) string {
	var b strings.Builder
	str := func(v string) { fmt.Fprintf(&b, "\t<string>%s</string>\n", xmlEscape(v)) }
	key := func(k string) { fmt.Fprintf(&b, "\t<key>%s</key>\n", k) }
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	key("Label")
	str(labelPrefix + ID(s.Repo))
	key("ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, a := range append([]string{s.RigRelay}, Args(s)...) {
		b.WriteString("\t")
		str(a)
	}
	b.WriteString("\t</array>\n")
	if s.TimerMode() {
		key("StartInterval")
		fmt.Fprintf(&b, "\t<integer>%d</integer>\n", int64(s.Timer.Seconds()))
	} else {
		key("RunAtLoad")
		b.WriteString("\t<true/>\n")
		key("KeepAlive")
		b.WriteString("\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t</dict>\n")
	}
	key("EnvironmentVariables")
	b.WriteString("\t<dict>\n\t\t<key>PATH</key>\n\t")
	str(s.Path)
	b.WriteString("\t</dict>\n")
	key("StandardOutPath")
	str(logFile)
	key("StandardErrorPath")
	str(logFile)
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// launchctlPath is the absolute path of launchctl; tests point it at a fake.
var launchctlPath = "/bin/launchctl"

// launchctlError is a launchctl run that started and exited non-zero.
type launchctlError struct {
	msg    string
	output string
}

func (e *launchctlError) Error() string { return e.msg }

func launchctl(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, launchctlPath, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		text := strings.TrimSpace(out.String())
		msg := fmt.Sprintf("launchctl %s: %v: %s", strings.Join(args, " "), err, text)
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return &launchctlError{msg: msg, output: text}
		}
		return errors.New(msg)
	}
	return nil
}

// notLoaded reports a bootout failure that only means the service was not
// loaded: launchctl ran, exited non-zero and said so. A missing launchctl or
// any other failure is a real error.
func notLoaded(err error) bool {
	var le *launchctlError
	if !errors.As(err, &le) {
		return false
	}
	m := strings.ToLower(le.output)
	for _, w := range []string{"not loaded", "no such process", "could not find"} {
		if strings.Contains(m, w) {
			return true
		}
	}
	return false
}

func bootout(ctx context.Context, label string) error {
	err := launchctl(ctx, "bootout", fmt.Sprintf("gui/%d/%s", launchdUID(), label))
	if err != nil && !notLoaded(err) {
		return err
	}
	return nil
}

func (launchd) Install(ctx context.Context, s Spec, env Env) error {
	for _, v := range []string{s.Repo, s.RigRelay, s.Rig, s.Path, s.Server, s.Config, s.StoreFile, s.Interval} {
		if err := CheckPath(v); err != nil {
			return err
		}
	}
	h, err := home(env)
	if err != nil {
		return err
	}
	id := ID(s.Repo)
	label := labelPrefix + id
	plist, logFile := plistPath(h, id), logPath(h, id)
	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		return err
	}
	// Unload the old agent first so a re-install, or a switch between loop and
	// timer mode, never leaves the previous process running.
	if err := bootout(ctx, label); err != nil {
		return err
	}
	if err := writeFile(plist, []byte(plistText(s, logFile))); err != nil {
		return err
	}
	if err := launchctl(ctx, "bootstrap", fmt.Sprintf("gui/%d", launchdUID()), plist); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "installed %s\n", plist)
	if s.Store != "file" {
		fmt.Fprintf(env.Stdout, "run `rig-relay run --once --repo %s` once in a terminal to approve keychain access\n", s.Repo)
	}
	return nil
}

func (launchd) Uninstall(ctx context.Context, repo string, env Env) error {
	h, err := home(env)
	if err != nil {
		return err
	}
	id := ID(repo)
	plist := plistPath(h, id)
	if !exists(plist) {
		fmt.Fprintln(env.Stdout, "not installed")
		return nil
	}
	if err := bootout(ctx, labelPrefix+id); err != nil {
		return err
	}
	if err := os.Remove(plist); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "removed %s\n", plist)
	return nil
}
