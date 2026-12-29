package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
)

func init() { Register("linux", systemd{}) }

type systemd struct{}

// quoteExec quotes one ExecStart word: always double-quoted, with \ and " escaped
// and the specifier and variable characters % and $ doubled.
func quoteExec(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`)
	return `"` + r.Replace(s) + `"`
}

// quoteEnv quotes one Environment= assignment. Variables are not expanded there,
// so $ stays as it is; specifiers are, so % is doubled.
func quoteEnv(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`)
	return `"` + r.Replace(s) + `"`
}

func unitDir(env Env) (string, error) {
	if x := env.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
		return filepath.Join(x, "systemd", "user"), nil
	}
	h := env.Getenv("HOME")
	if !filepath.IsAbs(h) {
		return "", errors.New("HOME is not set to an absolute path")
	}
	return filepath.Join(h, ".config", "systemd", "user"), nil
}

func serviceText(s Spec) string {
	words := []string{quoteExec(s.RigRelay)}
	for _, a := range Args(s) {
		words = append(words, quoteExec(a))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=rig-relay for %s\n\n[Service]\n", strings.ReplaceAll(s.Repo, "%", "%%"))
	if s.TimerMode() {
		b.WriteString("Type=oneshot\n")
	}
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(words, " "))
	fmt.Fprintf(&b, "Environment=%s\n", quoteEnv("PATH="+s.Path))
	if !s.TimerMode() {
		b.WriteString("Restart=on-failure\nRestartSec=30\n\n[Install]\nWantedBy=default.target\n")
	}
	return b.String()
}

func timerText(s Spec) string {
	return fmt.Sprintf("[Unit]\nDescription=rig-relay timer for %s\n\n[Timer]\nOnBootSec=1min\nOnUnitActiveSec=%ds\n\n[Install]\nWantedBy=timers.target\n",
		strings.ReplaceAll(s.Repo, "%", "%%"), int64(s.Timer.Seconds()))
}

func systemctl(ctx context.Context, args ...string) error {
	_, err := systemctlOutput(ctx, args...)
	return err
}

// systemctlOutput returns the combined output even when the command exits
// non-zero, so callers can read is-active answers.
func systemctlOutput(ctx context.Context, args ...string) (string, error) {
	full := append([]string{"--user"}, args...)
	cmd := exec.CommandContext(ctx, "systemctl", full...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		return msg, fmt.Errorf("systemctl %s: %w: %s", strings.Join(full, " "), err, msg)
	}
	return strings.TrimSpace(out.String()), nil
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func (systemd) Install(ctx context.Context, s Spec, env Env) error {
	if err := CheckPath(s.Repo); err != nil {
		return err
	}
	for _, v := range []string{s.RigRelay, s.Rig, s.Path, s.Server, s.Config, s.StoreFile, s.Interval, s.Environment, s.CredentialAccount} {
		if err := CheckPath(v); err != nil {
			return err
		}
	}
	dir, err := unitDir(env)
	if err != nil {
		return err
	}
	name := "rig-relay-" + ID(s.Repo)
	svcPath, timerPath := filepath.Join(dir, name+".service"), filepath.Join(dir, name+".timer")
	oldSvc, _ := os.ReadFile(svcPath)
	wasLoop := len(oldSvc) > 0 && !bytes.Contains(oldSvc, []byte("Type=oneshot"))

	if err := writeFile(svcPath, []byte(serviceText(s))); err != nil {
		return err
	}
	if s.TimerMode() {
		if err := writeFile(timerPath, []byte(timerText(s))); err != nil {
			return err
		}
	}
	if s.TimerMode() && wasLoop {
		if err := systemctl(ctx, "disable", "--now", name+".service"); err != nil {
			return err
		}
	}
	if !s.TimerMode() && exists(timerPath) {
		if err := systemctl(ctx, "disable", "--now", name+".timer"); err != nil {
			return err
		}
		if err := systemctl(ctx, "stop", name+".service"); err != nil {
			return err
		}
		if err := os.Remove(timerPath); err != nil {
			return err
		}
	}
	if err := systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	unit := name + ".service"
	if s.TimerMode() {
		unit = name + ".timer"
	}
	if err := systemctl(ctx, "enable", unit); err != nil {
		return err
	}
	// restart, not --now: a re-install must run the unit it just wrote.
	if err := systemctl(ctx, "restart", unit); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "installed %s\n", svcPath)
	if s.TimerMode() {
		fmt.Fprintf(env.Stdout, "installed %s\n", timerPath)
	}
	advise(env)
	if s.Store != "file" {
		fmt.Fprintln(env.Stderr, "rig-relay: with the keychain store the login keyring stays locked after a reboot until you log in; use --store file for a service that must run unattended")
	}
	return nil
}

// advise prints how to keep the user manager running after logout, when it is
// not. It never runs loginctl.
func advise(env Env) {
	name := env.Getenv("USER")
	if name == "" {
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
	}
	if name == "" || env.LingerDir == "" || exists(filepath.Join(env.LingerDir, name)) {
		return
	}
	fmt.Fprintf(env.Stderr, "rig-relay: the service stops when you log out; to keep it running run: loginctl enable-linger %s\n", name)
}

func (systemd) Uninstall(ctx context.Context, repo string, env Env) error {
	dir, err := unitDir(env)
	if err != nil {
		return err
	}
	name := "rig-relay-" + ID(repo)
	svcPath, timerPath := filepath.Join(dir, name+".service"), filepath.Join(dir, name+".timer")
	hasSvc, hasTimer := exists(svcPath), exists(timerPath)
	if !hasSvc && !hasTimer {
		fmt.Fprintln(env.Stdout, "not installed")
		return nil
	}
	for _, u := range []struct {
		has  bool
		name string
		path string
	}{{hasTimer, name + ".timer", timerPath}, {hasSvc, name + ".service", svcPath}} {
		if !u.has {
			continue
		}
		if err := systemctl(ctx, "disable", "--now", u.name); err != nil {
			return err
		}
		if err := os.Remove(u.path); err != nil {
			return err
		}
		fmt.Fprintf(env.Stdout, "removed %s\n", u.path)
	}
	return systemctl(ctx, "daemon-reload")
}

func (systemd) Stop(ctx context.Context, repo string, env Env) error {
	dir, err := unitDir(env)
	if err != nil {
		return err
	}
	name := "rig-relay-" + ID(repo)
	for _, u := range []string{".timer", ".service"} {
		if !exists(filepath.Join(dir, name+u)) {
			continue
		}
		if err := systemctl(ctx, "stop", name+u); err != nil && !unitNotLoaded(err) {
			return err
		}
	}
	return nil
}

// unitNotLoaded reports a stop failure that only means the unit was not loaded.
func unitNotLoaded(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "not loaded") || strings.Contains(m, "not found")
}

var unitState = map[string]bool{"active": true, "inactive": true, "failed": true, "activating": true, "deactivating": true, "reloading": true, "unknown": true, "maintenance": true}

func (systemd) Status(ctx context.Context, repo string, env Env) (Status, error) {
	dir, err := unitDir(env)
	if err != nil {
		return Status{}, err
	}
	name := "rig-relay-" + ID(repo)
	hasSvc, hasTimer := exists(filepath.Join(dir, name+".service")), exists(filepath.Join(dir, name+".timer"))
	if !hasSvc && !hasTimer {
		return Status{}, nil
	}
	unit := name + ".service"
	if hasTimer {
		unit = name + ".timer"
	}
	running, err := unitActive(ctx, unit)
	if err != nil {
		return Status{}, err
	}
	return Status{Installed: true, Running: running}, nil
}

// unitActive asks systemd whether unit is running.
func unitActive(ctx context.Context, unit string) (bool, error) {
	out, err := systemctlOutput(ctx, "is-active", unit)
	if err != nil {
		var ee *exec.ExitError
		// is-active exits non-zero with a bare state word for a unit that is
		// not active; anything else (e.g. no bus) is a real error.
		if !errors.As(err, &ee) || !unitState[out] {
			return false, err
		}
	}
	return out == "active", nil
}
