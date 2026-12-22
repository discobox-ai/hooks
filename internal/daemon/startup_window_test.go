package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/x/shorttmp"

	"github.com/discobox-ai/hooks/internal/store"
)

// newClaimedRuntime does what Run does before it calls run, so a test can
// change the tree between the first hook discovery and the watcher's start.
func newClaimedRuntime(t *testing.T, cfg Config) *runtimeState {
	t.Helper()
	ln, err := claimSocket(t.Context(), cfg.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	r, err := newRuntime(t.Context(), cfg)
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	r.listener = ln
	return r
}

// A hook file created after newRuntime discovers hooks, but before run takes
// the watcher's first snapshot, must still be discovered.
func TestRunDiscoversHookCreatedBeforeWatcherStarts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repo   func(t *testing.T) string
		commit bool
	}{
		{name: "no git repository", repo: func(t *testing.T) string { t.Helper(); return t.TempDir() }},
		{name: "git repository without commits", repo: func(t *testing.T) string {
			t.Helper()
			dir := t.TempDir()
			runGitForTest(t, dir, "init", "-q")
			return dir
		}},
		{name: "untracked hook", repo: initGitTestRepo},
		{name: "committed hook", repo: initGitTestRepo, commit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			repo := tc.repo(t)
			cfg := Config{
				SessionID:  "startup-window",
				RepoRoot:   repo,
				DBPath:     filepath.Join(t.TempDir(), "hooks.db"),
				SocketPath: filepath.Join(shorttmp.Dir(t), "hooks.sock"),
				Debounce:   20 * time.Millisecond,
			}
			r := newClaimedRuntime(t, cfg)

			writeTestHook(t, filepath.Join(repo, ".discobox", "hooks"), "late", "# name: Late\n# type: file\n# pattern: \"*.txt\"\n", "echo late\n", "Write-Output late\n")
			if tc.commit {
				runGitForTest(t, repo, "add", ".")
				runGitForTest(t, repo, "commit", "-q", "-m", "add hook")
			}

			errCh := make(chan error, 1)
			go func() { errCh <- r.run(ctx) }()
			defer func() {
				r.cancel()
				if err := <-errCh; err != nil {
					t.Errorf("run: %v", err)
				}
			}()

			client := unixHTTPClient(cfg.SocketPath)
			var resp HooksResponse
			waitForJSON(t, client, http.MethodGet, "http://unix/hooks", nil, &resp)
			for deadline := time.Now().Add(5 * time.Second); len(resp.Hooks) == 0 && time.Now().Before(deadline); {
				time.Sleep(50 * time.Millisecond)
				doJSON(t, client, http.MethodGet, "http://unix/hooks", nil, &resp)
			}
			if len(resp.Hooks) != 1 || resp.Hooks[0].Hook.ID != "late" {
				t.Fatalf("hooks = %+v, want the hook created before the watcher started", resp.Hooks)
			}
		})
	}
}

// An invalid hook file found by the discovery that follows the watcher's first
// snapshot must not stop the daemon, and repairing the file must load the hook.
func TestRunSurvivesInvalidHookCreatedBeforeWatcherStarts(t *testing.T) {
	ctx := t.Context()
	repo := t.TempDir()
	cfg := Config{
		SessionID:  "startup-window-invalid",
		RepoRoot:   repo,
		DBPath:     filepath.Join(t.TempDir(), "hooks.db"),
		SocketPath: filepath.Join(shorttmp.Dir(t), "hooks.sock"),
		Debounce:   20 * time.Millisecond,
	}
	r := newClaimedRuntime(t, cfg)

	hooksDir := filepath.Join(repo, ".discobox", "hooks")
	writeTestHook(t, hooksDir, "late", "# name: Late\n# type: bogus\n", "echo late\n", "Write-Output late\n")

	errCh := make(chan error, 1)
	go func() { errCh <- r.run(ctx) }()
	defer func() {
		r.cancel()
		if err := <-errCh; err != nil {
			t.Errorf("run: %v", err)
		}
	}()

	client := unixHTTPClient(cfg.SocketPath)
	waitForCondition(t, 5*time.Second, func() bool {
		events, err := r.store.ListEvents(ctx, store.EventQuery{Limit: 100})
		return err == nil && hasStoreEvent(events, "discovery.reload.failed")
	})

	writeTestHook(t, hooksDir, "late", "# name: Late\n# type: file\n# pattern: \"*.txt\"\n", "echo late\n", "Write-Output late\n")
	waitForCondition(t, 5*time.Second, func() bool {
		var resp HooksResponse
		doJSON(t, client, http.MethodGet, "http://unix/hooks", nil, &resp)
		return len(resp.Hooks) == 1 && resp.Hooks[0].Hook.ID == "late"
	})
}

// A checkpoint can already hold a hook file that is missing when newRuntime
// discovers hooks. Restoring the file unchanged is no difference from the
// checkpoint, but the hook must still be discovered.
func TestRunDiscoversCheckpointedHookRestoredDuringStartup(t *testing.T) {
	ctx := t.Context()
	repo := t.TempDir()
	hooksDir := filepath.Join(repo, ".discobox", "hooks")
	cfg := Config{
		SessionID:  "startup-window-restored",
		RepoRoot:   repo,
		DBPath:     filepath.Join(t.TempDir(), "hooks.db"),
		SocketPath: filepath.Join(shorttmp.Dir(t), "hooks.sock"),
		Debounce:   20 * time.Millisecond,
	}
	writeHook := func() string {
		return writeTestHook(t, hooksDir, "late", "# name: Late\n# type: file\n# pattern: \"*.txt\"\n", "echo late\n", "Write-Output late\n")
	}

	hookPath := writeHook()
	r := newClaimedRuntime(t, cfg)
	errCh := make(chan error, 1)
	go func() { errCh <- r.run(ctx) }()
	waitForCondition(t, 5*time.Second, func() bool {
		snapshot, err := r.store.LoadWatchedSnapshot(ctx)
		return err == nil && len(snapshot) > 0
	})
	r.cancel()
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(hookPath); err != nil {
		t.Fatal(err)
	}
	r = newClaimedRuntime(t, cfg)
	if hooks := r.currentDiscovery().Hooks; len(hooks) != 0 {
		t.Fatalf("hooks before restore = %+v, want none", hooks)
	}
	writeHook()
	go func() { errCh <- r.run(ctx) }()
	defer func() {
		r.cancel()
		if err := <-errCh; err != nil {
			t.Errorf("run: %v", err)
		}
	}()
	client := unixHTTPClient(cfg.SocketPath)
	var resp HooksResponse
	waitForJSON(t, client, http.MethodGet, "http://unix/hooks", nil, &resp)
	waitForCondition(t, 5*time.Second, func() bool {
		doJSON(t, client, http.MethodGet, "http://unix/hooks", nil, &resp)
		return len(resp.Hooks) == 1 && resp.Hooks[0].Hook.ID == "late"
	})
}
