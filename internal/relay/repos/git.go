package repos

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// gitTimeout is the limit of every git run.
var gitTimeout = 10 * time.Second

// git runs git and returns what it printed, without the final newline.
func git(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	// An inherited variable would point git at another repository.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool {
		k, _, _ := strings.Cut(v, "=")
		return k == "GIT_DIR" || k == "GIT_COMMON_DIR" || k == "GIT_WORK_TREE"
	})
	cmd.WaitDelay = time.Second // a child may hold the output after the kill
	out, err := cmd.Output()
	// A git that exited 0 did not fail because a child of it holds the output.
	if err != nil &&
		!(errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success()) {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("git %q: %w", args, errors.Join(err, ctx.Err()))
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}

// PathFor is the path to give rig for the repository at commonDir: old, if it
// still belongs to it, else the main worktree, else commonDir itself, which rig
// accepts for a bare repository.
func PathFor(ctx context.Context, commonDir, old string) (string, error) {
	if old != "" && belongs(ctx, old, commonDir) {
		return old, nil
	}
	list, err := git(ctx, "--git-dir="+commonDir, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	// The first entry is the main worktree, or the git directory if there is
	// none or git cannot tell, as for a submodule.
	// Not -z, which git before 2.36 refuses: a path with a newline then fails
	// the checks below and commonDir is used.
	fields := strings.Split(list, "\n")
	first, ok := strings.CutPrefix(fields[0], "worktree ")
	if !ok || len(fields) > 1 && fields[1] == "bare" {
		return commonDir, nil
	}
	if isWorktreeOf(ctx, first, commonDir) {
		return first, nil
	}
	// A submodule names its worktree in core.worktree.
	if wt, err := git(ctx, "--git-dir="+commonDir, "config", "core.worktree"); err == nil {
		if !filepath.IsAbs(wt) {
			wt = filepath.Join(commonDir, wt)
		}
		if isWorktreeOf(ctx, wt, commonDir) {
			return filepath.Clean(wt), nil
		}
	}
	return commonDir, nil
}

// belongs says whether git, run at path, finds the git directory commonDir.
func belongs(ctx context.Context, path, commonDir string) bool {
	c, err := git(ctx, "-C", path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	return err == nil && sameFile(c, commonDir)
}

// isWorktreeOf says whether path is the top of a worktree of commonDir.
func isWorktreeOf(ctx context.Context, path, commonDir string) bool {
	top, err := git(ctx, "-C", path, "rev-parse", "--show-toplevel")
	return err == nil && sameFile(top, path) && belongs(ctx, path, commonDir)
}

func sameFile(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}
