package install

import (
	"context"
	"fmt"
	"path/filepath"
)

// machineID stands where a clone's 12-hex-digit ID does in the service names,
// so it can never be a clone's.
const machineID = "machine"

// MachineSpec is what the one service for the whole machine needs. It has no
// repo, server or login: the service reads those from its own settings.
type MachineSpec struct {
	RigRelay string // absolute path of the rig-relay binary
	Rig      string // absolute path of the rig binary
	Config   string // absolute path, written as --config
	Interval string // written as --interval
	Path     string // the installing shell's PATH
}

// MachineArgs is the argument vector after the rig-relay binary.
func MachineArgs(s MachineSpec) []string {
	return []string{"serve", "--rig", s.Rig, "--interval", s.Interval, "--config", s.Config}
}

func (s MachineSpec) check() error {
	for _, p := range []string{s.RigRelay, s.Rig, s.Config} {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("path %q is not absolute", p)
		}
	}
	if s.Interval == "" {
		return fmt.Errorf("the service needs an interval")
	}
	for _, v := range []string{s.RigRelay, s.Rig, s.Config, s.Interval, s.Path} {
		if err := CheckPath(v); err != nil {
			return err
		}
	}
	return nil
}

// specFromArgs reads back what MachineArgs wrote.
func specFromArgs(args []string) (s MachineSpec, ok bool) {
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--rig":
			s.Rig = args[i+1]
		case "--interval":
			s.Interval = args[i+1]
		}
	}
	return s, s.Rig != "" && s.Interval != ""
}

// Asked is what the service manager says of an old per-repo service.
type Asked struct {
	CanRun bool
	// Stop holds the commands, as argument vectors, that stop the service and
	// keep it off. It is set also when the question fails.
	Stop [][]string
}

// Machine manages the one service for the whole machine. The launchd and
// systemd platforms implement it; assert p.(Machine).
type Machine interface {
	// InstallMachine writes, enables and starts the service, replacing a
	// running one.
	InstallMachine(ctx context.Context, s MachineSpec, env Env) error
	StopMachine(ctx context.Context, env Env) error
	DisableMachine(ctx context.Context, env Env) error
	StatusMachine(ctx context.Context, env Env) (Status, error)
	// AskOld asks whether the old service of this label or unit name can run.
	// timers are the ones its reader found. It changes nothing.
	AskOld(ctx context.Context, name string, timers []string, env Env) (Asked, error)
	// InstalledMachine is what the written service file says, or false.
	InstalledMachine(env Env) (MachineSpec, bool)
	// RemoveMachine deletes the service file only; disable the service first.
	RemoveMachine(ctx context.Context, env Env) error
}

var (
	_ Machine = launchd{}
	_ Machine = systemd{}
)
