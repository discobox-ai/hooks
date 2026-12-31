package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/hooks/pkg/hooklaunch"
	"github.com/discobox-ai/hooks/pkg/hooks"
)

const (
	// ExitCodeStartup is used when the hook process could not be started.
	ExitCodeStartup = 126
	// ExitCodeTimeout is used when the hook context deadline is exceeded.
	ExitCodeTimeout = 124
	// ExitCodeCanceled is used when the hook context is canceled without a deadline.
	ExitCodeCanceled = 130

	defaultOutputSummaryBytes = 64 * 1024
)

// HookDefinition is the subset of a discovered hook definition needed to execute
// a script hook. It intentionally stays independent from parser internals.
type HookDefinition struct {
	ID      string
	Name    string
	Type    string
	Engine  string
	Path    string
	Pattern string
	// ChangedFiles is the hook's changed_files declaration.
	ChangedFiles hooks.ChangedFiles

	// Command is the hook file's path from the hook definition. Relative paths
	// are resolved from RepoRoot by Run, which starts it as hooklaunch.Command
	// says: by path, or through Windows PowerShell for a .ps1 hook on Windows.
	Command string
	// Args are passed to the hook as its arguments. Runner does not invoke a
	// shell to interpret them.
	Args []string
}

// Request describes one hook execution.
type Request struct {
	Hook HookDefinition

	SessionID string
	RepoRoot  string
	Workspace string
	RunID     string

	ChangedFiles []string
	// TempDir is where Run puts the run's changed file lists. Empty means the
	// system's temporary directory.
	TempDir string

	// IndexTree is the tree ID written from the committer's index for a
	// pre-commit gate run, exported as DISCOBOX_INDEX_TREE. It is empty for
	// every other run.
	IndexTree string

	DBPath     string
	SocketPath string

	Timeout time.Duration

	// OutputWriter receives combined stdout/stderr as the process writes it. Runner
	// also captures output in Result.Output for summaries.
	OutputWriter io.Writer

	// Environ is the inherited environment. If nil, os.Environ is used. Values in
	// Env override inherited values, and DISCOBOX_* contract values override both.
	Environ []string
	Env     map[string]string

	// OutputSummaryBytes limits Result.Output. A zero value uses the package default.
	// Negative values keep the full captured output in Result.Output.
	OutputSummaryBytes int
}

// Result is the normalized outcome of one hook process run.
type Result struct {
	Success   bool
	ExitCode  int
	Duration  time.Duration
	Output    string
	Truncated bool

	TimedOut bool
	Canceled bool

	// StartFailed reports that the hook process was not started. Err says why,
	// and the hook produced no output to explain it.
	StartFailed bool
	// ChangedFilesOmitted reports that the hook was started with its changed
	// file list left out of the environment.
	ChangedFilesOmitted bool

	// Err is set for local execution failures such as start, timeout, or
	// cancellation. A hook that starts and exits non-zero reports Success=false and
	// ExitCode with Err left nil.
	Err error
}

// Run executes one script hook from the repository root.
func Run(ctx context.Context, req Request) Result {
	start := time.Now()
	res := Result{}

	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	notStarted := func(err error) Result {
		res.ExitCode = ExitCodeStartup
		res.Err = err
		res.StartFailed = true
		res.Duration = time.Since(start)
		return res
	}

	if req.RepoRoot == "" {
		return notStarted(errors.New("repo root is required"))
	}
	if req.Hook.Command == "" {
		return notStarted(errors.New("hook command is required"))
	}

	list, err := newChangedFileList(req.ChangedFiles)
	if err != nil {
		return notStarted(err)
	}
	// A gate's result decides whether a commit is made, so a pre-commit hook
	// that may still be reading the variables is not run without them.
	if list.omitted && req.Hook.Type == string(hooks.HookTypePreCommit) && req.Hook.ChangedFiles != hooks.ChangedFilesFile {
		return notStarted(fmt.Errorf("%d staged files are too many for the environment, so this pre-commit hook was not started: if it reads %s or %s, change it to read the file named by %s or %s. Then add %q to its front matter",
			len(req.ChangedFiles), envChangedFiles, envChangedFilesJSON, envChangedFilesFile, envChangedFilesJSONFile, "changed_files: "+string(hooks.ChangedFilesFile)))
	}
	removeList, err := list.write(req.TempDir, req.ChangedFiles)
	if err != nil {
		return notStarted(fmt.Errorf("write changed file lists: %w", err))
	}
	defer removeList()
	var output bytes.Buffer
	writer := io.Writer(&output)
	if req.OutputWriter != nil {
		writer = io.MultiWriter(&output, req.OutputWriter)
	}

	if list.omitted {
		fmt.Fprintf(writer, "discobox-hooks: %d changed files are too many for the environment, so %s and %s are unset. Read the list from the file named by %s or %s.\n",
			len(req.ChangedFiles), envChangedFiles, envChangedFilesJSON, envChangedFilesFile, envChangedFilesJSONFile)
	}

	cmdPath := req.Hook.Command
	if !filepath.IsAbs(cmdPath) {
		cmdPath = filepath.Join(req.RepoRoot, cmdPath)
	}

	prog, args := hooklaunch.Command(cmdPath, req.Hook.Args)
	cmd := exec.CommandContext(ctx, prog, args...)
	cmd.Dir = req.RepoRoot
	cmd.Env = buildEnv(req, list)
	cmd.Stdout = writer
	cmd.Stderr = writer
	configureCommandForGroupKill(cmd)

	if err := cmd.Start(); err != nil {
		res.Output, res.Truncated = summarizeOutput(output.String(), req.OutputSummaryBytes)
		return notStarted(err)
	}
	res.ChangedFilesOmitted = list.omitted

	err = cmd.Wait()
	res.Duration = time.Since(start)
	res.Output, res.Truncated = summarizeOutput(output.String(), req.OutputSummaryBytes)

	if ctxErr := ctx.Err(); ctxErr != nil {
		res.Err = ctxErr
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			res.TimedOut = true
			res.ExitCode = ExitCodeTimeout
		} else {
			res.Canceled = true
			res.ExitCode = ExitCodeCanceled
		}
		return res
	}

	if err == nil {
		res.Success = true
		res.ExitCode = 0
		return res
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		res.ExitCode = exitErr.ExitCode()
		return res
	}

	res.ExitCode = ExitCodeStartup
	res.Err = err
	return res
}

// BuildEnv returns the environment of a process that is not started for a
// particular list of changed files, such as a language server. Run builds a
// hook's environment itself.
func BuildEnv(req Request) []string {
	return buildEnv(req, changedFileList{json: "[]"})
}

func buildEnv(req Request, list changedFileList) []string {
	base := req.Environ
	if base == nil {
		base = os.Environ()
	}

	merged := make(map[string]string, len(base)+len(req.Env)+16)
	order := make([]string, 0, len(base)+len(req.Env)+16)
	put := func(k, v string) {
		if _, ok := merged[k]; !ok {
			order = append(order, k)
		}
		merged[k] = v
	}
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok {
			put(k, v)
		}
	}
	for k, v := range req.Env {
		put(k, v)
	}

	workspace := req.Workspace
	if workspace == "" {
		workspace = req.RepoRoot
	}
	omitted := ""
	if list.omitted {
		omitted = "1"
	}
	for _, kv := range [][2]string{
		{"DISCOBOX_SESSION_ID", req.SessionID},
		{"DISCOBOX_REPO_ROOT", req.RepoRoot},
		{"DISCOBOX_WORKSPACE", workspace},
		{"DISCOBOX_HOOK_ID", req.Hook.ID},
		{"DISCOBOX_HOOK_NAME", req.Hook.Name},
		{"DISCOBOX_HOOK_TYPE", req.Hook.Type},
		{"DISCOBOX_HOOK_PATH", req.Hook.Path},
		{"DISCOBOX_HOOK_PATTERN", req.Hook.Pattern},
		{"DISCOBOX_HOOK_RUN_ID", req.RunID},
		{envChangedFiles, list.display},
		{envChangedFilesJSON, list.json},
		{envChangedFilesFile, list.file},
		{envChangedFilesJSONFile, list.jsonFile},
		{envChangedFilesOmitted, omitted},
		{"DISCOBOX_DB_PATH", req.DBPath},
		{"DISCOBOX_SOCKET_PATH", req.SocketPath},
		{"DISCOBOX_INDEX_TREE", req.IndexTree},
	} {
		put(kv[0], kv[1])
	}
	if list.omitted {
		// Unset, not empty: an empty list means that no files changed.
		order = slices.DeleteFunc(order, func(k string) bool {
			return isEnvName(k, envChangedFiles) || isEnvName(k, envChangedFilesJSON)
		})
	}

	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+merged[k])
	}
	return out
}

func summarizeOutput(output string, limit int) (string, bool) {
	if limit == 0 {
		limit = defaultOutputSummaryBytes
	}
	if limit < 0 || len(output) <= limit {
		return output, false
	}
	return output[len(output)-limit:], true
}
