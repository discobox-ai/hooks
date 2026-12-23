package daemon

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/hooks/internal/models"
	"github.com/discobox-ai/hooks/internal/watcher"
	"github.com/discobox-ai/hooks/pkg/api/model"
	"github.com/discobox-ai/hooks/pkg/hooks"
)

// A hook that could not be started says why where check and output read it:
// the run's log. The queued run and the pre-commit gate both write it.
func TestHookThatDoesNotStartSaysWhyInItsOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a missing script starts PowerShell on Windows, which reports it itself")
	}
	ctx := context.Background()
	repo := t.TempDir()
	missing := filepath.Join(repo, "missing.sh")
	queued := hooks.Hook{ID: "queued", Type: hooks.HookTypeFile, Engine: hooks.HookEngineScript, Pattern: "**", AbsPath: missing}
	gated := hooks.Hook{ID: "gated", Type: hooks.HookTypePreCommit, Engine: hooks.HookEngineScript, AbsPath: missing}
	r, _ := newPreCommitRuntime(ctx, t, repo, []hooks.Hook{queued, gated})

	r.runHook(ctx, queued, []models.ChangedFile{{Path: "a.go", Kind: watcher.Modified}}, nil)
	resp, err := r.preCommit(ctx, model.PreCommitRequest{StagedFiles: []model.ChangedFile{{Path: "a.go", Kind: "modified"}}}, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Hooks) != 1 || resp.Hooks[0].Error == "" || resp.Hooks[0].Output != "" {
		t.Fatalf("gate hooks = %+v, want the error once, in Error", resp.Hooks)
	}
	for _, id := range []string{"queued", "gated"} {
		out, err := r.manager.Output(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out.Output, "hook did not start: ") || !strings.Contains(out.Output, "missing.sh") {
			t.Fatalf("%s output = %q, want the start error", id, out.Output)
		}
	}
}

// The run directories are inside the repository when the home directory is a
// Git repository, and writing them must not trigger hooks.
func TestWatcherIgnoresTheTempDir(t *testing.T) {
	repo := t.TempDir()
	ignore := ignoreHookRuntimePaths(Config{RepoRoot: repo, TempDir: filepath.Join(repo, ".local", "tmp")})
	for path, want := range map[string]bool{".local/tmp": true, ".local/tmp/run-1/changed-files": true, ".local/tmpfile": false, "main.go": false} {
		if got := ignore(path, watcher.Entry{}); got != want {
			t.Fatalf("ignore(%q) = %t, want %t", path, got, want)
		}
	}
}
