package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/hooks/internal/models"
	hookstore "github.com/discobox-ai/hooks/internal/store"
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

// A snapshot taken while a hook runs must not hold the run's list files, and
// must not try to add files that the run deletes when it ends.
func TestWorkspaceSnapshotLeavesOutTheTempDir(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitTestCommand(t, repo, "init")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "Test User")
	gitTestCommand(t, repo, "commit", "--allow-empty", "-m", "initial")
	tempDir := filepath.Join(repo, ".local", "tmp")
	for _, path := range []string{filepath.Join(tempDir, "run-1", "changed-files"), filepath.Join(repo, "main.go")} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("contents\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := &runtimeState{cfg: Config{RepoRoot: repo, TempDir: tempDir}, store: st, ctx: ctx}

	// Startup and language server seeding read git status too.
	if changes := r.workingTreeChanges(ctx); len(changes) != 1 || changes[0].Path != "main.go" {
		t.Fatalf("working tree changes = %+v, want main.go only", changes)
	}

	snapshot, err := r.captureWorkspaceSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot == nil || len(snapshot.ChangedFiles) != 1 || snapshot.ChangedFiles[0].Path != "main.go" {
		t.Fatalf("snapshot = %+v, want main.go only", snapshot)
	}
}
