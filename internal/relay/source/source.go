// Package source reads the local clone for the relay: rig's event feed, its
// workflow, and the repository's identity. Every subprocess is run as an
// argument vector, never through a shell.
package source

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
	"github.com/AindriuB/rig-hq/internal/workflowdef"
)

// defaultLimit stops a git or rig run other than a scan.
const defaultLimit = 10 * time.Second

// ErrFormat marks an event line whose format is not 1.
var ErrFormat = errors.New("unsupported rig events line format")

// Item is one event of the feed. Task is "" for a repository note. Event is the
// event member exactly as rig printed it.
type Item struct {
	Task    string
	EventID string
	Event   json.RawMessage
}

// Runner runs rig and git against one clone.
type Runner struct {
	Bin    string    // "" means "rig" on PATH
	Repo   string    // the clone directory
	Stderr io.Writer // receives every rig stderr line as it arrives; may be nil
	Remote string    // the git remote for the repo key; "" means origin
	// IdleLimit is how long a scan's rig may print nothing; 0 means 60 s.
	IdleLimit time.Duration
	// Slots, if set, is taken by every rig run; git runs take none.
	Slots *Slots
	// Limit stops a git or rig run other than a scan; 0 means 10 s. A rig
	// run's time starts when it has its slot.
	Limit time.Duration
}

func (r Runner) bin() string {
	if r.Bin == "" {
		return "rig"
	}
	return r.Bin
}

// lineTap forwards written bytes to w and remembers the last non-empty line.
type lineTap struct {
	mu   sync.Mutex
	w    io.Writer
	part []byte
	last string
}

func (t *lineTap) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.w != nil {
		_, _ = t.w.Write(p)
	}
	t.part = append(t.part, p...)
	for {
		i := bytes.IndexByte(t.part, '\n')
		if i < 0 {
			break
		}
		if s := strings.TrimSpace(string(t.part[:i])); s != "" {
			t.last = s
		}
		t.part = t.part[i+1:]
	}
	return len(p), nil
}

func (t *lineTap) lastLine() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := strings.TrimSpace(string(t.part)); s != "" {
		return s
	}
	return t.last
}

type wireLine struct {
	Format int             `json:"format"`
	Event  json.RawMessage `json:"event"`
	Task   *struct {
		ID string `json:"id"`
	} `json:"task"`
}

func parseLine(line []byte) (Item, error) {
	var w wireLine
	if err := json.Unmarshal(line, &w); err != nil {
		return Item{}, fmt.Errorf("not a JSON object: %v", err)
	}
	if w.Format != 1 {
		return Item{}, fmt.Errorf("format %d: %w", w.Format, ErrFormat)
	}
	ev := bytes.TrimSpace(w.Event)
	if len(ev) == 0 || ev[0] != '{' {
		return Item{}, errors.New("no event object")
	}
	var id struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(ev, &id); err != nil {
		return Item{}, fmt.Errorf("bad event: %v", err)
	}
	it := Item{EventID: id.ID, Event: ev}
	if w.Task != nil {
		it.Task = w.Task.ID
	}
	return it, nil
}

// Scan runs one `rig events --json` scan from cursorFile and calls fn for each
// item in order. It stops rig and returns the error when fn fails or a line is
// malformed.
func (r Runner) Scan(ctx context.Context, cursorFile string, fromStart bool, fn func(Item) error) error {
	args := []string{"events", "--json", "--cursor-file", cursorFile, "--repo", r.Repo}
	if fromStart {
		args = append(args, "--from-start")
	}
	release, err := r.Slots.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.bin(), args...)
	// A wrapper that does not exec leaves a grandchild holding the pipes after
	// the kill; WaitDelay makes Wait force-close them instead of hanging.
	cmd.WaitDelay = time.Second
	tap := &lineTap{w: r.Stderr}
	limit := r.IdleLimit
	if limit == 0 {
		limit = defaultIdleLimit
	}
	quiet := &idle{limit: limit, stop: cancel}
	cmd.Stderr = idleWriter{tap, quiet}
	hung := func() error {
		return fmt.Errorf("rig events: printed nothing for %s; stopped", limit)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start rig: %w", err)
	}
	loopErr := func() error {
		br := bufio.NewReaderSize(idleReader{out, quiet}, 64*1024)
		for n := 1; ; n++ {
			line, rerr := br.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				it, perr := parseLine(line)
				if perr != nil {
					return fmt.Errorf("rig events line %d: %w", n, perr)
				}
				if ferr := fn(it); ferr != nil {
					return ferr
				}
			}
			if rerr == io.EOF {
				return nil
			}
			if rerr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("read rig events: %w", rerr)
			}
		}
	}()
	if loopErr != nil {
		cancel()
		_ = cmd.Wait()
		if quiet.hasFired() {
			return hung()
		}
		return loopErr
	}
	// rig may close its output and not exit.
	quiet.arm()
	werr := cmd.Wait()
	quiet.disarm()
	if quiet.hasFired() {
		return hung()
	}
	if werr != nil &&
		!(errors.Is(werr, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success()) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if l := tap.lastLine(); l != "" {
			return fmt.Errorf("rig events: %v: %s", werr, l)
		}
		return fmt.Errorf("rig events: %w", werr)
	}
	return nil
}

// WorkflowInfo is what rig workflow show says; Path is "" for a preset.
type WorkflowInfo struct {
	Name, Path, Reason string
	Preset             string
	Version            int
	Definition         json.RawMessage
}

// Workflow returns the workflow name and version rig reports, and the
// declared definition in its canonical encoding. A definition rig does not
// give or that workflowdef refuses is nil with a short reason; it is never an
// error, only the name and version are required.
func (r Runner) Workflow(ctx context.Context) (name string, version int, definition json.RawMessage, reason string, err error) {
	w, err := r.WorkflowRead(ctx)
	return w.Name, w.Version, w.Definition, w.Reason, err
}

// WorkflowRead is Workflow with the path of the workflow file.
func (r Runner) WorkflowRead(ctx context.Context) (WorkflowInfo, error) {
	out, _, err := r.rig(ctx, "workflow", "show", "--json", "--repo", r.Repo)
	if err != nil {
		return WorkflowInfo{}, err
	}
	var v struct {
		Workflow struct {
			Name    string `json:"name"`
			Version int    `json:"version"`
		} `json:"workflow"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return WorkflowInfo{}, fmt.Errorf("rig workflow show: %w", err)
	}
	if v.Workflow.Name == "" || v.Workflow.Version < 1 {
		return WorkflowInfo{}, fmt.Errorf("rig workflow show: name %q version %d is not a workflow", v.Workflow.Name, v.Workflow.Version)
	}
	// A "source" of another shape names no file.
	var src struct {
		Source struct {
			Path   string `json:"path"`
			Preset string `json:"preset"`
		} `json:"source"`
	}
	_ = json.Unmarshal(out, &src)
	def, reason := definitionOf(out)
	return WorkflowInfo{Name: v.Workflow.Name, Path: src.Source.Path, Preset: src.Source.Preset, Reason: reason, Version: v.Workflow.Version, Definition: def}, nil
}

func definitionOf(out []byte) (json.RawMessage, string) {
	var v struct {
		Workflow struct {
			Initial     string `json:"initial"`
			Transitions []struct {
				From []string `json:"from"`
				To   string   `json:"to"`
			} `json:"transitions"`
			States map[string]struct {
				Final bool `json:"final"`
			} `json:"states"`
		} `json:"workflow"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, "unreadable definition: " + err.Error()
	}
	if strings.HasPrefix(v.Workflow.Initial, "$") {
		return nil, "initial state is a pseudo-state"
	}
	d := workflowdef.Definition{Initial: v.Workflow.Initial, Transitions: []workflowdef.Transition{}, Final: []string{}}
	for _, t := range v.Workflow.Transitions {
		// rig's $ names are pseudo-states (e.g. $previous), never real ones.
		if strings.HasPrefix(t.To, "$") {
			continue
		}
		from := []string{}
		for _, f := range t.From {
			if !strings.HasPrefix(f, "$") {
				from = append(from, f)
			}
		}
		if len(from) == 0 && len(t.From) > 0 {
			continue
		}
		d.Transitions = append(d.Transitions, workflowdef.Transition{From: from, To: t.To})
	}
	for n, st := range v.Workflow.States {
		if st.Final && !strings.HasPrefix(n, "$") {
			d.Final = append(d.Final, n)
		}
	}
	enc, err := d.Encode()
	if err != nil {
		return nil, err.Error()
	}
	return enc, ""
}

// RepoKey derives the repo key from the clone's chosen remote (origin by default).
func (r Runner) RepoKey(ctx context.Context) (string, error) {
	name := r.Remote
	if name == "" {
		name = "origin"
	}
	out, err := r.run(ctx, "git", "-C", r.Repo, "remote", "get-url", name)
	if err != nil {
		return "", fmt.Errorf("%s remote: %w", redactURL(name), err)
	}
	return RepoKey(string(out))
}

// ErrNoRemote means the clone has no git remote.
var ErrNoRemote = errors.New("no git remote in this clone; add one or give --remote")

// ErrAmbiguousRemote means there is no origin and several other remotes.
var ErrAmbiguousRemote = errors.New("no origin remote and several others; choose one with --remote")

// ResolveRemote picks the remote the repo key comes from: explicit if set (it
// must exist), else origin, else the only remote.
func ResolveRemote(ctx context.Context, repo, explicit string) (string, error) {
	r := Runner{Repo: repo}
	out, err := r.run(ctx, "git", "-C", repo, "remote")
	if err != nil {
		return "", err
	}
	return SelectRemote(strings.Fields(string(out)), explicit)
}

// SelectRemote applies the same precedence to an explicit or saved choice.
func SelectRemote(names []string, explicit string) (string, error) {
	if explicit != "" && slices.Contains(names, explicit) {
		return explicit, nil
	}
	if explicit == "" {
		switch {
		case len(names) == 0:
			return "", ErrNoRemote
		case len(names) == 1:
			return names[0], nil
		case slices.Contains(names, "origin"):
			return "origin", nil
		}
	}
	shown := make([]string, len(names))
	for i, n := range names {
		shown[i] = redactURL(n)
	}
	if explicit != "" {
		return "", fmt.Errorf("--remote %q is not a remote of this clone (remotes: %s)", redactURL(explicit), strings.Join(shown, ", "))
	}
	return "", fmt.Errorf("%w (remotes: %s)", ErrAmbiguousRemote, strings.Join(shown, ", "))
}

// CommonDir returns the absolute git common directory of the clone.
func (r Runner) CommonDir(ctx context.Context) (string, error) {
	out, err := r.run(ctx, "git", "-C", r.Repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// rig runs one rig command in a slot; at is when it got the slot.
func (r Runner) rig(ctx context.Context, args ...string) (out []byte, at time.Time, err error) {
	release, err := r.Slots.acquire(ctx)
	if err != nil {
		return nil, at, err
	}
	defer release()
	at = time.Now().UTC()
	out, err = r.run(ctx, r.bin(), args...)
	return out, at, err
}

func (r Runner) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return r.runEnv(ctx, nil, name, args...)
}

// runEnv is run with the environment env; nil is this process's.
func (r Runner) runEnv(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	limit := r.Limit
	if limit == 0 {
		limit = defaultLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.WaitDelay = time.Second // as in Scan, so a child holding the pipes cannot outlast ctx
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ps := cmd.ProcessState; ps != nil {
		AddCPU(ctx, ps.UserTime()+ps.SystemTime())
	}
	// As in Scan: a command that exited 0 did not fail because a child of it holds the pipes.
	if err != nil &&
		!(errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success()) {
		if l := redactText(strings.TrimSpace(stderr.String())); l != "" {
			return nil, fmt.Errorf("%s %s: %v: %s", name, args[0], err, l)
		}
		return nil, fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return out, nil
}

// RepoKey normalises a remote URL to host/path, as rig does: ssh, scp-like,
// git and https forms of one remote give one key. A local path is an error.
func RepoKey(remote string) (string, error) {
	remote = strings.TrimSpace(remote)
	var host, path string
	if _, rest, ok := strings.Cut(remote, "://"); ok {
		// As rig: a password stands before an '@', so one after the host means
		// the URL was cut inside it, at an unencoded '/', '?' or '#'.
		if i := strings.IndexAny(rest, "/?#"); i >= 0 && strings.Contains(rest[i:], "@") {
			return "", fmt.Errorf("remote %q has no repo key: it names no host and path", redactURL(remote))
		}
		u, err := url.Parse(remote)
		if err != nil {
			// url's own error quotes the URL, password included.
			return "", fmt.Errorf("remote %q has no repo key: not a valid URL", redactURL(remote))
		}
		host, path = u.Hostname(), u.Path
	} else {
		h, p, ok := strings.Cut(remote, ":")
		if ok && !strings.ContainsAny(h, `/\`) {
			if i := strings.LastIndex(h, "@"); i >= 0 {
				h = h[i+1:]
			}
			if len(h) >= 2 { // not a Windows drive letter, C:\repo
				host, path = h, p
			}
		}
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	path = strings.Trim(path, "/")
	// An '@' left in the path is the rest of a password with an unencoded '/'.
	if host == "" || path == "" || strings.Contains(path, "@") {
		return "", fmt.Errorf("remote %q has no repo key: it names no host and path", redactURL(remote))
	}
	return strings.ToLower(host) + "/" + path, nil
}

// ReviewHeads sends only request fingerprints and local branch tips. Rig
// resolves the configured task branch even when another branch is checked out.
func (r Runner) ReviewHeads(ctx context.Context) ([]reviewhead.Observation, error) {
	raw, at, err := r.rig(ctx, "task", "list", "--all", "--format", "json", "--repo", r.Repo)
	if err != nil {
		return nil, err
	}
	return parseReviewHeads(raw, at)
}

func parseReviewHeads(raw []byte, at time.Time) ([]reviewhead.Observation, error) {
	var tasks []struct {
		ID, RecordedState, HeadSha string
		Fields                     map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &tasks); err != nil {
		return nil, err
	}
	var out []reviewhead.Observation
	for _, task := range tasks {
		var request string
		var req struct {
			V           int
			Task, State string
		}
		if json.Unmarshal(task.Fields["reviewRequest"], &request) != nil || request == "" || json.Unmarshal([]byte(request), &req) != nil || req.V != 1 || req.Task != task.ID || req.State != task.RecordedState {
			continue
		}
		o := reviewhead.Observation{Task: task.ID, RequestHash: fmt.Sprintf("%x", sha256.Sum256([]byte(request))), SHA: task.HeadSha, ObservedAt: at}
		if o.Valid(at) {
			out = append(out, o)
		}
	}
	return out, nil
}

// WorkflowChecks uses Rig's side-effect-free check. The relay never runs
// workflow commands or forwards their arguments.
func (r Runner) WorkflowChecks(ctx context.Context) ([]workflowcheck.Observation, error) {
	raw, at, err := r.rig(ctx, "next", "--json", "--repo", r.Repo)
	if err != nil {
		return nil, err
	}
	return workflowcheck.Parse(raw, at)
}
