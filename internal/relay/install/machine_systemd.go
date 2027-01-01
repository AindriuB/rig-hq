package install

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const machineUnit = "rig-relay-" + machineID + ".service"

func machineServiceText(s MachineSpec) string {
	// systemd collapses $$ in later words but not in the program path, so $ stays single there.
	words := []string{quoteEnv(s.RigRelay)}
	for _, a := range MachineArgs(s) {
		words = append(words, quoteExec(a))
	}
	return fmt.Sprintf(`[Unit]
Description=rig-relay

[Service]
ExecStart=%s
Environment=%s
Nice=10
CPUWeight=20
Restart=on-failure
RestartSec=30

[Install]
WantedBy=default.target
`, strings.Join(words, " "), quoteEnv("PATH="+s.Path))
}

func machineUnitPath(env Env) (string, error) {
	dir, err := unitDir(env)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, machineUnit), nil
}

func (systemd) InstallMachine(ctx context.Context, s MachineSpec, env Env) error {
	if err := s.check(); err != nil {
		return err
	}
	path, err := machineUnitPath(env)
	if err != nil {
		return err
	}
	if err := writeFile(path, []byte(machineServiceText(s))); err != nil {
		return err
	}
	// restart, not start: a running service must pick up the unit just written.
	for _, args := range [][]string{{"daemon-reload"}, {"enable", machineUnit}, {"restart", machineUnit}} {
		if err := systemctl(ctx, args...); err != nil {
			return err
		}
	}
	fmt.Fprintf(env.Stdout, "installed %s\n", path)
	advise(env)
	return nil
}

// unitAbsent reports a failure that only means there is no such unit to act on.
func unitAbsent(err error) bool {
	var ee *exec.ExitError
	return unitNotLoaded(err) || errors.As(err, &ee) && strings.Contains(err.Error(), "does not exist")
}

func (systemd) StopService(ctx context.Context, unit string, _ Env) error {
	if err := systemctl(ctx, "stop", unit); err != nil && !unitAbsent(err) {
		return err
	}
	return nil
}

func (d systemd) DisableService(ctx context.Context, unit string, env Env) error {
	err := systemctl(ctx, "disable", "--now", unit)
	if err != nil && unitAbsent(err) {
		// Only the unit file is known to be gone: the unit may still be running.
		return d.StopService(ctx, unit, env)
	}
	return err
}

func (d systemd) StopMachine(ctx context.Context, env Env) error {
	return d.StopService(ctx, machineUnit, env)
}

func (d systemd) DisableMachine(ctx context.Context, env Env) error {
	return d.DisableService(ctx, machineUnit, env)
}

func (systemd) StatusMachine(ctx context.Context, env Env) (Status, error) {
	path, err := machineUnitPath(env)
	if err != nil {
		return Status{}, err
	}
	if !exists(path) {
		return Status{}, nil
	}
	running, err := unitActive(ctx, machineUnit)
	if err != nil {
		return Status{}, err
	}
	return Status{Installed: true, Running: running}, nil
}

func (systemd) RemoveMachine(_ context.Context, env Env) error {
	path, err := machineUnitPath(env)
	if err != nil {
		return err
	}
	return removeServiceFile(path, env)
}

// removeServiceFile deletes path and nothing else; a missing file is nil.
func removeServiceFile(path string, env Env) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(env.Stdout, "not installed")
			return nil
		}
		return err
	}
	fmt.Fprintf(env.Stdout, "removed %s\n", path)
	return nil
}

func (systemd) InstalledMachine(env Env) (MachineSpec, bool) {
	path, err := machineUnitPath(env)
	if err != nil {
		return MachineSpec{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return MachineSpec{}, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if words, ok := strings.CutPrefix(line, "ExecStart="); ok {
			return specFromArgs(execWords(words))
		}
	}
	return MachineSpec{}, false
}

// execWords splits an ExecStart line of quoted words and undoes quoteExec.
func execWords(line string) (words []string) {
	undouble := strings.NewReplacer("%%", "%", "$$", "$")
	var word strings.Builder
	quoted := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '"':
			if quoted {
				words = append(words, undouble.Replace(word.String()))
				word.Reset()
			}
			quoted = !quoted
		case quoted && c == '\\' && i+1 < len(line):
			i++
			word.WriteByte(line[i])
		case quoted:
			word.WriteByte(c)
		}
	}
	return words
}

// unitProps is what `systemctl show` says of a unit.
type unitProps struct {
	active, file string
	triggeredBy  []string
}

// canRun: any state but inactive and failed, or enabled.
func (p unitProps) canRun() bool {
	return p.active != "inactive" && p.active != "failed" || p.file == "enabled" || p.file == "enabled-runtime"
}

func showUnit(ctx context.Context, unit string) (p unitProps, err error) {
	out, err := systemctlOutput(ctx, "show", "-p", "ActiveState", "-p", "UnitFileState", "-p", "TriggeredBy", unit)
	if err != nil {
		return p, err
	}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "ActiveState":
			p.active = v
		case "UnitFileState":
			p.file = v
		case "TriggeredBy":
			p.triggeredBy = strings.Fields(v)
		}
	}
	if p.active == "" {
		return p, fmt.Errorf("systemctl show %s gives no ActiveState", unit)
	}
	return p, nil
}

// AskOld: a unit can run if it, or a timer, path or socket that systemd says
// triggers it or that timers names, is active or enabled. TriggeredBy has only
// what systemd has loaded.
func (systemd) AskOld(ctx context.Context, unit string, timers []string, _ Env) (Asked, error) {
	p, err := showUnit(ctx, unit)
	names := slices.Clone(p.triggeredBy)
	for _, t := range timers {
		if !slices.Contains(names, t) {
			names = append(names, t)
		}
	}
	out := Asked{CanRun: err == nil && p.canRun()}
	runtime := p.file == "enabled-runtime"
	for _, t := range names {
		// For one that can run already, its triggers only say what more to stop.
		q, qerr := showUnit(ctx, t)
		out.CanRun = out.CanRun || qerr == nil && q.canRun()
		runtime = runtime || q.file == "enabled-runtime"
		err = cmp.Or(err, qerr)
	}
	// Triggers first, so that none starts the unit again.
	names = append(names, unit)
	out.Stop = [][]string{append([]string{"systemctl", "--user", "disable", "--now"}, names...)}
	if runtime {
		out.Stop = append(out.Stop, append([]string{"systemctl", "--user", "disable", "--runtime"}, names...))
	}
	if out.CanRun {
		err = nil
	}
	return out, err
}
