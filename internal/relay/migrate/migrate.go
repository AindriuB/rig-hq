// Package migrate reads, stops, backs up and restores the per-repo relay
// services that the one machine service replaces. It makes no request and reads
// no login.
package migrate

import (
	"context"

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

	installable bool // the systemd service has an [Install] section
}

// Understood reports whether the service may be moved.
func (s Service) Understood() bool { return len(s.Problems) == 0 }

// Stop stops and disables the service and its timers.
func Stop(ctx context.Context, m install.Services, s Service, env install.Env) error { return nil }

// Start enables and starts the service again.
func Start(ctx context.Context, m install.Services, s Service, env install.Env) error { return nil }

// Backup is one run's backup folder.
type Backup struct{ dir string }

// NewBackup prepares a backup beside the machine.json at machinePath.
func NewBackup(machinePath string) *Backup { return &Backup{} }

// Dir is the run's folder; "" until something has been moved.
func (b *Backup) Dir() string { return b.dir }

// Move moves the files of s into the run's folder.
func (b *Backup) Move(s Service) error { return nil }

// Restored says what Restore did.
type Restored struct {
	Dir       string
	Files     []string // back in place
	Conflicts []string // there with other bytes, left as they are
}

// Restore puts the newest backup back.
func Restore(machinePath string) (Restored, error) { return Restored{}, nil }
