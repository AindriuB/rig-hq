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
	str(agentPath(s))
	b.WriteString("\t</dict>\n")
	key("StandardOutPath")
	str(logFile)
	key("StandardErrorPath")
	str(logFile)
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// agentPath is the PATH the agent runs with: the binary dirs, the dir of the
// first executable git on the installing PATH, then the system dirs.
func agentPath(s Spec) string {
	dirs := []string{filepath.Dir(s.Rig), filepath.Dir(s.RigRelay)}
	for _, d := range filepath.SplitList(s.Path) {
		if d == "" {
			continue
		}
		if st, err := os.Stat(filepath.Join(d, "git")); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			dirs = append(dirs, d)
			break
		}
	}
	dirs = append(dirs, "/usr/bin", "/bin", "/usr/sbin", "/sbin")
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return strings.Join(out, ":")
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
	_, err := launchctlOutput(ctx, args...)
	return err
}

// labelDisabled reports whether print-disabled output marks label disabled.
func labelDisabled(out, label string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, `"`+label+`"`) && (strings.Contains(line, "=> disabled") || strings.Contains(line, "=> true")) {
			return true
		}
	}
	return false
}

func launchctlOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, launchctlPath, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		text := strings.TrimSpace(out.String())
		msg := fmt.Sprintf("launchctl %s: %v: %s", strings.Join(args, " "), err, text)
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", &launchctlError{msg: msg, output: text}
		}
		return "", errors.New(msg)
	}
	return out.String(), nil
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

var errAllowHint = errors.New("allow rig-relay under System Settings → General → Login Items & Extensions and run install again")

func notAllowed(label, why string) error {
	return fmt.Errorf("%s: %s: %w", label, why, errAllowHint)
}

// bootstrapAgent loads plist and checks that macOS let the agent load.
func bootstrapAgent(ctx context.Context, label, plist string) error {
	domain := fmt.Sprintf("gui/%d", launchdUID())
	if err := launchctl(ctx, "bootstrap", domain, plist); err != nil {
		return fmt.Errorf("%s: %v: %w", label, err, errAllowHint)
	}
	if err := launchctl(ctx, "print", domain+"/"+label); err != nil {
		return notAllowed(label, "agent is not loaded")
	}
	return checkNotDisabled(ctx, label)
}

// checkNotDisabled fails when launchd still lists label as disabled.
func checkNotDisabled(ctx context.Context, label string) error {
	domain := fmt.Sprintf("gui/%d", launchdUID())
	disabled, err := launchctlOutput(ctx, "print-disabled", domain)
	if err != nil {
		return err
	}
	if labelDisabled(disabled, label) {
		return notAllowed(label, "agent is disabled")
	}
	return nil
}

func (launchd) Install(ctx context.Context, s Spec, env Env) error {
	for _, v := range []string{s.Repo, s.RigRelay, s.Rig, s.Path, s.Server, s.Config, s.StoreFile, s.Interval, s.Environment, s.CredentialAccount} {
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
	if err := bootstrapAgent(ctx, label, plist); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "installed %s\n", plist)
	fmt.Fprintln(env.Stdout, "macOS shows a \"background activity\" notice; leave rig-relay allowed under Login Items & Extensions")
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

func (launchd) Stop(ctx context.Context, repo string, env Env) error {
	return bootout(ctx, labelPrefix+ID(repo))
}

func (launchd) Status(ctx context.Context, repo string, env Env) (Status, error) {
	h, err := home(env)
	if err != nil {
		return Status{}, err
	}
	id := ID(repo)
	if !exists(plistPath(h, id)) {
		return Status{}, nil
	}
	out, err := launchctlOutput(ctx, "print", fmt.Sprintf("gui/%d/%s", launchdUID(), labelPrefix+id))
	if err != nil {
		if notLoaded(err) {
			// print exits non-zero for a service that is not loaded.
			return Status{Installed: true}, nil
		}
		return Status{}, err
	}
	// A timer-mode job is loaded but idle between runs; loop mode must be running.
	plist, _ := os.ReadFile(plistPath(h, id))
	timer := strings.Contains(string(plist), "<key>StartInterval</key>")
	return Status{Installed: true, Running: timer || strings.Contains(out, "state = running")}, nil
}
