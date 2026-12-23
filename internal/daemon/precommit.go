package daemon

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/discobox-ai/hooks/internal/matcher"
	"github.com/discobox-ai/hooks/internal/models"
	"github.com/discobox-ai/hooks/internal/runner"
	"github.com/discobox-ai/hooks/internal/store"
	"github.com/discobox-ai/hooks/internal/watcher"
	"github.com/discobox-ai/hooks/pkg/api/model"
	"github.com/discobox-ai/hooks/pkg/hooks"
	idpkg "github.com/discobox-ai/x/id"
)

// defaultPreCommitTimeout bounds a gate when the request names no timeout.
const defaultPreCommitTimeout = 10 * time.Minute

// preCommitGateRetention is how long a finished gate can still be waited on
// by ID, for a client whose connection dropped just before it finished.
const preCommitGateRetention = 10 * time.Minute

// preCommitFinishGrace is how long a wait that reaches its gate's deadline
// keeps waiting for the gate to record the hook it stopped, so the client gets
// the timed-out result rather than an unfinished one.
const preCommitFinishGrace = 3 * time.Second

// preCommitAcquirePoll is how often a gate retries a hook that a queued run
// holds.
const preCommitAcquirePoll = 50 * time.Millisecond

// preCommitGates tracks the gates a daemon has started. Gates run one at a
// time (run), in the order they were requested.
type preCommitGates struct {
	run sync.Mutex

	mu      sync.Mutex
	gates   map[string]*preCommitGate
	running int
}

// active reports whether a gate is waiting to run or running.
func (g *preCommitGates) active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.running > 0
}

// add registers gate unless a gate with its ID exists, in which case it
// returns that one and false.
func (g *preCommitGates) add(gate *preCommitGate, now time.Time) (*preCommitGate, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gates == nil {
		g.gates = map[string]*preCommitGate{}
	}
	for id, old := range g.gates {
		if finished := old.finished(); !finished.IsZero() && now.Sub(finished) > preCommitGateRetention {
			delete(g.gates, id)
		}
	}
	if existing, ok := g.gates[gate.id]; ok {
		return existing, false
	}
	g.gates[gate.id] = gate
	g.running++
	return gate, true
}

func (g *preCommitGates) get(id string) (*preCommitGate, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	gate, ok := g.gates[id]
	return gate, ok
}

func (g *preCommitGates) finish() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.running--
}

// preCommitGate is one commit's run of the pre-commit hooks.
type preCommitGate struct {
	id       string
	done     chan struct{}
	deadline time.Time

	mu         sync.Mutex
	resp       model.PreCommitResponse
	finishedAt time.Time
}

func (g *preCommitGate) snapshot() model.PreCommitResponse {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.resp
	out.Hooks = append([]model.PreCommitHookResult{}, g.resp.Hooks...)
	return out
}

func (g *preCommitGate) setHook(i int, res model.PreCommitHookResult) {
	g.mu.Lock()
	g.resp.Hooks[i] = res
	g.mu.Unlock()
}

func (g *preCommitGate) finished() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.finishedAt
}

// preCommit serves POST /pre-commit: it waits on the gate named by GateID when
// this daemon has one, and otherwise starts one for the staged files (under
// GateID when the client chose one), then waits up to timeout for it to
// finish. A client that lost its connection repeats the same request: it
// reattaches to the running gate, or, if the daemon restarted and lost it,
// starts the gate again.
func (r *runtimeState) preCommit(ctx context.Context, req model.PreCommitRequest, timeout time.Duration) (model.PreCommitResponse, error) {
	if timeout <= 0 {
		timeout = defaultPreCommitTimeout
	}
	if req.GateID != "" {
		if gate, ok := r.gates.get(req.GateID); ok {
			return r.waitPreCommitGate(ctx, gate, timeout), nil
		}
	}
	gate, err := r.startPreCommitGate(req, timeout)
	if err != nil {
		return model.PreCommitResponse{}, err
	}
	return r.waitPreCommitGate(ctx, gate, timeout), nil
}

// waitPreCommitGate waits up to timeout for gate to finish. A wait that ends
// at or after the gate's deadline gives the gate preCommitFinishGrace more to
// record the hook it stopped.
func (r *runtimeState) waitPreCommitGate(ctx context.Context, gate *preCommitGate, timeout time.Duration) model.PreCommitResponse {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-gate.done:
		return gate.snapshot()
	case <-t.C:
	case <-ctx.Done():
		return gate.snapshot()
	case <-r.ctx.Done():
		return gate.snapshot()
	}
	if time.Now().Before(gate.deadline) {
		return gate.snapshot()
	}
	grace := time.NewTimer(preCommitFinishGrace)
	defer grace.Stop()
	select {
	case <-gate.done:
	case <-grace.C:
	case <-ctx.Done():
	case <-r.ctx.Done():
	}
	return gate.snapshot()
}

// startPreCommitGate selects the hooks for the staged files and starts the
// gate in the background, so it keeps running when the requesting client's
// connection drops. The gate's deadline starts now, so time spent behind an
// earlier gate counts against it.
func (r *runtimeState) startPreCommitGate(req model.PreCommitRequest, timeout time.Duration) (*preCommitGate, error) {
	staged := make([]watcher.Change, 0, len(req.StagedFiles))
	for _, f := range req.StagedFiles {
		staged = append(staged, watcher.Change{Path: f.Path, Kind: stagedChangeKind(f.Kind)})
	}
	disc := r.currentDiscovery()
	selection, err := matcher.MatchPreCommit(disc.Hooks, staged, disc.GlobalIgnore)
	if err != nil {
		return nil, err
	}
	id := req.GateID
	if id == "" {
		if id, err = idpkg.New("hkgate"); err != nil {
			return nil, err
		}
	}
	now := time.Now()
	gate := &preCommitGate{id: id, done: make(chan struct{}), deadline: now.Add(timeout)}
	gate.resp = model.PreCommitResponse{GateID: id, Hooks: make([]model.PreCommitHookResult, len(selection.Matches))}
	for i, m := range selection.Matches {
		gate.resp.Hooks[i] = model.PreCommitHookResult{HookID: m.HookID, Status: model.PreCommitHookPending}
	}
	gate, added := r.gates.add(gate, now)
	if !added {
		// Another request started this gate first.
		return gate, nil
	}
	r.touch()

	stagedPaths := make([]string, 0, len(staged))
	for _, ch := range staged {
		stagedPaths = append(stagedPaths, ch.Path)
	}
	sort.Strings(stagedPaths)
	selected := make([]string, 0, len(selection.Matches))
	for _, m := range selection.Matches {
		selected = append(selected, m.HookID)
	}
	unmatched := make([]string, 0, len(selection.Unmatched))
	for _, h := range selection.Unmatched {
		unmatched = append(unmatched, h.ID)
	}
	_ = r.recordEvent("precommit.gate.requested", "", "", "pre-commit gate requested", map[string]any{
		"gate_id":       id,
		"index_tree":    req.IndexTree,
		"staged_paths":  stagedPaths,
		"hook_ids":      selected,
		"unmatched_ids": unmatched,
	})

	go func() {
		defer r.gates.finish()
		r.gates.run.Lock()
		defer r.gates.run.Unlock()
		gctx, cancel := context.WithDeadline(r.ctx, gate.deadline)
		defer cancel()
		r.runPreCommitGate(gctx, gate, selection.Matches, req.IndexTree)
	}()
	return gate, nil
}

// runPreCommitGate runs the selected hooks one at a time, outside the hook
// queue, and finishes the gate.
func (r *runtimeState) runPreCommitGate(ctx context.Context, gate *preCommitGate, matches []matcher.MatchedHook, indexTree string) {
	_ = r.recordEvent("precommit.gate.started", "", "", "pre-commit gate started", map[string]any{"gate_id": gate.id, "hooks": len(matches)})
	timedOut := false
	for i, m := range matches {
		res := r.runPreCommitGateHook(ctx, gate, i, m, indexTree)
		gate.setHook(i, res)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			timedOut = true
		}
	}

	resp := gate.snapshot()
	passed := !timedOut
	failed := []string{}
	skipped := []string{}
	for _, h := range resp.Hooks {
		switch h.Status {
		case model.PreCommitHookSuccess:
		case model.PreCommitHookSkipped:
			skipped = append(skipped, h.HookID)
		default:
			passed = false
			failed = append(failed, h.HookID)
		}
	}
	gate.mu.Lock()
	gate.resp.Done = true
	gate.resp.Passed = passed
	gate.resp.TimedOut = timedOut
	gate.finishedAt = time.Now()
	gate.mu.Unlock()
	close(gate.done)
	r.touch()
	_ = r.recordEvent("precommit.gate.finished", "", "", "pre-commit gate finished", map[string]any{
		"gate_id":          gate.id,
		"passed":           passed,
		"timed_out":        timedOut,
		"failed_hook_ids":  failed,
		"skipped_hook_ids": skipped,
	})
}

// runPreCommitGateHook runs one selected hook for the gate, unless the gate
// has run out of time or the hook is paused.
func (r *runtimeState) runPreCommitGateHook(ctx context.Context, gate *preCommitGate, i int, m matcher.MatchedHook, indexTree string) model.PreCommitHookResult {
	out := model.PreCommitHookResult{HookID: m.HookID}
	if reason, err := r.preCommitPauseReason(m.HookID); err != nil {
		out.Status = model.PreCommitHookFailure
		out.Error = err.Error()
		return out
	} else if reason != "" {
		out.Status = model.PreCommitHookSkipped
		out.Reason = reason
		return out
	}
	// One hook never runs twice at once: wait for a queued run of it to end.
	for !r.manager.TryAcquireHook(m.HookID) {
		select {
		case <-ctx.Done():
			out.Status = model.PreCommitHookFailure
			out.Error = preCommitStopReason(ctx)
			return out
		case <-time.After(preCommitAcquirePoll):
		}
	}
	defer func() {
		r.manager.SetHookRunning(m.HookID, false)
		r.touch()
		r.signalDrain()
	}()
	if ctx.Err() != nil {
		out.Status = model.PreCommitHookFailure
		out.Error = preCommitStopReason(ctx)
		return out
	}
	gate.setHook(i, model.PreCommitHookResult{HookID: m.HookID, Status: model.PreCommitHookRunning})
	return r.runPreCommitHook(ctx, gate.id, m.Hook, store.ChangedFilesFromWatcher(m.Changes), indexTree)
}

// preCommitPauseReason reports why a paused hook is skipped by the gate, or ""
// when it runs. Pausing means "don't run this", whoever asks.
func (r *runtimeState) preCommitPauseReason(hookID string) (string, error) {
	paused, err := r.globalPaused()
	if err != nil {
		return "", err
	}
	if paused {
		return "globally_paused", nil
	}
	statuses, err := r.store.ListStatus(r.ctx)
	if err != nil {
		return "", err
	}
	for _, st := range statuses {
		if st.Hook.ID == hookID && st.Paused {
			return "paused", nil
		}
	}
	return "", nil
}

func preCommitStopReason(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "pre-commit gate timed out before the hook started"
	}
	return "hook daemon stopped before the hook started"
}

// runPreCommitHook runs one hook for a gate. Its run row, output, events and
// status are recorded like a queued run's, but its result never blocks or
// unblocks the queue.
func (r *runtimeState) runPreCommitHook(ctx context.Context, gateID string, h hooks.Hook, files []models.ChangedFile, indexTree string) model.PreCommitHookResult {
	out := model.PreCommitHookResult{HookID: h.ID}
	r.touch()
	changedPaths := make([]string, 0, len(files))
	for _, f := range files {
		changedPaths = append(changedPaths, f.Path)
	}
	sort.Strings(changedPaths)
	// Store writes use the daemon context, so a gate that times out still
	// records its run.
	runRow, err := r.store.MarkPreCommitRunning(r.ctx, h.ID, files)
	if err != nil {
		out.Status = model.PreCommitHookFailure
		out.ExitCode = runner.ExitCodeStartup
		out.Error = err.Error()
		return out
	}
	out.RunID = runRow.ID
	_ = r.recordEvent("hook.run.started", h.ID, runRow.ID, "pre-commit hook run started", map[string]any{"changed_files": len(changedPaths), "changed_paths": changedPaths, "change_ids": []string{}, "invocation_id": runRow.InvocationID, "trigger": models.RunTriggerPreCommit, "gate_id": gateID})
	logs := &hookLogWriter{runtime: r, hookID: h.ID, runID: runRow.ID}
	res := runner.Run(ctx, runner.Request{Hook: runnerHookDefinition(h), SessionID: r.cfg.SessionID, RepoRoot: r.cfg.RepoRoot, Workspace: r.cfg.RepoRoot, RunID: runRow.ID, ChangedFiles: changedPaths, TempDir: r.cfg.TempDir, IndexTree: indexTree, DBPath: r.cfg.DBPath, SocketPath: r.cfg.SocketPath, OutputWriter: logs})
	logs.finish(res)
	status := hooks.StatusSuccess
	if !res.Success {
		status = hooks.StatusFailure
	}
	errMsg := ""
	if res.Err != nil {
		errMsg = res.Err.Error()
	}
	if err := r.store.FinishPreCommitRun(r.ctx, runRow.ID, models.RunResult{Status: status, ExitCode: res.ExitCode, Error: errMsg, ChangedFilesOmitted: res.ChangedFilesOmitted, FinishedAt: time.Now().UTC()}); err != nil && errMsg == "" {
		errMsg = err.Error()
	}
	_ = r.recordEvent("hook.run.finished", h.ID, runRow.ID, "pre-commit hook run finished", map[string]any{"status": string(status), "exit_code": res.ExitCode, "success": res.Success, "error": errMsg, "trigger": models.RunTriggerPreCommit, "gate_id": gateID})
	out.Status = string(status)
	out.ExitCode = res.ExitCode
	out.Error = errMsg
	out.Output = res.Output
	return out
}

// stagedChangeKind maps a staged file's kind to a watcher change kind.
func stagedChangeKind(kind string) watcher.ChangeKind {
	switch watcher.ChangeKind(kind) {
	case watcher.Created, watcher.Deleted:
		return watcher.ChangeKind(kind)
	default:
		return watcher.Modified
	}
}
