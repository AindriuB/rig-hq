// Package migrate reads the per-repo relay services that the one machine
// service replaces, and says which can still run. It changes nothing, makes no
// request and reads no login.
package migrate

import "github.com/AindriuB/rig-hq/internal/relay/machine"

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
	// the service sends. It is set for every wrapped service, for one whose
	// program could not be seen and for one whose file is not as install writes
	// it. A caller must not assume that false means nothing else on the machine
	// sends for the repo.
	Partial bool
	// Mention means that no relay command was read: the file only names
	// rig-relay.
	Mention bool
	// RepoUnread means that the repo of some command was not read.
	RepoUnread bool
	// Unread means that the file could not be read or parsed, and no relay
	// command was taken from it.
	Unread bool
	// passedOver is a file that could not be read or parsed and that row 12
	// does not cover: Look does not name it.
	passedOver bool
}

// Understood reports whether the service is one as install writes it.
func (s Service) Understood() bool { return len(s.Problems) == 0 }

// Kept holds the settings of one command that are known for sure. A "" or
// false one was not there, or is named in Lost.
type Kept struct {
	Store               machine.Store
	Remote, Environment string
	// Config is the --config written out in a command that is not read in full;
	// the file is not opened.
	Config      string
	ReviewHeads bool
	// Lost names what the command had, or may have had, that cannot be given.
	Lost []string
}

// Pair is a repo and the server it is sent to. In a service left alone either
// may be "", when that half was not read.
type Pair struct{ Repo, Server string }
