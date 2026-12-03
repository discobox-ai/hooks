package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/discobox-ai/hooks/pkg/api/model"
	"github.com/discobox-ai/hooks/pkg/client"
	idpkg "github.com/discobox-ai/x/id"
	"github.com/spf13/cobra"
)

// preCommitHookMarker identifies a Git pre-commit hook written by
// install-pre-commit. A hook file without it belongs to someone else.
const preCommitHookMarker = "# discobox-hooks: generated pre-commit hook"

// preCommitChainLine is the line that runs the gate from a hook another tool
// owns.
const preCommitChainLine = "discobox-hooks pre-commit || exit $?"

const noVerifyHint = "to commit without running the hooks, use git commit --no-verify"

var errPreCommitFailed = errors.New("pre-commit hooks failed")

func (a *app) newPreCommitCommand() *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "pre-commit",
		Short: "Run the pre-commit hooks for the commit being made, and fail if one fails",
		Long: `Run the pre-commit hooks for the commit being made, through this session's
hook daemon, and wait for them. The Git pre-commit hook written by
install-pre-commit runs this command.

Every pre-commit hook whose pattern matches a staged path, or that has no
pattern, runs once in the working tree. DISCOBOX_CHANGED_FILES lists the staged
paths and DISCOBOX_INDEX_TREE names the tree of exactly what is staged. The
command exits non-zero, failing the commit, when a hook fails, the hooks run
out of time, or the daemon cannot be reached.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runPreCommit(cmd, timeout)
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "how long the pre-commit hooks may run")
	return cmd
}

func (a *app) runPreCommit(cmd *cobra.Command, timeout time.Duration) error {
	ctx := cmd.Context()
	stderr := cmd.ErrOrStderr()
	paths, err := a.sessionPaths(ctx)
	if err != nil {
		return preCommitError(err)
	}
	// Git runs the hook with the index being committed in GIT_INDEX_FILE (a
	// temporary one under commit -a or commit <paths>); these git calls inherit
	// it, so they see exactly what is committed.
	staged, err := stagedFiles(ctx, paths.RepoRoot)
	if err != nil {
		return preCommitError(fmt.Errorf("list staged files: %w", err))
	}
	tree, err := indexTree(ctx, paths.RepoRoot)
	if err != nil {
		return preCommitError(fmt.Errorf("write the index tree: %w", err))
	}
	if partial, err := partiallyStagedPaths(ctx, paths.RepoRoot, staged); err == nil && len(partial) > 0 {
		fmt.Fprintf(stderr, "warning: these staged files also have unstaged changes, and the hooks see the working tree, not what is committed: %s\n", strings.Join(partial, ", "))
	}

	resp, err := a.waitForPreCommit(ctx, model.PreCommitRequest{StagedFiles: staged, IndexTree: tree}, timeout, stderr)
	if err != nil {
		return preCommitError(err)
	}
	if a.opts.output == "json" {
		if err := writeJSON(cmd.OutOrStdout(), resp); err != nil {
			return err
		}
	} else {
		writePreCommitResult(cmd.OutOrStdout(), resp)
	}
	if !resp.Passed {
		return fmt.Errorf("%w; %s", errPreCommitFailed, noVerifyHint)
	}
	return nil
}

// preCommitError fails the commit when the gate could not run: a gate that
// passes whenever its daemon is down gates nothing.
func preCommitError(err error) error {
	return fmt.Errorf("pre-commit hooks could not run: %w; %s", err, noVerifyHint)
}

// preCommitFinalWait is how long the CLI waits once more, past its own
// deadline, for a gate that reached its deadline to report which hook it
// stopped.
const preCommitFinalWait = 5 * time.Second

// preCommitMaxReconnects bounds consecutive failed requests. Each reconnect
// starts the daemon again if it is gone, so failures in a row mean it cannot
// serve the gate.
const preCommitMaxReconnects = 5

// waitForPreCommit starts the gate and waits for it. The gate ID is chosen
// here, so after a dropped connection the same request reattaches to the
// running gate (or, if the daemon restarted and lost it, starts it again).
func (a *app) waitForPreCommit(ctx context.Context, req model.PreCommitRequest, timeout time.Duration, progress io.Writer) (*client.PreCommitResponse, error) {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	gateID, err := idpkg.New("hkgate")
	if err != nil {
		return nil, err
	}
	req.GateID = gateID
	deadline := time.Now().Add(timeout)
	c, _, err := a.client(ctx)
	if err != nil {
		return nil, fmt.Errorf("reach the hook daemon: %w", err)
	}
	finalWait := false
	failures := 0
	var last *client.PreCommitResponse
	for {
		wait := time.Until(deadline)
		if wait <= 0 {
			if finalWait {
				return nil, fmt.Errorf("pre-commit hooks did not finish within %s%s", timeout, unfinishedHooks(last))
			}
			finalWait = true
			wait = preCommitFinalWait
		}
		resp, err := c.PreCommit(ctx, req, wait)
		if err == nil {
			failures = 0
			if resp.Done {
				return resp, nil
			}
			// The daemon's wait ended before the gate did; wait on it again.
			last = resp
			continue
		}
		failures++
		if !isRetryableCheckWaitError(err) || !time.Now().Before(deadline) || failures > preCommitMaxReconnects {
			return nil, err
		}
		if a.opts.noStart && errors.Is(err, client.ErrNotRunning) {
			// Nothing will start the daemon again.
			return nil, err
		}
		if progress != nil && a.opts.output != "json" {
			fmt.Fprintf(progress, "hook daemon disconnected while running pre-commit hooks; reconnecting: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(checkReconnectDelay):
		}
		if c, _, err = a.client(ctx); err != nil {
			return nil, fmt.Errorf("reconnect to the hook daemon: %w", err)
		}
	}
}

// unfinishedHooks names the hooks a gate had not finished, for an error.
func unfinishedHooks(resp *client.PreCommitResponse) string {
	if resp == nil {
		return ""
	}
	var ids []string
	for _, h := range resp.Hooks {
		if h.Status == model.PreCommitHookPending || h.Status == model.PreCommitHookRunning {
			ids = append(ids, h.HookID)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	return " (unfinished: " + strings.Join(ids, ", ") + ")"
}

func writePreCommitResult(w io.Writer, resp *client.PreCommitResponse) {
	failed := 0
	for _, h := range resp.Hooks {
		if h.Status == model.PreCommitHookSuccess || h.Status == model.PreCommitHookSkipped {
			continue
		}
		if failed > 0 {
			fmt.Fprintln(w)
		}
		failed++
		output := h.Output
		if h.Error != "" {
			output = h.Error + "\n" + output
		}
		writeCheckFailure(w, checkHookOutput{HookID: h.HookID, Type: "pre-commit", Status: "failure", Output: output})
	}
	for _, h := range resp.Hooks {
		if h.Status == model.PreCommitHookSkipped {
			fmt.Fprintf(w, "skipped pre-commit hook %s (%s)\n", h.HookID, h.Reason)
		}
	}
	if resp.TimedOut {
		fmt.Fprintln(w, "pre-commit hooks ran out of time")
	}
	if resp.Passed && len(resp.Hooks) > 0 {
		fmt.Fprintf(w, "pre-commit hooks passed (%d)\n", len(resp.Hooks))
	}
}

// stagedFiles lists the paths the commit changes, deletions included.
func stagedFiles(ctx context.Context, repoRoot string) ([]model.ChangedFile, error) {
	out, err := gitBytes(ctx, repoRoot, "diff", "--cached", "--name-status", "--no-renames", "-z")
	if err != nil {
		return nil, err
	}
	fields := strings.Split(string(out), "\x00")
	files := []model.ChangedFile{}
	for i := 0; i+1 < len(fields); i += 2 {
		status, path := fields[i], fields[i+1]
		if status == "" || path == "" {
			continue
		}
		kind := "modified"
		switch status[0] {
		case 'A':
			kind = "created"
		case 'D':
			kind = "deleted"
		}
		files = append(files, model.ChangedFile{Path: path, Kind: kind})
	}
	return files, nil
}

// partiallyStagedPaths returns the staged paths whose working-tree content
// differs from what is staged.
func partiallyStagedPaths(ctx context.Context, repoRoot string, staged []model.ChangedFile) ([]string, error) {
	if len(staged) == 0 {
		return nil, nil
	}
	out, err := gitBytes(ctx, repoRoot, "diff", "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	unstaged := map[string]bool{}
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			unstaged[p] = true
		}
	}
	var partial []string
	for _, f := range staged {
		if unstaged[f.Path] {
			partial = append(partial, f.Path)
		}
	}
	sort.Strings(partial)
	return partial, nil
}

// indexTree writes the tree of the index being committed (GIT_INDEX_FILE when
// Git set it, else the repository's index) without touching that index. git
// write-tree locks the index it reads to cache the tree in it: run on the real
// one, it fails while any other git process holds index.lock and rewrites the
// index Git is in the middle of committing. So it runs on a private copy.
func indexTree(ctx context.Context, repoRoot string) (string, error) {
	index := os.Getenv("GIT_INDEX_FILE")
	if index == "" {
		var err error
		if index, err = gitText(ctx, repoRoot, "rev-parse", "--path-format=absolute", "--git-path", "index"); err != nil {
			return "", err
		}
	} else if !filepath.IsAbs(index) {
		// The other git commands here run in repoRoot, so they read it from there.
		index = filepath.Join(repoRoot, index)
	}
	dir, err := os.MkdirTemp("", "discobox-hooks-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	private := filepath.Join(dir, "index")
	data, err := os.ReadFile(index)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Nothing was ever staged: git reads a missing index as empty.
	case err != nil:
		return "", fmt.Errorf("read the index: %w", err)
	default:
		if err := os.WriteFile(private, data, 0o600); err != nil {
			return "", err
		}
	}
	out, err := gitBytesEnv(ctx, repoRoot, []string{"GIT_INDEX_FILE=" + private}, "write-tree")
	return strings.TrimSpace(string(out)), err
}

func gitBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return gitBytesEnv(ctx, dir, nil, args...)
}

// gitBytesEnv runs git in dir with env added to this process's environment.
func gitBytesEnv(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func gitText(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitBytes(ctx, dir, args...)
	return strings.TrimSpace(string(out)), err
}

func (a *app) newInstallPreCommitCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "install-pre-commit",
		Short: "Install a Git pre-commit hook that runs the pre-commit hooks",
		Long: `Install a Git pre-commit hook that runs "discobox-hooks pre-commit", so a
commit fails when a pre-commit hook fails. The hook is written where Git looks
for it, following core.hooksPath, and is shared by every worktree of the
repository. It holds no session: each commit uses the session its committer's
environment resolves to.

An existing pre-commit hook that this command did not write is left alone; add
the line "` + preCommitChainLine + `" to it instead. Running the command again
rewrites its own hook, updating the recorded executable path.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := a.repoRootPath(cmd.Context())
			if err != nil {
				return err
			}
			path, err := gitPreCommitHookPath(cmd.Context(), root)
			if err != nil {
				return err
			}
			exe, err := os.Executable()
			if err != nil {
				return fmt.Errorf("find this executable: %w", err)
			}
			if resolved, err := filepath.EvalSymlinks(exe); err == nil {
				exe = resolved
			}
			if err := installPreCommitHook(path, exe); err != nil {
				return err
			}
			tracked := hookPathInWorkTree(cmd.Context(), root, path)
			if a.opts.output == "json" {
				return writeJSON(cmd.OutOrStdout(), map[string]any{"installed": true, "path": path, "executable": exe, "in_work_tree": tracked})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "installed pre-commit hook at %s\n", path)
			if tracked {
				fmt.Fprintf(cmd.OutOrStdout(), "note: core.hooksPath is inside the work tree, so this hook is a file you can commit\n")
			}
			return nil
		},
	}
}

func (a *app) newUninstallPreCommitCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall-pre-commit",
		Short: "Remove the Git pre-commit hook written by install-pre-commit",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := a.repoRootPath(cmd.Context())
			if err != nil {
				return err
			}
			path, err := gitPreCommitHookPath(cmd.Context(), root)
			if err != nil {
				return err
			}
			removed, err := uninstallPreCommitHook(path)
			if err != nil {
				return err
			}
			if a.opts.output == "json" {
				return writeJSON(cmd.OutOrStdout(), map[string]any{"removed": removed, "path": path})
			}
			if !removed {
				fmt.Fprintf(cmd.OutOrStdout(), "no pre-commit hook installed at %s\n", path)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "removed pre-commit hook at %s\n", path)
			return nil
		},
	}
}

// repoRootPath resolves the repository root the way sessionPaths does.
func (a *app) repoRootPath(ctx context.Context) (string, error) {
	paths, err := a.sessionPaths(ctx)
	if err != nil {
		return "", err
	}
	return paths.RepoRoot, nil
}

// gitPreCommitHookPath returns where Git looks for the repository's
// pre-commit hook. It follows core.hooksPath, and every worktree shares it.
func gitPreCommitHookPath(ctx context.Context, repoRoot string) (string, error) {
	path, err := gitText(ctx, repoRoot, "rev-parse", "--git-path", "hooks/pre-commit")
	if err != nil {
		return "", fmt.Errorf("find the Git hooks directory: %w", err)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(repoRoot, path)
	}
	return filepath.Clean(path), nil
}

// hookPathInWorkTree reports whether the hook lives in the work tree rather
// than in the Git directory (core.hooksPath pointing at a tracked directory).
func hookPathInWorkTree(ctx context.Context, repoRoot, hookPath string) bool {
	if !pathWithin(repoRoot, hookPath) {
		return false
	}
	gitDir, err := gitText(ctx, repoRoot, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return false
	}
	return !pathWithin(gitDir, hookPath)
}

func pathWithin(dir, path string) bool {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if resolved, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		path = filepath.Join(resolved, filepath.Base(path))
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// preCommitHookScript is the Git hook install-pre-commit writes. It only finds
// the executable and runs the gate; status and results stay with the daemon.
// Git for Windows runs hooks through its own sh, so it is POSIX sh everywhere.
func preCommitHookScript(exe string) string {
	return "#!/bin/sh\n" +
		preCommitHookMarker + "; reinstall with: discobox-hooks install-pre-commit\n" +
		"bin=" + shellQuote(filepath.ToSlash(exe)) + "\n" +
		`if [ -x "$bin" ]; then exec "$bin" pre-commit; fi` + "\n" +
		`if command -v discobox-hooks >/dev/null 2>&1; then exec discobox-hooks pre-commit; fi` + "\n" +
		`echo "discobox-hooks: $bin is gone and discobox-hooks is not on PATH; reinstall with discobox-hooks install-pre-commit, or commit with git commit --no-verify" >&2` + "\n" +
		"exit 1\n"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// installPreCommitHook writes the hook at path, refusing to replace a hook it
// did not write.
func installPreCommitHook(path, exe string) error {
	if existing, err := os.ReadFile(path); err == nil {
		if !bytes.Contains(existing, []byte(preCommitHookMarker)) {
			return fmt.Errorf("a pre-commit hook not written by discobox-hooks already exists at %s; it was left unchanged. To run the discobox pre-commit hooks from it, add this line to it:\n\n    %s", path, preCommitChainLine)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", path, err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pre-commit-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.WriteString(preCommitHookScript(exe)); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o755); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// uninstallPreCommitHook removes the hook at path if install-pre-commit wrote
// it, and reports whether there was one to remove.
func uninstallPreCommitHook(path string) (bool, error) {
	existing, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	if !bytes.Contains(existing, []byte(preCommitHookMarker)) {
		return false, fmt.Errorf("the pre-commit hook at %s was not written by discobox-hooks; it was left unchanged", path)
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	return true, nil
}
