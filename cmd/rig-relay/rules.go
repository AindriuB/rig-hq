package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
)

var errNoRule = errors.New("no such rule; nothing changed")

// machinePath is machine.json in the folder of the config file.
func machinePath(c common) (string, error) {
	cfg, err := configPath(c)
	if err != nil {
		return "", err
	}
	if cfg == "" {
		return "", errors.New("no default config folder; give --config")
	}
	return canonicalPath(filepath.Join(filepath.Dir(cfg), "machine.json"))
}

// ruleCmd is allow and deny: action is one of machine's rule actions.
func ruleCmd(action string, args []string, stderr io.Writer) int {
	var c common
	var team string
	var remove bool
	fs := newFlags(action, stderr)
	fs.StringVar(&c.config, "config", "", "config file")
	fs.BoolVar(&remove, "remove", false, "delete the rule")
	if action == machine.ActionAllow {
		fs.StringVar(&c.server, "server", "", "rig-hq server URL")
		fs.StringVar(&team, "team", "", "team")
	}
	// The pattern may stand before the flags, which flag.Parse stops at.
	var patterns []string
	for {
		if err := fs.Parse(args); err != nil {
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		patterns, args = append(patterns, fs.Arg(0)), fs.Args()[1:]
	}
	fail := func(code int, err error) int {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return code
	}
	if len(patterns) != 1 {
		return fail(2, fmt.Errorf("%s takes one pattern", action))
	}
	match := patterns[0]
	if _, err := machine.ParsePattern(match); err != nil {
		return fail(2, err)
	}
	server := ""
	if action == machine.ActionAllow {
		if c.server == "" || team == "" {
			return fail(2, errors.New("allow needs --server and --team"))
		}
		var err error
		if server, err = relayconf.NormaliseServer(c.server); err != nil {
			return fail(2, fmt.Errorf("server: %w", err))
		}
	}
	path, err := machinePath(c)
	if err != nil {
		return fail(2, err)
	}
	err = machine.Update(path, func(f *machine.File) error {
		switch {
		case remove:
			found, err := f.Remove(action, match, server)
			if err == nil && !found {
				err = errNoRule
			}
			return err
		case action == machine.ActionAllow:
			return f.Allow(match, server, team)
		}
		return f.Deny(match)
	})
	if err != nil {
		return fail(1, err)
	}
	return 0
}
