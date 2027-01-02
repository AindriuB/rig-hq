package multi

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/source"
)

// LoopSpec is what the loop of one clone and server is built from.
type LoopSpec struct {
	Runner    source.Runner // with Repo and Remote set
	CommonDir string
	State     relay.State
	CloneID   string
	RepoKey   string
	Server    string
	Tokens    client.TokenSource
	// Gate is asked before each request; nil sends as asked.
	Gate func(context.Context) (string, error)

	Environment         string
	MaxEvents, MaxBytes int
	Interval            time.Duration
	CheckEvery          time.Duration
	UserAgent           string
	Once, FromStart     bool
	WorkflowChecks      bool
	ReviewHeads         bool
	Log                 *slog.Logger
}

// NewLoop builds the relay loop for one clone and server, as run and serve
// both do. The first cycle rechecks an uncertain workflow source.
func NewLoop(ctx context.Context, s LoopSpec) (*relay.Loop, error) {
	runner, log := s.Runner, s.Log
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	paths := &relay.Paths{CommonDir: s.CommonDir, Home: home}
	before := paths.SettingsStamp()
	started := time.Now()
	wf, err := runner.WorkflowRead(ctx)
	if err != nil {
		return nil, err
	}
	logWorkflow := func(w source.WorkflowInfo) {
		if w.Definition != nil {
			log.Info("workflow", "workflow", w.Name, "version", w.Version, "definition", "prepared")
		} else {
			log.Info("workflow", "workflow", w.Name, "version", w.Version, "definition", "none", "reason", w.Reason)
		}
	}
	logWorkflow(wf)

	loop := &relay.Loop{
		CheckEvery: s.CheckEvery,
		State:      s.State,
		Scanner:    runner,
		Poster: &client.Client{
			BaseURL:   s.Server,
			HTTP:      &http.Client{Timeout: 2 * time.Minute},
			Tokens:    s.Tokens,
			UserAgent: s.UserAgent,
			Gate:      s.Gate,
		},
		Source:    client.Source{Repo: s.RepoKey, Clone: s.CloneID, WorkflowName: wf.Name, WorkflowVersion: wf.Version, Definition: wf.Definition, Environment: s.Environment},
		MaxEvents: s.MaxEvents,
		MaxBytes:  s.MaxBytes,
		Interval:  s.Interval,
		Once:      s.Once,
		FromStart: s.FromStart,
		Log:       log,
	}
	// Older runners can omit the source. Keep a second read when we
	// cannot establish which settings the first response covered.
	stable := wf.Path != "" || wf.Preset != ""
	paths.Workflow = wf.Path
	stamp := paths.SettingsStamp()
	// The external command first tells us which file it read. Recheck if
	// that file may have changed during the command.
	if wf.Path != "" {
		info, err := os.Stat(wf.Path)
		stable = stable && err == nil && info.ModTime().Before(started)
	}
	base := *paths
	base.Workflow = ""
	if stable && base.SettingsStamp() == before {
		loop.PrimeWorkflow(stamp)
	}
	loop.Stamps = paths.Stamps
	loop.ReadWorkflow = func(ctx context.Context) (relay.Workflow, error) {
		w, err := runner.WorkflowRead(ctx)
		if err != nil {
			return relay.Workflow{}, err
		}
		paths.Workflow = w.Path
		if w.Name != wf.Name || w.Version != wf.Version || !bytes.Equal(w.Definition, wf.Definition) {
			logWorkflow(w)
		}
		wf = w
		return relay.Workflow{Name: w.Name, Version: w.Version, Definition: w.Definition}, nil
	}
	if s.WorkflowChecks {
		loop.WorkflowChecks = runner.WorkflowChecks
	}
	if s.ReviewHeads {
		loop.ReviewHeads = runner.ReviewHeads
	}
	return loop, nil
}
