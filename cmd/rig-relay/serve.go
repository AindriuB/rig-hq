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
	path, err := machinePath(c)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 2
	}
	// An inherited variable would point git and rig at one repository for all.
	for _, k := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE"} {
		if err := os.Unsetenv(k); err != nil {
			fmt.Fprintf(stderr, "rig-relay: %v\n", err)
			return 1
		}
	}
	err = multi.Run(ctx, multi.Config{
		MachinePath: path, Rig: cfg.Rig, Interval: cfg.Interval, Environment: cfg.Environment, Version: version,
		MaxEvents: cfg.MaxEvents, MaxBytes: cfg.MaxBytes, CheckEvery: workflowCheckEvery,
		Log: slog.New(slog.NewTextHandler(stderr, nil)), Stderr: stderr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 1
	}
	return 0
}
