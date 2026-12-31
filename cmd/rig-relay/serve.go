package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
)

// serveCmd is the one service: it sends every repo the rules allow. config.json
// is read and never written.
func serveCmd(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) int {
	fs := newFlags("serve", stderr)
	var c common
	fs.StringVar(&c.config, "config", "", "config file")
	rigBin := fs.String("rig", "", "path to the rig binary")
	interval := fs.String("interval", "", "time between scans")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "rig-relay: serve: unexpected argument")
		return 2
	}
	// Each pair takes its server from the rules; loadConf only needs one to be set.
	c.server = "http://localhost"
	cfg, code := loadConf(c, relayconf.Overrides{Rig: *rigBin, Interval: *interval}, getenv, stderr)
	if code != 0 {
		return code
	}
	path, confPath, err := settingsPaths(c)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 2
	}
	if err := unsetGitDir(); err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 1
	}
	err = multi.Run(ctx, multi.Config{
		MachinePath: path, ConfigPath: confPath, Rig: cfg.Rig, Interval: cfg.Interval, Environment: cfg.Environment, Version: version,
		MaxEvents: cfg.MaxEvents, MaxBytes: cfg.MaxBytes, CheckEvery: workflowCheckEvery,
		Log: slog.New(slog.NewTextHandler(stderr, nil)), Stderr: stderr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 1
	}
	return 0
}

// newIDCmd gives a moved or copied clone, which serve holds, an id of its own.
func newIDCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("new-id", stderr)
	var c common
	fs.StringVar(&c.config, "config", "", "config file")
	repo := fs.String("repo", ".", "the clone that gets a new id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "rig-relay: new-id: unexpected argument")
		return 2
	}
	path, confPath, err := settingsPaths(c)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 2
	}
	if err := unsetGitDir(); err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 1
	}
	done, err := multi.NewID(ctx, path, confPath, *repo)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: new-id: %v\n", err)
		return 1
	}
	// A running serve then looks at its held pairs at once.
	loginChanged(c, stderr, nil)
	fmt.Fprintf(stdout, "%s has an id of its own now: %s\n", done.Folder, done.ID)
	for _, note := range done.Notes {
		fmt.Fprintln(stdout, note)
	}
	return 0
}

// settingsPaths are machine.json and config.json.
func settingsPaths(c common) (machineFile, configFile string, err error) {
	if machineFile, err = machinePath(c); err != nil {
		return "", "", err
	}
	configFile, err = configPath(c)
	return machineFile, configFile, err
}

// unsetGitDir removes what an inherited environment would use to point git and
// rig at one repository for all.
func unsetGitDir() error {
	for _, k := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE"} {
		if err := os.Unsetenv(k); err != nil {
			return err
		}
	}
	return nil
}
