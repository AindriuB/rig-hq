package migrate

import (
	"context"
	"errors"

	"github.com/AindriuB/rig-hq/internal/relay/install"
)

// Standing is whether an old service can still run.
type Standing int

const (
	// CannotRun is a service that nothing starts.
	CannotRun Standing = iota
	CanRun
	// CannotTell counts as one that can run wherever a relay must not be sent
	// twice.
	CannotTell
	// Mentions is a file that only names rig-relay: no relay command was read.
	Mentions
)

// Old is an old service and how it stands.
type Old struct {
	Service
	// Kept[i] is what the command of Pairs[i] had that install can be given
	// again.
	Kept     []Kept
	Standing Standing
	// Err says why it cannot be told.
	Err error
	// Stop holds the commands that stop it and keep it off.
	Stop [][]string
}

// Manager is the question to the service manager; install.Machine has it.
type Manager interface {
	AskOld(ctx context.Context, name string, timers []string, env install.Env) (install.Asked, error)
}

// Look reads the old services of goos and asks m about each that runs a relay,
// by its own label or unit. It fails when the service files cannot be read.
func Look(ctx context.Context, goos string, env install.Env, m Manager) ([]Old, error) {
	services, kept, err := find(ctx, goos, env, nil)
	if err != nil {
		return nil, err
	}
	var out []Old
	for i, s := range services {
		if s.passedOver {
			continue
		}
		o := Old{Service: s, Kept: kept[i], Standing: Mentions}
		switch {
		case s.Mention:
		case s.Name == "":
			o.Standing, o.Err = CannotTell, errors.New("it has no label to ask for")
			o.Stop = [][]string{{"mv", s.File, s.File + ".off"}}
		default:
			asked, err := m.AskOld(ctx, s.Name, s.Timers, env)
			o.Standing, o.Err, o.Stop = CannotRun, err, asked.Stop
			switch {
			case err != nil:
				o.Standing = CannotTell
			case asked.CanRun:
				o.Standing = CanRun
			}
		}
		out = append(out, o)
	}
	return out, nil
}
