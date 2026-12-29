// Package migrate reads, stops, backs up and restores the per-repo relay
// services that the one machine service replaces. It makes no request and reads
// no login.
package migrate

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
)

// Service is one old per-repo service, as `rig-relay run` would resolve it.
type Service struct {
	File   string // the plist or service unit
	Name   string // launchd label or systemd unit
	Timers []string
	// TimerFiles holds the file of each of Timers.
	TimerFiles []string

	Repo, Server      string
	Store             machine.Store
	Account           string
	Remote            string
	Environment       string
	EnvironmentSource string
	Rig               string
	Config            string
	ReviewHeads       bool
	WorkflowChecks    bool
	// NotKept lists the options that are understood and not carried over.
	NotKept []string
	// Problems says why the service is not understood; it is then left alone.
	Problems []string

	// Pairs holds the pairs that could be read. Repo and Server are those of the
	// first command only. In a wrapped service a pair is only what is written
	// out in its text, which is not run: a caller must not assume that the
	// service sends it, that it sends nothing else, or that a "" half means no
	// repo or server.
	Pairs []Pair
	// Partial means something was not read, so Pairs must not be taken as all
	// the service sends. It is set for every wrapped service, and for one whose
	// program could not be seen. A caller must not
	// assume that false means nothing else on the machine sends for the repo.
	Partial bool

	installable bool // the systemd service has an [Install] section
}

// Understood reports whether the service may be moved.
func (s Service) Understood() bool { return len(s.Problems) == 0 }

// Pair is a repo and the server it is sent to. In a service left alone either
// may be "", when that half was not read.
type Pair struct{ Repo, Server string }

// Stop stops and disables the service and its timers. A service that is not
// understood is refused.
func Stop(ctx context.Context, m install.Services, s Service, env install.Env) error {
	if err := s.movable(); err != nil {
		return err
	}
	// Timers first, so that none starts the service again.
	for _, unit := range append(slices.Clone(s.Timers), s.Name) {
		if err := m.DisableService(ctx, unit, env); err != nil {
			return err
		}
	}
	return nil
}

// Start enables and starts the service again. A service a timer runs is left
// to its timer unless it also starts by itself.
func Start(ctx context.Context, m install.Services, s Service, env install.Env) error {
	units := slices.Clone(s.Timers)
	if len(units) == 0 || s.installable {
		units = append(units, s.Name)
	}
	for _, unit := range units {
		if err := m.StartService(ctx, unit, env); err != nil {
			return err
		}
	}
	return nil
}

func (s Service) movable() error {
	if !s.Understood() {
		return fmt.Errorf("%s is left alone: %s", s.File, strings.Join(s.Problems, "; "))
	}
	return nil
}
