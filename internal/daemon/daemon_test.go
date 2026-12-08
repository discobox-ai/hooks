package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/hooks/internal/lspclient"
	"github.com/discobox-ai/hooks/internal/manager"
	"github.com/discobox-ai/hooks/internal/models"
	hookstore "github.com/discobox-ai/hooks/internal/store"
	"github.com/discobox-ai/hooks/internal/watcher"
	hookapigen "github.com/discobox-ai/hooks/pkg/api/gen"
	"github.com/discobox-ai/hooks/pkg/api/model"
	hooks "github.com/discobox-ai/hooks/pkg/hooks"
	"github.com/discobox-ai/hooks/pkg/parser"
	"github.com/discobox-ai/x/shorttmp"
)

// writeTestHook writes the hook file base in dir in the running platform's
// hook form and returns its path: an executable base.sh whose body is sh on
// Unix, base.ps1 whose body is ps1 on Windows (parser/DESIGN.md, Hook File
// Shapes). A non-empty frontMatter holds "# key: value" lines and is wrapped in
// #--- delimiters, after the shebang on Unix.
func writeTestHook(t *testing.T, dir, base, frontMatter, sh, ps1 string) string {
	t.Helper()
	block := ""
	if frontMatter != "" {
		block = "#---\n" + frontMatter + "#---\n"
	}
	name, content := base+".sh", "#!/bin/sh\n"+block+sh
	if runtime.GOOS == "windows" {
		name, content = base+".ps1", block+ps1
	}
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write hook %s: %v", name, err)
	}
	return path
}

func TestRunSocketAPI(t *testing.T) {
	repo := t.TempDir()
	hooksDir := filepath.Join(repo, ".discobox", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestHook(t, hooksDir, "echo", "# name: Echo\n# type: file\n# pattern: \"*.txt\"\n", `echo "hook=$DISCOBOX_HOOK_ID"
echo "run=$DISCOBOX_HOOK_RUN_ID"
echo "changed=$DISCOBOX_CHANGED_FILES"
`, `Write-Output "hook=$env:DISCOBOX_HOOK_ID"
Write-Output "run=$env:DISCOBOX_HOOK_RUN_ID"
Write-Output "changed=$env:DISCOBOX_CHANGED_FILES"
`)

	stateDir := t.TempDir()
	socketPath := filepath.Join(shorttmp.Dir(t), fmt.Sprintf("discobox-hooks-test-%d.sock", time.Now().UnixNano()))
	defer os.Remove(socketPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Config{
			SessionID:  "test-session",
			RepoRoot:   repo,
			DBPath:     filepath.Join(stateDir, "hooks.db"),
			SocketPath: socketPath,
			Version:    42,
			Debounce:   20 * time.Millisecond,
		})
	}()

	client := unixHTTPClient(socketPath)
	var ping PingResponse
	waitForJSON(t, client, http.MethodGet, "http://unix/ping", nil, &ping)
	if !ping.OK || ping.SessionID != "test-session" || ping.Version != 42 {
		t.Fatalf("unexpected ping: %+v", ping)
	}

	var hooksResp HooksResponse
	doJSON(t, client, http.MethodGet, "http://unix/hooks", nil, &hooksResp)
	if len(hooksResp.Hooks) != 1 || hooksResp.Hooks[0].Hook.ID != "echo" {
		t.Fatalf("unexpected hooks: %+v", hooksResp)
	}

	var emptyOutput OutputResponse
	doJSON(t, client, http.MethodGet, "http://unix/hooks/echo/output", nil, &emptyOutput)
	if emptyOutput.HookID != "echo" || emptyOutput.Output != "" {
		t.Fatalf("expected empty output before first run, got %+v", emptyOutput)
	}

	var pause ExecutionResponse
	doJSON(t, client, http.MethodPatch, "http://unix/hooks/echo/execution", ExecutionPatchRequest{Paused: true}, &pause)
	if !pause.Paused {
		t.Fatalf("expected hook paused")
	}
	doJSON(t, client, http.MethodPatch, "http://unix/hooks/echo/execution", ExecutionPatchRequest{Paused: false}, &pause)
	if pause.Paused {
		t.Fatalf("expected hook resumed")
	}

	var nothingChanged RunResponse
	doJSON(t, client, http.MethodPost, "http://unix/hooks/echo/run", RunRequest{Expanded: true}, &nothingChanged)
	if !nothingChanged.Skipped || nothingChanged.Reason != "nothing_changed" {
		t.Fatalf("expected expanded run of never-run file hook to skip, got %+v", nothingChanged)
	}

	var runResp RunResponse
	doJSON(t, client, http.MethodPost, "http://unix/hooks/echo/run", RunRequest{}, &runResp)
	if !runResp.Enqueued || runResp.HookID != "echo" {
		t.Fatalf("unexpected run: %+v", runResp)
	}

	var status StatusResponse
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		doJSON(t, client, http.MethodGet, "http://unix/status", nil, &status)
		if len(status.Hooks) == 1 && status.Hooks[0].RunCount > 0 && status.Hooks[0].Status == "success" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(status.Hooks) != 1 || status.Hooks[0].RunCount == 0 || status.Hooks[0].Status != "success" {
		t.Fatalf("hook did not run successfully: %+v", status)
	}

	var waitResp WaitResponse
	doJSON(t, client, http.MethodGet, "http://unix/wait?timeout_seconds=1", nil, &waitResp)
	if !waitResp.Settled || waitResp.Running || waitResp.Queued != 0 || len(waitResp.Hooks) != 1 || waitResp.Hooks[0].Status != "success" {
		t.Fatalf("unexpected wait response after successful run: %+v", waitResp)
	}

	var skipped RunResponse
	doJSON(t, client, http.MethodPost, "http://unix/hooks/echo/run", RunRequest{}, &skipped)
	if !skipped.Skipped || skipped.Reason != "already_succeeded" {
		t.Fatalf("expected already succeeded skip, got %+v", skipped)
	}

	var output OutputResponse
	doJSON(t, client, http.MethodGet, "http://unix/hooks/echo/output", nil, &output)
	if output.HookID != "echo" || !strings.Contains(output.Output, "hook=echo") || !strings.Contains(output.Output, "run=") {
		t.Fatalf("unexpected output: %+v", output)
	}

	var events EventsResponse
	doJSON(t, client, http.MethodGet, "http://unix/events?limit=50", nil, &events)
	if !hasEvent(events.Events, "daemon.started", "") || !hasEvent(events.Events, "hook.run.requested", "echo") || !hasEvent(events.Events, "hook.run.started", "echo") || !hasEvent(events.Events, "hook.run.finished", "echo") || !hasEvent(events.Events, "hook.log", "echo") || !hasEvent(events.Events, "hook.run.skipped", "echo") {
		t.Fatalf("expected audit events, got %+v", events.Events)
	}
	startedEvent := modelEventByType(events.Events, "hook.run.started", "echo")
	if startedEvent == nil {
		t.Fatalf("missing hook.run.started event: %+v", events.Events)
	}
	if value, ok := startedEvent.Details["change_ids"]; !ok || value == nil {
		t.Fatalf("hook.run.started event missing non-null change_ids: %#v", startedEvent.Details)
	}

	var shutdown ShutdownResponse
	doJSON(t, client, http.MethodPost, "http://unix/shutdown", nil, &shutdown)
	if !shutdown.OK {
		t.Fatalf("unexpected shutdown response: %+v", shutdown)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down")
	}
}

func TestWaitSnapshotIncludesPendingLSP(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	hook := hooks.Hook{ID: "go-lsp", Name: "Go LSP", Type: hooks.HookTypeFile, Engine: hooks.HookEngineLSP, Pattern: "**/*.go", LanguageID: "go"}
	if err := st.RefreshDefinitions(ctx, []hooks.Hook{hook}); err != nil {
		t.Fatalf("refresh definitions: %v", err)
	}
	mgr, err := manager.New(manager.Config{Store: st, Hooks: []hooks.Hook{hook}, SessionID: "test-session", RepoRoot: repo})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	r := &runtimeState{cfg: Config{RepoRoot: repo}, store: st, manager: mgr, ctx: ctx}
	uri := "file://" + filepath.ToSlash(filepath.Join(repo, "main.go"))

	r.markPendingLSP(hook.ID, uri)
	resp, err := r.waitSnapshot(ctx)
	if err != nil {
		t.Fatalf("wait snapshot with pending lsp: %v", err)
	}
	if resp.Settled || !resp.PendingLSP {
		t.Fatalf("expected pending LSP to keep wait unsettled, got %+v", resp)
	}

	r.clearPendingLSP(ctx, hook.ID, uri)
	resp, err = r.waitSnapshot(ctx)
	if err != nil {
		t.Fatalf("wait snapshot after clearing pending lsp: %v", err)
	}
	if !resp.Settled || resp.PendingLSP {
		t.Fatalf("expected wait to settle after LSP diagnostics, got %+v", resp)
	}
}

func TestWaitSnapshotExpiresStalePendingLSP(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	hook := hooks.Hook{ID: "go-lsp", Name: "Go LSP", Type: hooks.HookTypeFile, Engine: hooks.HookEngineLSP, Pattern: "**/*.go", LanguageID: "go"}
	if err := st.RefreshDefinitions(ctx, []hooks.Hook{hook}); err != nil {
		t.Fatalf("refresh definitions: %v", err)
	}
	if err := st.SetLSPHookRunning(ctx, hook.ID); err != nil {
		t.Fatalf("set lsp running: %v", err)
	}
	mgr, err := manager.New(manager.Config{Store: st, Hooks: []hooks.Hook{hook}, SessionID: "test-session", RepoRoot: repo})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	r := &runtimeState{cfg: Config{RepoRoot: repo}, store: st, manager: mgr, ctx: ctx, pendingLSP: map[string]time.Time{}}
	uri := "file://" + filepath.ToSlash(filepath.Join(repo, "main.go"))
	r.pendingLSP[lspPendingKey(hook.ID, uri)] = time.Now().UTC().Add(-defaultLSPDiagnosticsGrace - time.Second)

	resp, err := r.waitSnapshot(ctx)
	if err != nil {
		t.Fatalf("wait snapshot with stale pending lsp: %v", err)
	}
	if !resp.Settled || resp.PendingLSP {
		t.Fatalf("expected stale pending LSP to expire, got %+v", resp)
	}
	if len(resp.Hooks) != 1 || resp.Hooks[0].Status != hooks.StatusSuccess {
		t.Fatalf("expected expired LSP hook to be successful, got %+v", resp.Hooks)
	}
}

func TestLSPFileChangesIncludeWorkspaceMetadata(t *testing.T) {
	repo := t.TempDir()
	changes := lspFileChanges(repo, nil, []watcher.Change{
		{Path: "go.work", Kind: watcher.Modified},
		{Path: "cli/go.mod", Kind: watcher.Created},
		{Path: "old.go", Kind: watcher.Deleted},
	})
	if len(changes) != 3 {
		t.Fatalf("lsp file changes = %#v, want 3 changes", changes)
	}
	if changes[0].URI != lspclient.FileURI(filepath.Join(repo, "go.work")) || changes[0].Type != lspclient.FileChanged {
		t.Fatalf("unexpected go.work change: %#v", changes[0])
	}
	if changes[1].URI != lspclient.FileURI(filepath.Join(repo, "cli", "go.mod")) || changes[1].Type != lspclient.FileCreated {
		t.Fatalf("unexpected go.mod change: %#v", changes[1])
	}
	if changes[2].URI != lspclient.FileURI(filepath.Join(repo, "old.go")) || changes[2].Type != lspclient.FileDeleted {
		t.Fatalf("unexpected delete change: %#v", changes[2])
	}
}

func TestSessionHooksRunOnlyWhenRequested(t *testing.T) {
	repo := t.TempDir()
	hooksDir := filepath.Join(repo, ".discobox", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestHook(t, hooksDir, "session", "# name: Session\n# type: session\n", "echo session\n", "Write-Output session\n")

	stateDir := t.TempDir()
	socketPath := filepath.Join(shorttmp.Dir(t), fmt.Sprintf("discobox-hooks-session-test-%d.sock", time.Now().UnixNano()))
	defer os.Remove(socketPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Config{
			SessionID:  "session-test",
			RepoRoot:   repo,
			DBPath:     filepath.Join(stateDir, "hooks.db"),
			SocketPath: socketPath,
			Debounce:   20 * time.Millisecond,
		})
	}()

	client := unixHTTPClient(socketPath)
	var status StatusResponse
	waitForJSON(t, client, http.MethodGet, "http://unix/status", nil, &status)
	if len(status.Hooks) != 1 || status.Hooks[0].RunCount != 0 || status.Hooks[0].Status != "idle" {
		t.Fatalf("session hook should not run at startup: %+v", status)
	}

	var runResp RunResponse
	doJSON(t, client, http.MethodPost, "http://unix/hooks/session/run", RunRequest{}, &runResp)
	if !runResp.Enqueued || runResp.HookID != "session" {
		t.Fatalf("unexpected run response: %+v", runResp)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		doJSON(t, client, http.MethodGet, "http://unix/status", nil, &status)
		if len(status.Hooks) == 1 && status.Hooks[0].RunCount == 1 && status.Hooks[0].Status == "success" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(status.Hooks) != 1 || status.Hooks[0].RunCount != 1 || status.Hooks[0].Status != "success" {
		t.Fatalf("session hook did not run after request: %+v", status)
	}

	var shutdown ShutdownResponse
	doJSON(t, client, http.MethodPost, "http://unix/shutdown", nil, &shutdown)
	if !shutdown.OK {
		t.Fatalf("unexpected shutdown response: %+v", shutdown)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down")
	}
}

// newPhaseRuntime builds a runtime for a git repo with one never-run phase file
// hook, "review", that watches *.go and succeeds.
func newPhaseRuntime(ctx context.Context, t *testing.T) (*runtimeState, *hookstore.Store, *manager.Manager) {
	t.Helper()
	repo := t.TempDir()
	gitTestCommand(t, repo, "init")
	hookPath := writeTestHook(t, t.TempDir(), "review", "", "exit 0\n", "exit 0\n")
	hook := hooks.Hook{ID: "review", Name: "Review", Type: hooks.HookTypeFile, Engine: hooks.HookEngineScript, Phase: "review", Pattern: "*.go", AbsPath: hookPath, HasShebang: true, Executable: true}

	dbPath := filepath.Join(t.TempDir(), "hooks.db")
	st, err := hookstore.Open(ctx, hookstore.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.RefreshDefinitions(ctx, []hooks.Hook{hook}); err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r := &runtimeState{cfg: Config{SessionID: "phase-flush-test", RepoRoot: repo, DBPath: dbPath}, store: st, discovery: &parser.Discovery{Hooks: []hooks.Hook{hook}}, ctx: rctx, cancel: cancel, drainSignal: make(chan struct{}, 1), snapshotSignal: make(chan struct{}, 1)}
	mgr, err := manager.New(manager.Config{Store: st, Hooks: []hooks.Hook{hook}, SessionID: "phase-flush-test", RepoRoot: repo, Cancel: cancel, SignalRun: r.signalDrain})
	if err != nil {
		t.Fatal(err)
	}
	r.manager = mgr
	return r, st, mgr
}

func TestRunRequestQueuesChangesHeldForQuietPeriod(t *testing.T) {
	ctx := context.Background()
	r, st, mgr := newPhaseRuntime(ctx, t)
	h := &generatedHandler{manager: mgr, flushChanges: r.flushForRequest}

	// The watcher reported an edit that is still inside the quiet period.
	r.addBatch([]watcher.Change{{Path: "main.go", Kind: watcher.Modified}}, nil)

	req := hookapigen.NewOptRunRequest(hookapigen.RunRequest{Expanded: hookapigen.NewOptBool(true)})
	res, err := h.HooksRunHook(ctx, req, hookapigen.HooksRunHookParams{HookId: "review"})
	if err != nil {
		t.Fatalf("run hook: %v", err)
	}
	resp, ok := res.(*hookapigen.RunResponse)
	if !ok {
		t.Fatalf("unexpected run response %T", res)
	}
	if reason, _ := resp.Reason.Get(); reason == "nothing_changed" {
		t.Fatalf("run request ignored the held edit: %#v", resp)
	}
	if r.hasBatch() {
		t.Fatal("run request left the edit in the quiet-period batch")
	}
	pending, err := st.NextPendingExcluding(ctx, mgr.ActiveHookIDs(), nil)
	if err != nil {
		t.Fatalf("next pending: %v", err)
	}
	if pending == nil || pending.HookID != "review" || len(pending.ChangedFiles) != 1 || pending.ChangedFiles[0].Path != "main.go" {
		t.Fatalf("expected review queued with main.go and runnable under its phase, got %#v", pending)
	}
}

func TestPhaseReleaseQueuesChangesHeldForQuietPeriod(t *testing.T) {
	ctx := context.Background()
	r, st, mgr := newPhaseRuntime(ctx, t)

	if err := st.Enqueue(ctx, []string{"review"}, []models.ChangedFile{{Path: "first.go", Kind: watcher.Modified}}); err != nil {
		t.Fatal(err)
	}
	mgr.ActivateHook("review")
	if !r.drainOne() {
		t.Fatal("expected first review run to succeed")
	}

	// An edit made during that run is still inside the quiet period when the
	// phase has nothing left to run.
	r.addBatch([]watcher.Change{{Path: "later.go", Kind: watcher.Created}}, nil)
	if !r.drainOne() {
		t.Fatal("expected the held edit to run under the still-active phase")
	}
	runs, err := st.ListRuns(ctx, "review", 1)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || len(runs[0].ChangedFiles) != 1 || runs[0].ChangedFiles[0].Path != "later.go" {
		t.Fatalf("expected second review run over later.go, got %#v", runs)
	}

	if r.drainOne() {
		t.Fatal("expected drain to stop with nothing queued")
	}
	if active := mgr.ActiveHookIDs(); len(active) != 0 {
		t.Fatalf("phase stayed active with nothing queued: %v", active)
	}

	// With no phase active, held edits keep waiting for the quiet period.
	r.addBatch([]watcher.Change{{Path: "idle.go", Kind: watcher.Modified}}, nil)
	if r.drainOne() {
		t.Fatal("expected nothing runnable without an active phase")
	}
	if !r.hasBatch() {
		t.Fatal("drain flushed the quiet-period batch with no phase to release")
	}
}

func TestRunRequestFlushWaitIsBounded(t *testing.T) {
	ctx := context.Background()
	r, st, mgr := newPhaseRuntime(ctx, t)
	h := &generatedHandler{manager: mgr, flushChanges: r.flushForRequest}
	prev := requestFlushLimit
	requestFlushLimit = 50 * time.Millisecond
	t.Cleanup(func() { requestFlushLimit = prev })

	r.addBatch([]watcher.Change{{Path: "main.go", Kind: watcher.Modified}}, nil)
	// A slow flush already in progress holds flushMu.
	r.flushMu.Lock()
	start := time.Now()
	req := hookapigen.NewOptRunRequest(hookapigen.RunRequest{Expanded: hookapigen.NewOptBool(true)})
	res, err := h.HooksRunHook(ctx, req, hookapigen.HooksRunHookParams{HookId: "review"})
	elapsed := time.Since(start)
	r.flushMu.Unlock()
	if err != nil {
		t.Fatalf("run hook: %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("run request waited %v for a stalled flush", elapsed)
	}
	resp, ok := res.(*hookapigen.RunResponse)
	if !ok {
		t.Fatalf("unexpected run response %T", res)
	}
	if reason, _ := resp.Reason.Get(); reason != "nothing_changed" {
		t.Fatalf("expected the request to decide on queued state, got %#v", resp)
	}

	// The flush the request started finishes in the background.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := st.ListPending(ctx, 0)
		if err != nil {
			t.Fatalf("list pending: %v", err)
		}
		if len(rows) == 1 && len(rows[0].ChangedFiles) == 1 && rows[0].ChangedFiles[0].Path == "main.go" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("background flush never queued main.go")
}

func TestPhaseReleaseWaitsForFlushInProgress(t *testing.T) {
	ctx := context.Background()
	r, st, mgr := newPhaseRuntime(ctx, t)

	if err := st.Enqueue(ctx, []string{"review"}, []models.ChangedFile{{Path: "first.go", Kind: watcher.Modified}}); err != nil {
		t.Fatal(err)
	}
	mgr.ActivateHook("review")
	if !r.drainOne() {
		t.Fatal("expected first review run to succeed")
	}

	// Another flush has taken the batch (nothing is held) but has not queued
	// it yet when the phase has nothing left to run.
	r.flushMu.Lock()
	go func() {
		time.Sleep(100 * time.Millisecond)
		if err := st.Enqueue(ctx, []string{"review"}, []models.ChangedFile{{Path: "later.go", Kind: watcher.Created}}); err != nil {
			t.Error(err)
		}
		r.flushMu.Unlock()
	}()
	if !r.drainOne() {
		t.Fatal("phase was released before the in-flight flush queued its edit")
	}
	runs, err := st.ListRuns(ctx, "review", 1)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || len(runs[0].ChangedFiles) != 1 || runs[0].ChangedFiles[0].Path != "later.go" {
		t.Fatalf("expected second review run over later.go, got %#v", runs)
	}
}

func TestFailedPhaseRunDoesNotKeepPhaseActiveForLaterChanges(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	hookPath := writeTestHook(t, repo, "review", "", "exit 1\n", "exit 1\n")
	hook := hooks.Hook{ID: "review", Name: "Review", Type: hooks.HookTypeFile, Engine: hooks.HookEngineScript, Phase: "review", Pattern: "*.go", AbsPath: hookPath, HasShebang: true, Executable: true}

	dbPath := filepath.Join(t.TempDir(), "hooks.db")
	st, err := hookstore.Open(ctx, hookstore.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.RefreshDefinitions(ctx, []hooks.Hook{hook}); err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := &runtimeState{cfg: Config{SessionID: "phase-fail-test", RepoRoot: repo, DBPath: dbPath}, store: st, ctx: rctx, cancel: cancel, drainSignal: make(chan struct{}, 1), snapshotSignal: make(chan struct{}, 1)}
	mgr, err := manager.New(manager.Config{Store: st, Hooks: []hooks.Hook{hook}, SessionID: "phase-fail-test", RepoRoot: repo, Cancel: cancel, SignalRun: r.signalDrain})
	if err != nil {
		t.Fatal(err)
	}
	r.manager = mgr

	if err := st.Enqueue(ctx, []string{"review"}, []models.ChangedFile{{Path: "first.go", Kind: watcher.Modified}}); err != nil {
		t.Fatal(err)
	}
	mgr.ActivateHook("review")
	if r.drainOne() {
		t.Fatal("expected failing review hook to stop drain")
	}
	st1 := hookStatusByID(ctx, t, st, "review")
	if st1.Status != hooks.StatusFailure || st1.RunCount != 1 || st1.FailCount != 1 {
		t.Fatalf("expected first review run to fail, got %#v", st1)
	}
	if active := mgr.ActiveHookIDs(); len(active) != 0 {
		t.Fatalf("failed phase run left active hooks enabled: %v", active)
	}

	if err := st.Enqueue(ctx, []string{"review"}, []models.ChangedFile{{Path: "later.go", Kind: watcher.Created}}); err != nil {
		t.Fatal(err)
	}
	if r.drainOne() {
		t.Fatal("later review change ran without a new explicit phase activation")
	}
	st2 := hookStatusByID(ctx, t, st, "review")
	if st2.Status != hooks.StatusQueued || st2.RunCount != 1 || st2.FailCount != 1 {
		t.Fatalf("expected later review change to remain queued, got %#v", st2)
	}

	mgr.ActivateHook("review")
	if r.drainOne() {
		t.Fatal("expected explicitly activated failing review hook to stop drain")
	}
	st3 := hookStatusByID(ctx, t, st, "review")
	if st3.Status != hooks.StatusFailure || st3.RunCount != 2 || st3.FailCount != 2 {
		t.Fatalf("expected explicit phase activation to run queued review hook, got %#v", st3)
	}
}

func TestDrainAvailableHonorsMaxParallelHooks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "hooks.db")
	st, err := hookstore.Open(ctx, hookstore.Options{Path: dbPath})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	hooksList := []hooks.Hook{
		testScriptHook(t, repo, "a"),
		testScriptHook(t, repo, "b"),
		testScriptHook(t, repo, "c"),
	}
	if err := st.RefreshDefinitions(ctx, hooksList); err != nil {
		t.Fatalf("refresh definitions: %v", err)
	}
	if err := st.Enqueue(ctx, []string{"a", "b", "c"}, []models.ChangedFile{{Path: "changed.go", Kind: watcher.Modified}}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	r := &runtimeState{cfg: Config{SessionID: "parallel-test", RepoRoot: repo, DBPath: dbPath, MaxParallelHooks: 2}, store: st, ctx: ctx, cancel: cancel, drainSignal: make(chan struct{}, 1)}
	mgr, err := manager.New(manager.Config{Store: st, Hooks: hooksList, SessionID: "parallel-test", RepoRoot: repo, Cancel: cancel, SignalRun: r.signalDrain})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	r.manager = mgr

	go r.drainLoop()
	r.signalDrain()
	waitForCondition(t, time.Second, func() bool {
		pending, err := st.ListPending(ctx, 10)
		return err == nil && r.manager.RunningCount() == 2 && len(pending) == 1
	})
	pending, err := st.ListPending(ctx, 10)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected one queued hook while two run, got %#v", pending)
	}
	// Generous on purpose: this checks the parallelism bound, not speed, and on
	// Windows each hook is a cold powershell.exe start.
	waitForCondition(t, 15*time.Second, func() bool {
		statuses, err := st.ListStatus(ctx)
		if err != nil {
			return false
		}
		successes := 0
		for _, status := range statuses {
			if status.Status == hooks.StatusSuccess {
				successes++
			}
		}
		return successes == 3
	})
}

func TestRunReloadsHooksWhenConfigDirectoryAppears(t *testing.T) {
	repo := t.TempDir()
	stateDir := t.TempDir()
	socketPath := filepath.Join(shorttmp.Dir(t), fmt.Sprintf("discobox-hooks-reload-test-%d.sock", time.Now().UnixNano()))
	defer os.Remove(socketPath)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Config{
			SessionID:  "reload-session",
			RepoRoot:   repo,
			DBPath:     filepath.Join(stateDir, "hooks.db"),
			SocketPath: socketPath,
			Debounce:   20 * time.Millisecond,
		})
	}()

	client := unixHTTPClient(socketPath)
	var initial HooksResponse
	waitForJSON(t, client, http.MethodGet, "http://unix/hooks", nil, &initial)
	if len(initial.Hooks) != 0 {
		t.Fatalf("expected no initial hooks, got %+v", initial)
	}

	hooksDir := filepath.Join(repo, ".discobox", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestHook(t, hooksDir, "reload", "# name: Reload\n# type: file\n# pattern: \"*.txt\"\n", "echo reload\n", "Write-Output reload\n")

	var hooksResp HooksResponse
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		doJSON(t, client, http.MethodGet, "http://unix/hooks", nil, &hooksResp)
		if len(hooksResp.Hooks) == 1 && hooksResp.Hooks[0].Hook.ID == "reload" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(hooksResp.Hooks) != 1 || hooksResp.Hooks[0].Hook.ID != "reload" {
		t.Fatalf("daemon did not reload hook config: %+v", hooksResp)
	}

	var shutdown ShutdownResponse
	doJSON(t, client, http.MethodPost, "http://unix/shutdown", nil, &shutdown)
	if !shutdown.OK {
		t.Fatalf("unexpected shutdown response: %+v", shutdown)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down")
	}
}

func TestIsHookConfigPath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{path: ".discobox", want: true},
		{path: ".discobox/hooks", want: true},
		{path: ".discobox/hooks/lint.sh", want: true},
		{path: ".discobot/hooks/lint.sh", want: true},
		{path: "src/main.go"},
		{path: ".discobox-other/hooks/lint.sh"},
	}
	for _, tt := range tests {
		if got := isHookConfigPath(tt.path); got != tt.want {
			t.Fatalf("isHookConfigPath(%q) = %t, want %t", tt.path, got, tt.want)
		}
	}
}

func TestRunReconcilesStaleRunningHookOnStartup(t *testing.T) {
	repo := t.TempDir()
	hooksDir := filepath.Join(repo, ".discobox", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestHook(t, hooksDir, "review", "# name: Review\n# type: file\n# engine: script\n# phase: review\n# pattern: \"*.go\"\n", "echo review\n", "Write-Output review\n")

	dbPath := filepath.Join(t.TempDir(), "hooks.db")
	st, err := hookstore.Open(context.Background(), hookstore.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshDefinitions(context.Background(), []hooks.Hook{{ID: "review", Name: "Review", Type: hooks.HookTypeFile, Engine: hooks.HookEngineScript, Phase: "review"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Enqueue(context.Background(), []string{"review"}, []models.ChangedFile{{Path: "stale.go", Kind: watcher.Modified}}); err != nil {
		t.Fatal(err)
	}
	run, err := st.MarkRunning(context.Background(), "review", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	socketPath := filepath.Join(shorttmp.Dir(t), fmt.Sprintf("discobox-hooks-reconcile-test-%d.sock", time.Now().UnixNano()))
	defer os.Remove(socketPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Config{
			SessionID:  "test-session",
			RepoRoot:   repo,
			DBPath:     dbPath,
			SocketPath: socketPath,
			Version:    42,
			Debounce:   20 * time.Millisecond,
		})
	}()

	client := unixHTTPClient(socketPath)
	var status StatusResponse
	waitForJSON(t, client, http.MethodGet, "http://unix/status", nil, &status)
	if len(status.Hooks) != 1 || status.Hooks[0].Status != "queued" || status.Hooks[0].RunCount != 1 || status.Hooks[0].FailCount != 1 || status.Hooks[0].LastRunID != run.ID {
		t.Fatalf("expected stale running hook reconciled to queued failure, got %+v", status)
	}

	var shutdown ShutdownResponse
	doJSON(t, client, http.MethodPost, "http://unix/shutdown", nil, &shutdown)
	if !shutdown.OK {
		t.Fatalf("unexpected shutdown response: %+v", shutdown)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down")
	}
}

func TestPrepareSocketPathRejectsLiveSocket(t *testing.T) {
	socketPath := filepath.Join(shorttmp.Dir(t), "daemon.sock")
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer ln.Close()

	if err := prepareSocketPath(socketPath); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("expected live socket error, got %v", err)
	}
}

func TestPrepareSocketPathRemovesStaleSocket(t *testing.T) {
	socketPath := filepath.Join(shorttmp.Dir(t), "daemon.sock")
	if err := os.WriteFile(socketPath, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := prepareSocketPath(socketPath); err != nil {
		t.Fatalf("prepare stale socket path: %v", err)
	}
	if _, err := os.Stat(socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale socket removed, stat err=%v", err)
	}
}

func TestFlushBatchPersistsWatchedSnapshotAfterDurableProcessing(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitTestCommand(t, repo, "init")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "Test User")
	srcPath := filepath.Join(repo, "src")
	if err := os.MkdirAll(srcPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcPath, "app.go"), []byte("package src\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	hook := hooks.Hook{ID: "lint", Name: "Lint", Type: hooks.HookTypeFile, Engine: hooks.HookEngineScript, Pattern: "**/*.go"}
	if err := st.RefreshDefinitions(ctx, []hooks.Hook{hook}); err != nil {
		t.Fatalf("refresh definitions: %v", err)
	}
	r := &runtimeState{
		cfg:         Config{RepoRoot: repo},
		store:       st,
		discovery:   &parser.Discovery{Hooks: []hooks.Hook{hook}},
		ctx:         ctx,
		drainSignal: make(chan struct{}, 1),
	}
	snapshotTime := time.Now().UTC()
	snapshot := map[string]watcher.Entry{
		"src/app.go": {Path: "src/app.go", Size: 12, ModTime: snapshotTime},
	}
	r.addBatch([]watcher.Change{{Path: "src/app.go", Kind: watcher.Modified}}, snapshot)

	before, err := st.LoadWatchedSnapshot(ctx)
	if err != nil {
		t.Fatalf("load snapshot before flush: %v", err)
	}
	if before != nil {
		t.Fatalf("snapshot persisted before durable processing: %#v", before)
	}

	r.flushBatch()

	after, err := st.LoadWatchedSnapshot(ctx)
	if err != nil {
		t.Fatalf("load snapshot after flush: %v", err)
	}
	if _, ok := after["src/app.go"]; !ok {
		t.Fatalf("expected snapshot persisted after flush, got %#v", after)
	}
	pending, err := st.NextPending(ctx)
	if err != nil {
		t.Fatalf("next pending: %v", err)
	}
	if pending == nil || pending.HookID != "lint" || len(pending.ChangedFiles) != 1 || pending.ChangedFiles[0].Path != "src/app.go" {
		t.Fatalf("expected durable queued hook before checkpoint advance, got %#v", pending)
	}
}

// newCheckpointRuntime builds a runtime whose checkpoint already holds legacy.txt,
// a path outside the batch. A diff-based persist must leave it alone; a full
// snapshot rewrite drops it.
func newCheckpointRuntime(ctx context.Context, t *testing.T) (*runtimeState, *hookstore.Store, map[string]watcher.Entry) {
	t.Helper()
	repo := t.TempDir()
	gitTestCommand(t, repo, "init")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	modTime := time.Now().UTC()
	if err := st.ReplaceWatchedSnapshot(ctx, map[string]watcher.Entry{
		"app.go":      {Path: "app.go", Size: 1, ModTime: modTime},
		"legacy.txt":  {Path: "legacy.txt", Size: 2, ModTime: modTime},
		"removed.txt": {Path: "removed.txt", Size: 3, ModTime: modTime},
	}); err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}

	// removed.txt is gone from the watcher's snapshot and reported as deleted;
	// legacy.txt is absent from the snapshot but was never reported.
	snapshot := map[string]watcher.Entry{
		"app.go": {Path: "app.go", Size: 13, ModTime: modTime.Add(time.Minute)},
	}
	r := &runtimeState{
		cfg:         Config{RepoRoot: repo},
		store:       st,
		discovery:   &parser.Discovery{},
		ctx:         ctx,
		drainSignal: make(chan struct{}, 1),
	}
	r.addBatch([]watcher.Change{
		{Path: "app.go", Kind: watcher.Modified},
		{Path: "removed.txt", Kind: watcher.Deleted},
	}, snapshot)
	return r, st, snapshot
}

func TestFlushBatchPersistsOnlyChangedCheckpointPaths(t *testing.T) {
	ctx := context.Background()
	r, st, _ := newCheckpointRuntime(ctx, t)

	r.flushBatch()

	after, err := st.LoadWatchedSnapshot(ctx)
	if err != nil {
		t.Fatalf("load checkpoint: %v", err)
	}
	if got := after["app.go"]; got.Size != 13 {
		t.Fatalf("changed path not updated: %#v", after)
	}
	if _, ok := after["removed.txt"]; ok {
		t.Fatalf("deleted path still in checkpoint: %#v", after)
	}
	if _, ok := after["legacy.txt"]; !ok {
		t.Fatalf("checkpoint was rewritten in full instead of by diff: %#v", after)
	}
	if r.checkpointStale {
		t.Fatal("checkpoint marked stale after a successful write")
	}
}

func TestFlushBatchRewritesStaleCheckpointInFull(t *testing.T) {
	ctx := context.Background()
	r, st, snapshot := newCheckpointRuntime(ctx, t)
	r.checkpointStale = true

	r.flushBatch()

	after, err := st.LoadWatchedSnapshot(ctx)
	if err != nil {
		t.Fatalf("load checkpoint: %v", err)
	}
	if len(after) != len(snapshot) {
		t.Fatalf("stale checkpoint was not rewritten in full: %#v", after)
	}
	if _, ok := after["legacy.txt"]; ok {
		t.Fatalf("full rewrite kept a path outside the snapshot: %#v", after)
	}
	if r.checkpointStale {
		t.Fatal("checkpoint still stale after a successful rewrite")
	}
}

// A batch that never became durable is not in the checkpoint and will not be in
// any later diff either, so it has to force a full rewrite rather than be
// silently skipped.
func TestFlushBatchMarksCheckpointStaleWhenBatchIsNotRecorded(t *testing.T) {
	ctx := context.Background()
	r, st, _ := newCheckpointRuntime(ctx, t)
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	r.flushBatch()

	if !r.checkpointStale {
		t.Fatal("unrecorded batch did not mark the checkpoint stale")
	}
}

// A failed diff leaves the checkpoint missing that diff forever, so the next
// persist has to rewrite the whole snapshot rather than apply another diff.
func TestPersistWatchedCheckpointRecoversFromFailedWrite(t *testing.T) {
	ctx := context.Background()
	r, st, snapshot := newCheckpointRuntime(ctx, t)
	changes := []watcher.Change{{Path: "app.go", Kind: watcher.Modified}}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	r.persistWatchedCheckpoint(snapshot, changes)
	if !r.checkpointStale {
		t.Fatal("failed checkpoint write did not mark the checkpoint stale")
	}

	recovered, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open replacement store: %v", err)
	}
	defer recovered.Close()
	if err := recovered.ReplaceWatchedSnapshot(ctx, map[string]watcher.Entry{
		"legacy.txt": {Path: "legacy.txt", Size: 2},
	}); err != nil {
		t.Fatalf("seed replacement checkpoint: %v", err)
	}
	r.store = recovered

	r.persistWatchedCheckpoint(snapshot, changes)

	if r.checkpointStale {
		t.Fatal("checkpoint still stale after a successful rewrite")
	}
	after, err := recovered.LoadWatchedSnapshot(ctx)
	if err != nil {
		t.Fatalf("load checkpoint: %v", err)
	}
	if _, ok := after["legacy.txt"]; ok {
		t.Fatalf("recovery applied a diff instead of rewriting the snapshot: %#v", after)
	}
	if got := after["app.go"]; got.Size != 13 {
		t.Fatalf("recovery did not write the current snapshot: %#v", after)
	}
}

func TestFlushBatchQueuesWhenGitIgnoreFailsOpen(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	hook := hooks.Hook{ID: "lint", Name: "Lint", Type: hooks.HookTypeFile, Engine: hooks.HookEngineScript, Pattern: "**/*.go"}
	if err := st.RefreshDefinitions(ctx, []hooks.Hook{hook}); err != nil {
		t.Fatalf("refresh definitions: %v", err)
	}
	r := &runtimeState{
		cfg:         Config{RepoRoot: repo},
		store:       st,
		discovery:   &parser.Discovery{Hooks: []hooks.Hook{hook}},
		ctx:         ctx,
		drainSignal: make(chan struct{}, 1),
	}
	snapshotTime := time.Now().UTC()
	snapshot := map[string]watcher.Entry{
		"app.go": {Path: "app.go", Size: 13, ModTime: snapshotTime},
	}
	r.addBatch([]watcher.Change{{Path: "app.go", Kind: watcher.Modified}}, snapshot)

	r.flushBatch()

	pending, err := st.NextPending(ctx)
	if err != nil {
		t.Fatalf("next pending: %v", err)
	}
	if pending == nil || pending.HookID != "lint" || len(pending.ChangedFiles) != 1 || pending.ChangedFiles[0].Path != "app.go" {
		t.Fatalf("expected fail-open ignore path to queue hook, got %#v", pending)
	}
	events, err := st.ListEvents(ctx, hookstore.EventQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if !hasStoreEvent(events, "file.change.ignore.failed") {
		t.Fatalf("expected audited ignore failure event, got %#v", events)
	}
}

func TestInitialWorkingTreeChangesExpandsStagedRename(t *testing.T) {
	repo := t.TempDir()
	gitTestCommand(t, repo, "init")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "old.go"), []byte("package old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "add", "old.go")
	gitTestCommand(t, repo, "commit", "-m", "initial")
	gitTestCommand(t, repo, "mv", "old.go", "new.go")

	changes := initialWorkingTreeChanges(context.Background(), repo)
	if len(changes) != 2 {
		t.Fatalf("expected two rename changes, got %#v", changes)
	}
	want := []watcher.Change{
		{Path: "new.go", Kind: watcher.Created},
		{Path: "old.go", Kind: watcher.Deleted},
	}
	for i := range want {
		if changes[i] != want[i] {
			t.Fatalf("change %d = %#v, want %#v; all changes %#v", i, changes[i], want[i], changes)
		}
	}
}

func TestCaptureWorkspaceSnapshotIncludesUntrackedAndOmitsLargeFiles(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitTestCommand(t, repo, "init")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "add", "tracked.txt")
	gitTestCommand(t, repo, "commit", "-m", "initial")

	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\nchange\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "big.bin"), bytes.Repeat([]byte("x"), int(defaultSnapshotMaxFileBytes)+1), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	tempDir := filepath.Join(t.TempDir(), "session-tmp")
	r := &runtimeState{cfg: Config{RepoRoot: repo, TempDir: tempDir}, store: st, ctx: ctx}

	snapshot, err := r.captureWorkspaceSnapshot(ctx)
	if err != nil {
		t.Fatalf("capture snapshot: %v", err)
	}
	if snapshot == nil {
		t.Fatal("expected snapshot")
	}
	patch := string(snapshot.Patch)
	if !strings.Contains(patch, "tracked.txt") || !strings.Contains(patch, "new.txt") {
		t.Fatalf("snapshot patch missing tracked or untracked change:\n%s", patch)
	}
	if strings.Contains(patch, "big.bin") {
		t.Fatalf("snapshot patch captured oversized file:\n%s", patch)
	}
	if len(snapshot.OmittedFiles) != 1 || snapshot.OmittedFiles[0].Path != "big.bin" || snapshot.OmittedFiles[0].Reason != "too_large" {
		t.Fatalf("expected big.bin omission, got %#v", snapshot.OmittedFiles)
	}
	refs := gitTestOutput(t, repo, "for-each-ref", "--format=%(refname)", "refs/discobox", "refs/discobot")
	if strings.TrimSpace(refs) != "" {
		t.Fatalf("snapshot should not create git refs, got %q", refs)
	}
	if entries, err := os.ReadDir(tempDir); err != nil {
		t.Fatalf("read temp dir: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("snapshot temp dir should be clean after capture, got %d entries", len(entries))
	}
}

func TestCaptureWorkspaceSnapshotSkipsUnchangedOmittedOnlySnapshot(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitTestCommand(t, repo, "init")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "add", "tracked.txt")
	gitTestCommand(t, repo, "commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(repo, "big.bin"), bytes.Repeat([]byte("x"), int(defaultSnapshotMaxFileBytes)+1), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	r := &runtimeState{cfg: Config{RepoRoot: repo, TempDir: filepath.Join(t.TempDir(), "session-tmp")}, store: st, ctx: ctx}

	first, err := r.captureWorkspaceSnapshot(ctx)
	if err != nil {
		t.Fatalf("first capture: %v", err)
	}
	if first == nil {
		t.Fatal("expected first omitted-only snapshot")
	}
	second, err := r.captureWorkspaceSnapshot(ctx)
	if err != nil {
		t.Fatalf("second capture: %v", err)
	}
	if second != nil {
		t.Fatalf("expected unchanged omitted-only snapshot to be skipped, got %#v", second)
	}
	snapshots, err := st.ListWorkspaceSnapshots(ctx, 0)
	if err != nil {
		t.Fatalf("list snapshots: %v", err)
	}
	if len(snapshots) != 1 {
		t.Fatalf("expected one stored snapshot, got %d: %#v", len(snapshots), snapshots)
	}
}

func TestCaptureWorkspaceSnapshotRenamedFileRemovesOldPath(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitTestCommand(t, repo, "init")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "old.txt"), []byte("contents\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "add", "old.txt")
	gitTestCommand(t, repo, "commit", "-m", "initial")
	gitTestCommand(t, repo, "mv", "old.txt", "renamed.txt")

	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	r := &runtimeState{cfg: Config{RepoRoot: repo, TempDir: filepath.Join(t.TempDir(), "session-tmp")}, store: st, ctx: ctx}

	snapshot, err := r.captureWorkspaceSnapshot(ctx)
	if err != nil {
		t.Fatalf("capture snapshot: %v", err)
	}
	if snapshot == nil {
		t.Fatal("expected snapshot")
	}
	patch := string(snapshot.Patch)
	if !strings.Contains(patch, "old.txt") || !strings.Contains(patch, "renamed.txt") {
		t.Fatalf("snapshot patch should include both old and renamed paths:\n%s", patch)
	}
	got := map[string]watcher.ChangeKind{}
	for _, changed := range snapshot.ChangedFiles {
		got[changed.Path] = changed.Kind
	}
	if got["old.txt"] != watcher.Deleted || got["renamed.txt"] != watcher.Created {
		t.Fatalf("snapshot changed files = %#v, want old deleted and renamed created", snapshot.ChangedFiles)
	}
}

func TestNewRuntimeCleansSessionTempDir(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	tempDir := filepath.Join(t.TempDir(), "runtime", "tmp")
	staleDir := filepath.Join(tempDir, "snapshot-stale")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "index"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := newRuntime(ctx, Config{
		SessionID:  "session-temp-test",
		RepoRoot:   repo,
		DBPath:     filepath.Join(t.TempDir(), "hooks.db"),
		SocketPath: filepath.Join(t.TempDir(), "daemon.sock"),
		TempDir:    tempDir,
	})
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	defer r.cancel()
	defer r.store.Close()
	if _, err := os.Stat(filepath.Join(staleDir, "index")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale temp file stat err = %v, want not exist", err)
	}
	if entries, err := os.ReadDir(tempDir); err != nil {
		t.Fatalf("read temp dir: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("temp dir should be empty after startup cleanup, got %d entries", len(entries))
	}
}

func TestSnapshotLoopSchedulesAgainWhenChangeArrivesDuringSnapshot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan int, 2)
	releaseFirst := make(chan struct{})
	calls := 0
	r := &runtimeState{
		cfg:            Config{SnapshotDebounce: 10 * time.Millisecond},
		ctx:            ctx,
		cancel:         cancel,
		snapshotSignal: make(chan struct{}, 1),
		snapshotCapture: func(context.Context) (*hookstore.WorkspaceSnapshot, error) {
			calls++
			started <- calls
			if calls == 1 {
				<-releaseFirst
			}
			return &hookstore.WorkspaceSnapshot{ID: fmt.Sprintf("snap-%d", calls)}, nil
		},
	}
	go r.snapshotLoop()

	r.requestSnapshot()
	select {
	case got := <-started:
		if got != 1 {
			t.Fatalf("first snapshot call = %d", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first snapshot")
	}
	r.requestSnapshot()
	close(releaseFirst)
	select {
	case got := <-started:
		if got != 2 {
			t.Fatalf("second snapshot call = %d", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for rescheduled snapshot")
	}
}

func TestSnapshotLoopRateLimitsCaptures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan time.Time, 2)
	r := &runtimeState{
		cfg: Config{
			SnapshotDebounce:    10 * time.Millisecond,
			SnapshotMinInterval: 100 * time.Millisecond,
		},
		ctx:            ctx,
		cancel:         cancel,
		snapshotSignal: make(chan struct{}, 1),
		snapshotCapture: func(context.Context) (*hookstore.WorkspaceSnapshot, error) {
			started <- time.Now()
			return &hookstore.WorkspaceSnapshot{ID: "snap"}, nil
		},
	}
	go r.snapshotLoop()

	r.requestSnapshot()
	var first time.Time
	select {
	case first = <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first snapshot")
	}
	r.requestSnapshot()
	select {
	case got := <-started:
		t.Fatalf("second snapshot started too soon after %s", got.Sub(first))
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case second := <-started:
		if delta := second.Sub(first); delta < 90*time.Millisecond {
			t.Fatalf("second snapshot started after %s, want at least 90ms", delta)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for rate-limited second snapshot")
	}
}

func TestInitialWorkingTreeChanges(t *testing.T) {
	repo := t.TempDir()
	gitTestCommand(t, repo, "init")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "deleted.txt"), []byte("delete\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "add", ".")
	gitTestCommand(t, repo, "commit", "-m", "initial")

	if changes := initialWorkingTreeChanges(context.Background(), repo); len(changes) != 0 {
		t.Fatalf("clean repo initial changes = %#v, want none", changes)
	}

	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "deleted.txt")); err != nil {
		t.Fatal(err)
	}

	changes := initialWorkingTreeChanges(context.Background(), repo)
	got := map[string]watcher.ChangeKind{}
	for _, change := range changes {
		got[change.Path] = change.Kind
	}
	want := map[string]watcher.ChangeKind{
		"deleted.txt":   watcher.Deleted,
		"tracked.txt":   watcher.Modified,
		"untracked.txt": watcher.Created,
	}
	if len(got) != len(want) {
		t.Fatalf("initial changes = %#v, want %#v", changes, want)
	}
	for path, kind := range want {
		if got[path] != kind {
			t.Fatalf("change %s = %q, want %q; all changes %#v", path, got[path], kind, changes)
		}
	}
}

func hookStatusByID(ctx context.Context, t *testing.T, st *hookstore.Store, hookID string) hookstore.StatusRow {
	t.Helper()
	statuses, err := st.ListStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range statuses {
		if status.Hook.ID == hookID {
			return status
		}
	}
	t.Fatalf("missing hook status for %q: %#v", hookID, statuses)
	return hookstore.StatusRow{}
}

func testScriptHook(t *testing.T, repo, id string) hooks.Hook {
	t.Helper()
	path := writeTestHook(t, repo, id, "", "sleep 0.2\n", "Start-Sleep -Milliseconds 200\n")
	return hooks.Hook{ID: id, Name: id, Type: hooks.HookTypeFile, Engine: hooks.HookEngineScript, Pattern: "*.go", AbsPath: path, RelPath: filepath.Base(path), HasShebang: runtime.GOOS != "windows", Executable: true}
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition did not become true within %s", timeout)
}

func hasStoreEvent(events []hookstore.Event, eventType string) bool {
	for _, event := range events {
		if event.Type == eventType {
			return true
		}
	}
	return false
}

func gitTestCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, string(out))
	}
}

func gitTestOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return string(out)
}

func TestRecordObservedChangesDuplicatesDetailsIntoAuditEvent(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	r := &runtimeState{cfg: Config{RepoRoot: repo}, store: st}
	recorded, err := r.recordObservedChanges(ctx, []watcher.Change{{Path: "src/app.go", Kind: watcher.Modified}})
	if err != nil {
		t.Fatalf("record observed changes: %v", err)
	}
	if len(recorded) != 1 {
		t.Fatalf("expected one observed change, got %#v", recorded)
	}

	events, err := st.ListEvents(ctx, hookstore.EventQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(events) != 1 || events[0].Type != "file.change.observed" {
		t.Fatalf("expected file.change.observed event, got %#v", events)
	}
	details := events[0].Details
	if details["change_id"] != recorded[0].ID || details["path"] != "src/app.go" || details["kind"] != string(watcher.Modified) {
		t.Fatalf("event details do not duplicate observed change identity: %#v", details)
	}
	if _, ok := details["base_commit"]; !ok {
		t.Fatalf("event details missing base_commit: %#v", details)
	}
	if _, ok := details["diff"]; !ok {
		t.Fatalf("event details missing diff: %#v", details)
	}
	if _, ok := details["created_at"]; !ok {
		t.Fatalf("event details missing created_at: %#v", details)
	}
}

func TestEventsStreamSendsNewEvents(t *testing.T) {
	ctx := context.Background()
	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if _, err := st.RecordEvent(ctx, hookstore.Event{Type: "daemon.shutdown.requested", Details: map[string]any{"session_id": "s1", "repo_root": "/repo"}}); err != nil {
		t.Fatalf("record initial event: %v", err)
	}

	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := &runtimeState{store: st, ctx: rctx, cancel: cancel}
	server := httptest.NewServer(r.routes())
	defer server.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/events/stream?limit=10", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected stream status: %s", resp.Status)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("unexpected content type %q", got)
	}

	if _, err := st.RecordEvent(ctx, hookstore.Event{Type: "workspace.snapshot.failed", Message: "hello", Details: map[string]any{"repo_root": "/repo", "error": "boom"}}); err != nil {
		t.Fatalf("record streamed event: %v", err)
	}

	scanner := bufio.NewScanner(resp.Body)
	deadline := time.After(3 * time.Second)
	lines := make(chan string, 1)
	scanErr := make(chan error, 1)
	go func() {
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		scanErr <- scanner.Err()
	}()
	for {
		select {
		case line := <-lines:
			if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"type":"workspace.snapshot.failed"`) && strings.Contains(line, `"message":"hello"`) {
				return
			}
			if strings.Contains(line, `"type":"daemon.shutdown.requested"`) {
				t.Fatalf("stream replayed existing event: %q", line)
			}
		case err := <-scanErr:
			if err != nil {
				t.Fatalf("scan event stream: %v", err)
			}
			t.Fatal("event stream closed before expected event")
		case <-deadline:
			t.Fatal("timed out waiting for streamed event")
		}
	}
}

func hasEvent(events []model.Event, eventType, hookID string) bool {
	for _, event := range events {
		if event.Type == eventType && event.HookID == hookID {
			return true
		}
	}
	return false
}

func modelEventByType(events []model.Event, eventType, hookID string) *model.Event {
	for i := range events {
		if events[i].Type == eventType && events[i].HookID == hookID {
			return &events[i]
		}
	}
	return nil
}

func unixHTTPClient(socketPath string) *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
	}
	return &http.Client{Transport: transport, Timeout: 2 * time.Second}
}

func waitForJSON(t *testing.T, client *http.Client, method, url string, body any, out any) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		lastErr = tryJSON(client, method, url, body, out)
		if lastErr == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("request never succeeded: %v", lastErr)
}

func doJSON(t *testing.T, client *http.Client, method, url string, body any, out any) {
	t.Helper()
	if err := tryJSON(client, method, url, body, out); err != nil {
		t.Fatal(err)
	}
}

func tryJSON(client *http.Client, method, url string, body any, out any) error {
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s returned %s", method, url, resp.Status)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func TestIdleTimeoutShutsDownDaemon(t *testing.T) {
	repo := t.TempDir()
	stateDir := t.TempDir()
	socketPath := filepath.Join(shorttmp.Dir(t), fmt.Sprintf("discobox-hooks-idle-%d.sock", time.Now().UnixNano()))
	defer os.Remove(socketPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Config{
			SessionID:   "idle-session",
			RepoRoot:    repo,
			DBPath:      filepath.Join(stateDir, "hooks.db"),
			SocketPath:  socketPath,
			Debounce:    20 * time.Millisecond,
			IdleTimeout: 100 * time.Millisecond,
		})
	}()

	client := unixHTTPClient(socketPath)
	var ping PingResponse
	waitForJSON(t, client, http.MethodGet, "http://unix/ping", nil, &ping)

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("idle shutdown returned error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not shut down after the idle timeout")
	}
}

func TestNegativeIdleTimeoutKeepsDaemonRunning(t *testing.T) {
	repo := t.TempDir()
	stateDir := t.TempDir()
	socketPath := filepath.Join(shorttmp.Dir(t), fmt.Sprintf("discobox-hooks-noidle-%d.sock", time.Now().UnixNano()))
	defer os.Remove(socketPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Config{
			SessionID:   "no-idle-session",
			RepoRoot:    repo,
			DBPath:      filepath.Join(stateDir, "hooks.db"),
			SocketPath:  socketPath,
			Debounce:    20 * time.Millisecond,
			IdleTimeout: -1,
		})
	}()

	client := unixHTTPClient(socketPath)
	var ping PingResponse
	waitForJSON(t, client, http.MethodGet, "http://unix/ping", nil, &ping)

	select {
	case err := <-errCh:
		t.Fatalf("daemon exited with idle shutdown disabled: %v", err)
	case <-time.After(2 * time.Second):
	}
	doJSON(t, client, http.MethodGet, "http://unix/ping", nil, &ping)
}

func TestNewRuntimeAppliesDefaultIdleTimeout(t *testing.T) {
	repo := t.TempDir()
	stateDir := t.TempDir()
	base := Config{
		SessionID:  "defaults-session",
		RepoRoot:   repo,
		DBPath:     filepath.Join(stateDir, "hooks.db"),
		SocketPath: filepath.Join(stateDir, "daemon.sock"),
	}
	r, err := newRuntime(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { r.cancel(); _ = r.store.Close() }()
	if r.cfg.IdleTimeout != defaultIdleTimeout {
		t.Fatalf("unset idle timeout = %s, want %s", r.cfg.IdleTimeout, defaultIdleTimeout)
	}

	base.DBPath = filepath.Join(t.TempDir(), "hooks.db")
	base.IdleTimeout = -1
	disabled, err := newRuntime(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { disabled.cancel(); _ = disabled.store.Close() }()
	if disabled.cfg.IdleTimeout != -1 {
		t.Fatalf("negative idle timeout = %s, want it preserved", disabled.cfg.IdleTimeout)
	}
}

func TestWatchLoopAuditsPermissionErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permission bits do not deny reads on Windows")
	}
	ctx := t.Context()
	repo := t.TempDir()
	locked := filepath.Join(repo, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	lock := func(path string) {
		t.Helper()
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(path, 0o755); err != nil {
				t.Error(err)
			}
		})
		if _, err := os.ReadDir(path); !errors.Is(err, os.ErrPermission) {
			if err != nil {
				t.Fatal(err)
			}
			t.Skip("directory permission bits do not deny reads for this user")
		}
	}
	lock(locked)
	st, err := hookstore.Open(ctx, hookstore.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r := &runtimeState{cfg: Config{RepoRoot: repo}, store: st, ctx: ctx}
	w, err := watcher.New(repo, watcher.Options{PeriodicResync: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("new watcher with an unreadable subdirectory: %v", err)
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		r.watchLoop(w)
	}()
	t.Cleanup(func() {
		_ = w.Close()
		<-stopped
	})

	watchFailures := func(path string) int {
		t.Helper()
		events, err := st.ListEvents(ctx, hookstore.EventQuery{Limit: 100})
		if err != nil {
			t.Fatalf("list events: %v", err)
		}
		count := 0
		for _, event := range events {
			message, _ := event.Details["error"].(string)
			if event.Type != "watch.failed" || !strings.Contains(message, "open "+path+":") {
				continue
			}
			if event.Details["repo_root"] != repo || event.Details["repeats"] != float64(0) {
				t.Fatalf("unexpected watch.failed details: %#v", event.Details)
			}
			count++
		}
		return count
	}

	// An unreadable subdirectory generates a report at startup. Losing access
	// to the root after startup instead causes each periodic rescan to fail.
	deadline := time.Now().Add(3 * time.Second)
	for watchFailures(locked) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("unreadable subdirectory left no watch.failed audit event")
		}
		time.Sleep(10 * time.Millisecond)
	}
	lock(repo)
	deadline = time.Now().Add(3 * time.Second)
	for watchFailures(repo) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("unreadable watch root left no watch.failed audit event")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond) // Allow several more periodic rescans.
	if got := watchFailures(repo); got != 1 {
		t.Fatalf("unreadable watch root generated %d audit events, want 1", got)
	}
}

func TestWatchErrorDedupRecordsRepeatsOncePerInterval(t *testing.T) {
	d := watchErrorDedup{interval: time.Minute}
	t0 := time.Unix(1_700_000_000, 0)
	observe := func(msg string, at time.Duration, wantRepeats int, wantRecord bool) {
		t.Helper()
		repeats, record := d.observe(msg, t0.Add(at))
		if record != wantRecord || repeats != wantRepeats {
			t.Fatalf("observe(%q, +%s) = (%d, %t), want (%d, %t)", msg, at, repeats, record, wantRepeats, wantRecord)
		}
	}
	observe("scan: permission denied", 0, 0, true)
	for i := 1; i <= 59; i++ {
		observe("scan: permission denied", time.Duration(i)*time.Second, 0, false)
	}
	// A different error is recorded at once, without disturbing the first.
	observe("watch: too many open files", 30*time.Second, 0, true)
	// Once the interval has passed, the persistent error is recorded again with
	// the count of repeats suppressed in between.
	observe("scan: permission denied", time.Minute, 59, true)
	observe("scan: permission denied", time.Minute+time.Second, 0, false)
	// An error not seen for a whole interval is forgotten; seen again, it is new.
	observe("watch: too many open files", 2*time.Minute+time.Second, 0, true)
	if _, ok := d.seen["scan: permission denied"]; ok {
		t.Fatalf("error last seen over an interval ago was not forgotten: %#v", d.seen)
	}
}

func TestWatchErrorDedupKeepsCountOfErrorStillRepeating(t *testing.T) {
	d := watchErrorDedup{interval: time.Minute}
	t0 := time.Unix(1_700_000_000, 0)
	d.observe("a", t0)
	d.observe("a", t0.Add(59*time.Second))
	// "a" was recorded over an interval ago but seen recently, so another
	// error arriving must not forget it or its suppressed count.
	d.observe("b", t0.Add(61*time.Second))
	if repeats, record := d.observe("a", t0.Add(62*time.Second)); !record || repeats != 1 {
		t.Fatalf("observe(a) = (%d, %t), want (1, true)", repeats, record)
	}
}

func TestSecondDaemonLeavesRunningDaemonReachable(t *testing.T) {
	repo := t.TempDir()
	stateDir := t.TempDir()
	runtimeDir := shorttmp.Dir(t)
	socketPath := filepath.Join(runtimeDir, "daemon.sock")
	tempDir := filepath.Join(runtimeDir, "tmp")
	cfg := Config{
		SessionID:   "second-daemon-session",
		RepoRoot:    repo,
		DBPath:      filepath.Join(stateDir, "hooks.db"),
		SocketPath:  socketPath,
		TempDir:     tempDir,
		Debounce:    20 * time.Millisecond,
		IdleTimeout: -1,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstErr := make(chan error, 1)
	go func() { firstErr <- Run(ctx, cfg) }()

	client := unixHTTPClient(socketPath)
	var ping PingResponse
	waitForJSON(t, client, http.MethodGet, "http://unix/ping", nil, &ping)
	marker := filepath.Join(tempDir, "in-use")
	if err := os.WriteFile(marker, []byte("first daemon"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("second daemon err = %v, want socket already in use", err)
	}

	if _, err := os.Stat(socketPath); err != nil {
		t.Errorf("running daemon's socket after second daemon exits: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("running daemon's temp dir after second daemon exits: %v", err)
	}
	var again PingResponse
	if err := tryJSON(unixHTTPClient(socketPath), http.MethodGet, "http://unix/ping", nil, &again); err != nil {
		t.Errorf("running daemon unreachable after second daemon exits: %v", err)
	}
	// The second daemon must not have touched the running daemon's session
	// row: starting a session ends any open one as terminated.
	var events EventsResponse
	if err := tryJSON(unixHTTPClient(socketPath), http.MethodGet, "http://unix/events?limit=100", nil, &events); err != nil {
		t.Fatalf("list events: %v", err)
	}
	started := 0
	for _, event := range events.Events {
		switch event.Type {
		case "daemon.started":
			started++
		case "daemon.terminated", "daemon.shutdown":
			t.Errorf("second daemon recorded %s for the running daemon's session", event.Type)
		}
	}
	if started != 1 {
		t.Errorf("daemon.started events = %d, want 1 (only the running daemon)", started)
	}

	cancel()
	select {
	case <-firstErr:
	case <-time.After(10 * time.Second):
		t.Fatal("first daemon did not stop")
	}
}
