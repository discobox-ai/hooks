package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/hooks/internal/manager"
	"github.com/discobox-ai/hooks/internal/models"
	"github.com/discobox-ai/hooks/internal/parser"
	hookstore "github.com/discobox-ai/hooks/internal/store"
	"github.com/discobox-ai/hooks/internal/watcher"
	"github.com/discobox-ai/hooks/pkg/api/model"
	"github.com/discobox-ai/hooks/pkg/hooks"
)

// newPreCommitRuntime builds a runtime over hooksList, with no loops running
// except the queue drain loop.
func newPreCommitRuntime(ctx context.Context, t *testing.T, repo string, hooksList []hooks.Hook) (*runtimeState, *hookstore.Store) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "hooks.db")
	st, err := hookstore.Open(ctx, hookstore.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.RefreshDefinitions(ctx, hooksList); err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r := &runtimeState{cfg: Config{SessionID: "precommit-test", RepoRoot: repo, DBPath: dbPath, MaxParallelHooks: 3}, store: st, discovery: &parser.Discovery{Hooks: hooksList}, ctx: rctx, cancel: cancel, drainSignal: make(chan struct{}, 1), snapshotSignal: make(chan struct{}, 1)}
	mgr, err := manager.New(manager.Config{Store: st, Hooks: hooksList, SessionID: "precommit-test", RepoRoot: repo, Cancel: cancel, SignalRun: r.signalDrain})
	if err != nil {
		t.Fatal(err)
	}
	r.manager = mgr
	go r.drainLoop()
	return r, st
}

// preCommitHook writes an executable hook whose body is script.
func preCommitHook(t *testing.T, repo, id, pattern, script string) hooks.Hook {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("pre-commit fixture uses a POSIX shell script")
	}
	path := filepath.Join(repo, id+".sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return hooks.Hook{ID: id, Name: id, Type: hooks.HookTypePreCommit, Engine: hooks.HookEngineScript, Pattern: pattern, AbsPath: path, RelPath: id + ".sh", HasShebang: true, Executable: true}
}

func TestPreCommitGateRunsMatchingHooksWithStagedFilesAndIndexTree(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	envOut := filepath.Join(t.TempDir(), "env")
	hooksList := []hooks.Hook{
		preCommitHook(t, repo, "go-lint", "**/*.go", `printf '%s|%s' "$DISCOBOX_CHANGED_FILES" "$DISCOBOX_INDEX_TREE" > `+envOut+"\necho go-lint ran\n"),
		preCommitHook(t, repo, "always-fails", "", "echo broken; exit 3\n"),
		preCommitHook(t, repo, "docs", "docs/**", "exit 0\n"),
		testScriptHook(t, repo, "file-hook"),
	}
	r, st := newPreCommitRuntime(ctx, t, repo, hooksList)

	// A file hook already queued must neither hold up the gate nor be blocked
	// by its failure.
	if err := st.Enqueue(ctx, []string{"file-hook"}, []models.ChangedFile{{Path: "main.go", Kind: watcher.Modified}}); err != nil {
		t.Fatal(err)
	}

	resp, err := r.preCommit(ctx, model.PreCommitRequest{
		StagedFiles: []model.ChangedFile{{Path: "cmd/main.go", Kind: "modified"}, {Path: "README.md", Kind: "created"}, {Path: "old.go", Kind: "deleted"}},
		IndexTree:   "tree123",
	}, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Done || resp.Passed || resp.TimedOut || resp.GateID == "" {
		t.Fatalf("gate response = %+v, want done, not passed, not timed out", resp)
	}
	got := map[string]model.PreCommitHookResult{}
	for _, h := range resp.Hooks {
		got[h.HookID] = h
	}
	if len(got) != 2 {
		t.Fatalf("gate ran %v, want go-lint and always-fails only", resp.Hooks)
	}
	if h := got["go-lint"]; h.Status != model.PreCommitHookSuccess || h.RunID == "" {
		t.Fatalf("go-lint = %+v", h)
	}
	if h := got["always-fails"]; h.Status != model.PreCommitHookFailure || h.ExitCode != 3 || h.Output != "broken\n" {
		t.Fatalf("always-fails = %+v", h)
	}
	env, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	if want := "cmd/main.go\nold.go|tree123"; string(env) != want {
		t.Fatalf("go-lint saw %q, want %q", env, want)
	}

	runs, err := st.ListRuns(ctx, "always-fails", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Trigger != models.RunTriggerPreCommit || runs[0].Status != hooks.StatusFailure {
		t.Fatalf("always-fails runs = %+v", runs)
	}
	if s := hookStatusByID(ctx, t, st, "always-fails"); s.Status != hooks.StatusFailure || s.FailCount != 1 {
		t.Fatalf("always-fails status = %+v", s)
	}

	r.signalDrain()
	waitForCondition(t, 5*time.Second, func() bool {
		return hookStatusByID(ctx, t, st, "file-hook").Status == hooks.StatusSuccess
	})
	events, err := st.ListEvents(ctx, hookstore.EventQuery{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{"precommit.gate.requested", "precommit.gate.started", "precommit.gate.finished"} {
		if !hasStoreEvent(events, typ) {
			t.Fatalf("missing %s event", typ)
		}
	}
}

func TestPreCommitGateSkipsPausedHooks(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	hooksList := []hooks.Hook{preCommitHook(t, repo, "fails", "", "exit 1\n")}
	r, st := newPreCommitRuntime(ctx, t, repo, hooksList)
	if err := st.PauseHook(ctx, "fails"); err != nil {
		t.Fatal(err)
	}
	resp, err := r.preCommit(ctx, model.PreCommitRequest{}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Done || !resp.Passed || len(resp.Hooks) != 1 || resp.Hooks[0].Status != model.PreCommitHookSkipped || resp.Hooks[0].Reason != "paused" {
		t.Fatalf("gate response = %+v, want the paused hook skipped and the gate passed", resp)
	}
	if err := st.ResumeHook(ctx, "fails"); err != nil {
		t.Fatal(err)
	}
	if err := st.PauseGlobal(ctx); err != nil {
		t.Fatal(err)
	}
	resp, err = r.preCommit(ctx, model.PreCommitRequest{}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Passed || resp.Hooks[0].Reason != "globally_paused" {
		t.Fatalf("gate response = %+v, want skipped as globally_paused", resp)
	}
}

func TestPreCommitGateWaitsForARunOfTheSameHook(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	hooksList := []hooks.Hook{preCommitHook(t, repo, "check", "", "exit 0\n")}
	r, _ := newPreCommitRuntime(ctx, t, repo, hooksList)

	// A queued run of the hook is in flight.
	if !r.manager.TryAcquireHook("check") {
		t.Fatal("acquire check")
	}
	gate, err := r.startPreCommitGate(model.PreCommitRequest{}, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp := r.waitPreCommitGate(ctx, gate, 200*time.Millisecond)
	if resp.Done || resp.Hooks[0].Status != model.PreCommitHookPending {
		t.Fatalf("gate response = %+v, want still pending behind the running hook", resp)
	}
	r.manager.SetHookRunning("check", false)

	// Waiting again by ID, as a client does after its connection drops.
	resp, err = r.preCommit(ctx, model.PreCommitRequest{GateID: resp.GateID}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Done || !resp.Passed || resp.Hooks[0].Status != model.PreCommitHookSuccess {
		t.Fatalf("gate response = %+v, want passed once the hook was free", resp)
	}
	if r.manager.RunningCount() != 0 {
		t.Fatalf("gate left %d hooks marked running", r.manager.RunningCount())
	}
}

func TestPreCommitGateTimesOut(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	hooksList := []hooks.Hook{
		preCommitHook(t, repo, "a-slow", "", "sleep 5\n"),
		preCommitHook(t, repo, "b-after", "", "exit 0\n"),
	}
	r, st := newPreCommitRuntime(ctx, t, repo, hooksList)
	start := time.Now()
	resp, err := r.preCommit(ctx, model.PreCommitRequest{}, 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("gate took %s, want it stopped at its deadline", elapsed)
	}
	if !resp.Done || resp.Passed || !resp.TimedOut {
		t.Fatalf("gate response = %+v, want timed out", resp)
	}
	for _, h := range resp.Hooks {
		if h.Status != model.PreCommitHookFailure {
			t.Fatalf("hook %s = %+v, want failure", h.HookID, h)
		}
	}
	if !strings.Contains(resp.Hooks[1].Error, "timed out") {
		t.Fatalf("b-after error = %q, want a timeout", resp.Hooks[1].Error)
	}
	if runs, _ := st.ListRuns(ctx, "a-slow", 10); len(runs) != 1 || runs[0].Status != hooks.StatusFailure {
		t.Fatalf("a-slow runs = %+v, want one failed run", runs)
	}
}

func TestPreCommitRequestReattachesByGateID(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	counter := filepath.Join(t.TempDir(), "count")
	hooksList := []hooks.Hook{preCommitHook(t, repo, "slow", "", "echo run >> "+counter+"\nsleep 0.5\n")}
	r, _ := newPreCommitRuntime(ctx, t, repo, hooksList)
	req := model.PreCommitRequest{GateID: "hkgate_client-chosen", StagedFiles: []model.ChangedFile{{Path: "a.go", Kind: "modified"}}}

	// The first request's connection drops before the gate finishes...
	cut, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	resp, err := r.preCommit(cut, req, 10*time.Second)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Done || resp.GateID != req.GateID {
		t.Fatalf("first response = %+v, want the unfinished client-named gate", resp)
	}
	// ...and repeating the same request waits on that gate, not a new one.
	resp, err = r.preCommit(ctx, req, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Done || !resp.Passed {
		t.Fatalf("second response = %+v, want the gate passed", resp)
	}
	runs, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if string(runs) != "run\n" {
		t.Fatalf("hook ran %q, want once", runs)
	}
}
