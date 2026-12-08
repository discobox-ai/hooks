package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/discobox-ai/hooks/internal/lspclient"
	"github.com/discobox-ai/hooks/internal/runner"
	"github.com/discobox-ai/hooks/internal/store"
	"github.com/discobox-ai/hooks/internal/watcher"
	hooks "github.com/discobox-ai/hooks/pkg/hooks"
)

var defaultLSPRestartDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}

const defaultLSPHealthyDuration = time.Minute

type lspRuntime struct {
	// runtimeState.mu protects lifecycle state. updates serializes document
	// writes with client replacement and is never held by diagnostic callbacks.
	updates   sync.Mutex
	hook      hooks.Hook
	client    *lspclient.Client
	ctx       context.Context
	cancel    context.CancelFunc
	starting  bool
	failed    bool
	open      map[string]struct{}
	pending   []watcher.Change
	updateErr error
}

func (r *runtimeState) syncLSPHooks() {
	disc := r.currentDiscovery()
	wanted := map[string]hooks.Hook{}
	for _, hook := range disc.Hooks {
		if hook.IsLSP() {
			wanted[hook.ID] = hook
		}
	}

	var registered []string
	r.mu.Lock()
	for id, rt := range r.lspClients {
		if _, ok := wanted[id]; ok {
			continue
		}
		delete(r.lspClients, id)
		r.clearPendingLSPHookLocked(id)
		if rt.cancel != nil {
			rt.cancel()
		}
	}
	for id, hook := range wanted {
		if existing, ok := r.lspClients[id]; ok {
			existing.hook = hook
			continue
		}
		// The language server starts lazily on the first change that matches
		// the hook's pattern; see handleLSPHookChanges.
		rt := &lspRuntime{hook: hook, open: map[string]struct{}{}}
		r.lspClients[id] = rt
		registered = append(registered, id)
	}
	r.mu.Unlock()

	// A newly registered hook has no server running yet, so its persisted state
	// belongs to a previous daemon session. If that state was a failure, eagerly
	// start the server to re-verify it and hopefully clear stale errors; a clean
	// hook stays lazy and starts on the first matching change.
	for _, id := range registered {
		failing, err := r.store.LSPHookInFailure(r.ctx, id)
		if err != nil || !failing {
			continue
		}
		r.mu.Lock()
		rt := r.lspClients[id]
		r.mu.Unlock()
		if rt == nil {
			continue
		}
		hook := wanted[id]
		r.activateLSPHook(hook, rt, r.lspSeedChanges(r.ctx, hook))
	}
}

func (r *runtimeState) superviseLSPHook(ctx context.Context, hook hooks.Hook, rt *lspRuntime) {
	defer r.lspWorkers.Done()
	delays := r.lspRestartDelays
	if delays == nil {
		delays = defaultLSPRestartDelays
	}
	healthyDuration := r.lspHealthyDuration
	if healthyDuration == 0 {
		healthyDuration = defaultLSPHealthyDuration
	}
	retries := 0
	for ctx.Err() == nil {
		r.mu.Lock()
		hook = rt.hook
		r.mu.Unlock()
		client, err := r.startLSPHook(ctx, hook, rt, retries > 0)
		if err == nil {
			started := time.Now()
			r.installLSPClient(ctx, hook, rt, client)
			select {
			case <-ctx.Done():
				_ = client.Close()
				return
			case <-client.Done():
			}
			if ctx.Err() != nil {
				_ = client.Close()
				return
			}
			if time.Since(started) >= healthyDuration {
				retries = 0
			}
			err = r.disconnectLSPClient(hook, rt)
			_ = client.Close()
			if err == nil {
				err = fmt.Errorf("language server exited")
				if stderr := strings.TrimSpace(client.Stderr()); stderr != "" {
					err = fmt.Errorf("language server exited: %s", stderr)
				}
			}
			_ = r.recordEvent("lsp.exited", hook.ID, "", "language server exited", map[string]any{"error": err.Error()})
		}
		if ctx.Err() != nil {
			return
		}
		if (client == nil && retries == 0) || retries == len(delays) {
			r.failLSPHook(hook, rt, err)
			return
		}
		delay := delays[retries]
		retries++
		_ = r.recordEvent("lsp.restarting", hook.ID, "", "language server restart scheduled", map[string]any{"attempt": retries, "delay_ms": delay.Milliseconds(), "error": err.Error()})
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (r *runtimeState) startLSPHook(ctx context.Context, hook hooks.Hook, rt *lspRuntime, replacement bool) (*lspclient.Client, error) {
	r.mu.Lock()
	if r.lspClients[hook.ID] != rt || ctx.Err() != nil {
		r.mu.Unlock()
		return nil, context.Canceled
	}
	_ = r.store.SetLSPHookRunning(ctx, hook.ID)
	r.mu.Unlock()
	_ = r.recordEvent("lsp.starting", hook.ID, "", "language server starting", map[string]any{"language_id": hook.LanguageID, "path": hook.RelPath})
	req := runner.Request{
		Hook: runner.HookDefinition{
			ID:      hook.ID,
			Name:    hook.Name,
			Type:    string(hook.Type),
			Engine:  string(hook.Engine),
			Path:    hook.RelPath,
			Pattern: hook.Pattern,
			Command: hook.AbsPath,
		},
		SessionID:  r.cfg.SessionID,
		RepoRoot:   r.cfg.RepoRoot,
		Workspace:  r.cfg.RepoRoot,
		DBPath:     r.cfg.DBPath,
		SocketPath: r.cfg.SocketPath,
	}
	var initializeTimeout time.Duration
	if replacement {
		initializeTimeout = 10 * time.Second
	}
	return lspclient.Start(ctx, lspclient.Options{
		InitializeTimeout: initializeTimeout,
		Command:           hook.AbsPath,
		RepoRoot:          r.cfg.RepoRoot,
		LanguageID:        hook.LanguageID,
		Env:               runner.BuildEnv(req, "[]"),
		OnDiagnostic: func(uri string, diagnostics []lspclient.Diagnostic) {
			if ctx.Err() != nil || !r.isCurrentLSPRuntime(hook.ID, rt) {
				return
			}
			currentHook := hook
			if h, ok := r.hookByID(hook.ID); ok {
				currentHook = h
			}
			r.recordLSPDiagnostics(ctx, currentHook, uri, diagnostics)
		},
	})
}

func (r *runtimeState) installLSPClient(ctx context.Context, hook hooks.Hook, rt *lspRuntime, client *lspclient.Client) {
	rt.updates.Lock()
	defer rt.updates.Unlock()
	r.mu.Lock()
	if r.lspClients[hook.ID] != rt || ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	rt.client = client
	rt.starting = false
	pending := rt.pending
	rt.pending = nil
	r.mu.Unlock()

	_ = r.store.SetLSPHookReady(ctx, hook.ID)
	_ = r.recordEvent("lsp.started", hook.ID, "", "language server started", map[string]any{"language_id": hook.LanguageID, "path": hook.RelPath})
	latest := make(map[string]int, len(pending))
	for i, change := range pending {
		latest[change.Path] = i
	}
	replay := pending[:0]
	for i, change := range pending {
		if latest[change.Path] == i {
			replay = append(replay, change)
		}
	}
	r.updateLSPDocuments(ctx, hook, rt, client, replay)
	r.mu.Lock()
	if r.lspClients[hook.ID] == rt && rt.updateErr == nil {
		select {
		case <-client.Done():
			// The supervisor will carry this marker into recovery.
		default:
			delete(r.pendingLSP, lspPendingKey(hook.ID, lspStartupKey(hook.ID)))
		}
	}
	r.mu.Unlock()
	r.signalDrain()
}

func (r *runtimeState) disconnectLSPClient(hook hooks.Hook, rt *lspRuntime) error {
	rt.updates.Lock()
	defer rt.updates.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lspClients[hook.ID] != rt {
		return nil
	}
	rt.client = nil
	rt.starting = true
	r.clearPendingLSPHookLocked(hook.ID)
	r.markPendingLSPLocked(hook.ID, lspStartupKey(hook.ID))
	_ = r.store.SetLSPHookRunning(r.ctx, hook.ID)
	replay := make([]watcher.Change, 0, len(rt.open)+len(rt.pending))
	for path := range rt.open {
		replay = append(replay, watcher.Change{Path: path, Kind: watcher.Modified})
	}
	rt.pending = append(replay, rt.pending...)
	clear(rt.open)
	err := rt.updateErr
	rt.updateErr = nil
	return err
}

func (r *runtimeState) failLSPHook(hook hooks.Hook, rt *lspRuntime, err error) {
	r.mu.Lock()
	if r.lspClients[hook.ID] != rt {
		r.mu.Unlock()
		return
	}
	_ = r.store.SetLSPHookError(r.ctx, hook.ID, err.Error())
	rt.cancel()
	rt.cancel = nil
	rt.starting = false
	rt.failed = true
	rt.pending = nil
	r.clearPendingLSPHookLocked(hook.ID)
	r.lastActivity = time.Now().UTC()
	r.mu.Unlock()
	_ = r.recordEvent("lsp.failed", hook.ID, "", "language server failed", map[string]any{"error": err.Error()})
}

// requestLSPRun activates an LSP hook in response to an explicit run request.
// An idle server is started (seeded with the working-tree files matching the
// hook pattern so it produces diagnostics immediately); a running server is
// refreshed against those same files. It reports whether a runtime was found.
// The server outlives the request, so all work uses the daemon context.
func (r *runtimeState) requestLSPRun(hookID string, _ bool) (bool, error) {
	r.mu.Lock()
	rt := r.lspClients[hookID]
	if rt == nil {
		r.mu.Unlock()
		return false, nil
	}
	hook := rt.hook
	r.mu.Unlock()
	r.activateLSPHook(hook, rt, r.lspSeedChanges(r.ctx, hook))
	return true, nil
}

// activateLSPHook starts an idle language server (seeding it with the given
// changes so it publishes diagnostics) or refreshes a running one against those
// changes. Starting clears any diagnostics via SetLSPHookRunning, so a restart-
// triggered re-verify replaces stale rows with the server's fresh evaluation.
func (r *runtimeState) activateLSPHook(hook hooks.Hook, rt *lspRuntime, seed []watcher.Change) {
	r.mu.Lock()
	if r.lspClients[hook.ID] != rt || r.ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	if rt.client == nil {
		rt.pending = append(rt.pending, seed...)
		if !rt.starting {
			r.launchLSPLocked(hook, rt)
		}
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	if len(seed) > 0 {
		go r.handleLSPHookChanges(hook, seed)
	}
}

func (r *runtimeState) launchLSPLocked(hook hooks.Hook, rt *lspRuntime) {
	ctx, cancel := context.WithCancel(r.ctx)
	rt.ctx = ctx
	rt.cancel = cancel
	rt.starting = true
	rt.failed = false
	r.markPendingLSPLocked(hook.ID, lspStartupKey(hook.ID))
	r.lspWorkers.Add(1)
	go r.superviseLSPHook(ctx, hook, rt)
}

// lspSeedChanges returns the current working-tree changes matching the hook
// pattern, used to prime a language server started by an explicit run request.
func (r *runtimeState) lspSeedChanges(ctx context.Context, hook hooks.Hook) []watcher.Change {
	all := initialWorkingTreeChanges(ctx, r.cfg.RepoRoot)
	seed := make([]watcher.Change, 0, len(all))
	for _, change := range all {
		if matched, err := lspDiagnosticPathMatchesHook(hook, change.Path); err == nil && matched {
			seed = append(seed, change)
		}
	}
	return seed
}

func (r *runtimeState) handleLSPChanges(changes []watcher.Change) {
	if len(changes) == 0 {
		return
	}
	disc := r.currentDiscovery()
	for _, hook := range disc.Hooks {
		if !hook.IsLSP() {
			continue
		}
		r.handleLSPHookChanges(hook, changes)
	}
}

func (r *runtimeState) isCurrentLSPRuntime(hookID string, rt *lspRuntime) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return rt != nil && r.lspClients[hookID] == rt
}

func (r *runtimeState) handleLSPHookChanges(hook hooks.Hook, changes []watcher.Change) {
	r.mu.Lock()
	rt := r.lspClients[hook.ID]
	r.mu.Unlock()
	if rt == nil {
		return
	}
	rt.updates.Lock()
	defer rt.updates.Unlock()
	r.mu.Lock()
	if r.lspClients[hook.ID] != rt || r.ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	hook = rt.hook
	client := rt.client
	if client == nil {
		if !rt.failed && (rt.starting || lspChangesMatchHookPattern(hook, changes)) {
			rt.pending = append(rt.pending, changes...)
			if !rt.starting {
				r.launchLSPLocked(hook, rt)
			}
		}
		r.mu.Unlock()
		return
	}
	if rt.updateErr != nil {
		rt.pending = append(rt.pending, changes...)
		r.mu.Unlock()
		return
	}
	ctx := rt.ctx
	r.mu.Unlock()
	r.updateLSPDocuments(ctx, hook, rt, client, changes)
}

func (r *runtimeState) updateLSPDocuments(ctx context.Context, hook hooks.Hook, rt *lspRuntime, client *lspclient.Client, changes []watcher.Change) {
	watchChanges := lspFileChanges(r.cfg.RepoRoot, client, changes)
	if len(watchChanges) > 0 {
		notifyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := client.DidChangeWatchedFiles(notifyCtx, watchChanges)
		cancel()
		if err != nil {
			r.mu.Lock()
			if ctx.Err() != nil {
				r.mu.Unlock()
				return
			}
			rt.pending = append(rt.pending, changes...)
			rt.updateErr = fmt.Errorf("workspace notification failed: %w", err)
			r.markPendingLSPLocked(hook.ID, lspStartupKey(hook.ID))
			r.mu.Unlock()
			client.Disconnect()
			_ = r.recordEvent("lsp.workspace.update.failed", hook.ID, "", "language server workspace update failed", map[string]any{"changes": len(watchChanges), "error": err.Error()})
			return
		}
	}
	for _, change := range changes {
		path := filepath.ToSlash(strings.TrimSpace(change.Path))
		if path == "" {
			continue
		}
		matched, err := lspDiagnosticPathMatchesHook(hook, path)
		if err != nil {
			_ = r.store.SetLSPHookError(ctx, hook.ID, err.Error())
			_ = r.recordEvent("lsp.update.failed", hook.ID, "", "language server file match failed", map[string]any{"path": path, "kind": string(change.Kind), "error": err.Error()})
			continue
		}
		if !matched {
			continue
		}
		uri := lspclient.FileURI(filepath.Join(r.cfg.RepoRoot, filepath.FromSlash(path)))
		notifyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = nil
		if change.Kind == watcher.Deleted {
			_, wasOpen := rt.open[path]
			delete(rt.open, path)
			if wasOpen {
				err = client.DidClose(notifyCtx, path)
			}
			if storeErr := r.store.ReplaceDiagnosticsForURI(ctx, hook.ID, uri, path, nil); storeErr != nil && err == nil {
				err = storeErr
			}
		} else {
			r.mu.Lock()
			if ctx.Err() == nil {
				r.markPendingLSPLocked(hook.ID, uri)
			}
			r.mu.Unlock()
			_, wasOpen := rt.open[path]
			rt.open[path] = struct{}{}
			if wasOpen {
				err = client.DidChange(notifyCtx, path)
			} else {
				err = client.DidOpen(notifyCtx, path)
			}
			if err == nil {
				err = client.DidSave(notifyCtx, path)
			}
		}
		cancel()
		if change.Kind == watcher.Deleted {
			r.clearPendingLSP(ctx, hook.ID, uri)
		}
		if err != nil {
			r.clearPendingLSP(ctx, hook.ID, uri)
			_ = r.store.SetLSPHookError(ctx, hook.ID, err.Error())
			_ = r.recordEvent("lsp.update.failed", hook.ID, "", fmt.Sprintf("language server file update failed: %s %s: %v", change.Kind, path, err), map[string]any{"path": path, "kind": string(change.Kind), "error": err.Error()})
			continue
		}
		_ = r.recordEvent("lsp.file.updated", hook.ID, "", fmt.Sprintf("language server file updated: %s %s", change.Kind, path), map[string]any{"path": path, "kind": string(change.Kind)})
	}
	r.touch()
}

func (r *runtimeState) recordLSPDiagnostics(ctx context.Context, hook hooks.Hook, uri string, diagnostics []lspclient.Diagnostic) {
	path := lspclient.PathFromURI(r.cfg.RepoRoot, uri)
	matched, err := lspDiagnosticPathMatchesHook(hook, path)
	if err != nil {
		r.clearPendingLSP(ctx, hook.ID, uri)
		_ = r.store.SetLSPHookError(ctx, hook.ID, err.Error())
		_ = r.recordEvent("lsp.diagnostics.persist.failed", hook.ID, "", "language server diagnostics persist failed", map[string]any{"uri": uri, "path": path, "error": err.Error()})
		return
	}
	if !matched {
		if err := r.store.ReplaceDiagnosticsForURI(ctx, hook.ID, uri, path, nil); err != nil {
			r.clearPendingLSP(ctx, hook.ID, uri)
			_ = r.store.SetLSPHookError(ctx, hook.ID, err.Error())
			_ = r.recordEvent("lsp.diagnostics.persist.failed", hook.ID, "", "language server diagnostics persist failed", map[string]any{"uri": uri, "path": path, "error": err.Error()})
			return
		}
		r.clearPendingLSP(ctx, hook.ID, uri)
		return
	}
	filtered := make([]store.Diagnostic, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		if !severityIncluded(diagnostic.Severity, hook.MinSeverity) {
			continue
		}
		filtered = append(filtered, store.Diagnostic{
			HookID:    hook.ID,
			URI:       diagnostic.URI,
			Path:      diagnostic.Path,
			Severity:  diagnostic.Severity,
			Source:    diagnostic.Source,
			Code:      diagnostic.Code,
			Message:   diagnostic.Message,
			StartLine: diagnostic.StartLine,
			StartCol:  diagnostic.StartCol,
			EndLine:   diagnostic.EndLine,
			EndCol:    diagnostic.EndCol,
		})
	}
	if err := r.store.ReplaceDiagnosticsForURI(ctx, hook.ID, uri, path, filtered); err != nil {
		r.clearPendingLSP(ctx, hook.ID, uri)
		_ = r.store.SetLSPHookError(ctx, hook.ID, err.Error())
		_ = r.recordEvent("lsp.diagnostics.persist.failed", hook.ID, "", "language server diagnostics persist failed", map[string]any{"uri": uri, "path": path, "error": err.Error()})
		return
	}
	r.clearPendingLSP(ctx, hook.ID, uri)
	_ = r.recordEvent("lsp.diagnostics.updated", hook.ID, "", fmt.Sprintf("language server diagnostics updated: %s: %s", path, summarizeDiagnostics(filtered)), map[string]any{"uri": uri, "path": path, "diagnostics": len(filtered)})
	r.touch()
}

func lspDiagnosticPathMatchesHook(hook hooks.Hook, path string) (bool, error) {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if path == "" {
		return false, nil
	}
	matched, err := doublestar.Match(hook.Pattern, path)
	if err != nil || !matched {
		return matched, err
	}
	for _, pattern := range hook.Ignore {
		ignored, err := doublestar.Match(pattern, path)
		if err != nil {
			return false, err
		}
		if ignored {
			return false, nil
		}
	}
	return true, nil
}

// lspFileChanges builds the workspace/didChangeWatchedFiles payload. When the
// server has registered watchers it declares which files it cares about, so we
// forward only matching changes; otherwise we forward every change.
func lspFileChanges(repoRoot string, client *lspclient.Client, changes []watcher.Change) []lspclient.FileChange {
	filter := client != nil && client.HasWatchers()
	out := make([]lspclient.FileChange, 0, len(changes))
	for _, change := range changes {
		path := filepath.ToSlash(strings.TrimSpace(change.Path))
		if path == "" {
			continue
		}
		if filter && !client.WatchesPath(path) {
			continue
		}
		out = append(out, lspclient.FileChange{
			URI:  lspclient.FileURI(filepath.Join(repoRoot, filepath.FromSlash(path))),
			Type: lspFileChangeType(change.Kind),
		})
	}
	return out
}

// lspChangesMatchHookPattern reports whether any change matches the hook's own
// document pattern, which gates lazy activation of the language server.
func lspChangesMatchHookPattern(hook hooks.Hook, changes []watcher.Change) bool {
	for _, change := range changes {
		path := filepath.ToSlash(strings.TrimSpace(change.Path))
		if path == "" {
			continue
		}
		if matched, err := lspDiagnosticPathMatchesHook(hook, path); err == nil && matched {
			return true
		}
	}
	return false
}

func lspFileChangeType(kind watcher.ChangeKind) lspclient.FileChangeType {
	switch kind {
	case watcher.Created:
		return lspclient.FileCreated
	case watcher.Deleted:
		return lspclient.FileDeleted
	default:
		return lspclient.FileChanged
	}
}

func (r *runtimeState) closeLSPClients() {
	r.mu.Lock()
	for _, rt := range r.lspClients {
		if rt.cancel != nil {
			rt.cancel()
		}
	}
	r.lspClients = map[string]*lspRuntime{}
	r.pendingLSP = map[string]time.Time{}
	r.mu.Unlock()
	r.lspWorkers.Wait()
}

func (r *runtimeState) markPendingLSP(hookID, uri string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markPendingLSPLocked(hookID, uri)
}

func (r *runtimeState) markPendingLSPLocked(hookID, uri string) {
	if r.pendingLSP == nil {
		r.pendingLSP = map[string]time.Time{}
	}
	now := time.Now().UTC()
	r.pendingLSP[lspPendingKey(hookID, uri)] = now
	r.lastActivity = now
}

func (r *runtimeState) clearPendingLSP(ctx context.Context, hookID, uri string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() == nil {
		delete(r.pendingLSP, lspPendingKey(hookID, uri))
		r.lastActivity = time.Now().UTC()
	}
}

func (r *runtimeState) clearPendingLSPHookLocked(hookID string) {
	prefix := hookID + "\x00"
	for key := range r.pendingLSP {
		if strings.HasPrefix(key, prefix) {
			delete(r.pendingLSP, key)
		}
	}
}

func (r *runtimeState) expireStalePendingLSP(ctx context.Context) {
	now := time.Now().UTC()
	stale := map[string]struct{}{}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, started := range r.pendingLSP {
		hookID, uri, ok := splitLSPPendingKey(key)
		if !ok || strings.HasPrefix(uri, "startup:") {
			continue
		}
		if now.Sub(started) < defaultLSPDiagnosticsGrace {
			continue
		}
		delete(r.pendingLSP, key)
		stale[hookID] = struct{}{}
	}
	for hookID := range stale {
		r.lastActivity = now
		if _, starting := r.pendingLSP[lspPendingKey(hookID, lspStartupKey(hookID))]; !starting {
			_ = r.store.SetLSPHookReady(ctx, hookID)
		}
	}
}

func (r *runtimeState) hasPendingLSPLocked() bool {
	if len(r.pendingLSP) > 0 {
		return true
	}
	for _, rt := range r.lspClients {
		if rt.client != nil {
			select {
			case <-rt.client.Done():
				return true
			default:
			}
		}
	}
	return false
}

func lspPendingKey(hookID, uri string) string {
	return hookID + "\x00" + uri
}

func splitLSPPendingKey(key string) (string, string, bool) {
	hookID, uri, ok := strings.Cut(key, "\x00")
	return hookID, uri, ok && hookID != "" && uri != ""
}

func lspStartupKey(hookID string) string {
	return "startup:" + hookID
}

var severityLabels = map[string]string{
	"error":       "error",
	"warning":     "warning",
	"information": "info",
	"hint":        "hint",
}

// summarizeDiagnostics renders retained diagnostics as "2 errors, 1 warning",
// or "clean" when a document has none left.
func summarizeDiagnostics(diagnostics []store.Diagnostic) string {
	if len(diagnostics) == 0 {
		return "clean"
	}
	counts := map[string]int{}
	for _, diagnostic := range diagnostics {
		counts[strings.ToLower(strings.TrimSpace(diagnostic.Severity))]++
	}
	parts := make([]string, 0, len(severityLabels))
	for _, severity := range []string{"error", "warning", "information", "hint"} {
		count := counts[severity]
		if count == 0 {
			continue
		}
		label := severityLabels[severity]
		if count > 1 {
			label += "s"
		}
		parts = append(parts, fmt.Sprintf("%d %s", count, label))
	}
	return strings.Join(parts, ", ")
}

func severityIncluded(severity, minSeverity string) bool {
	return severityRank(severity) <= severityRank(minSeverity)
}

func severityRank(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "", "hint":
		return 4
	case "information", "info":
		return 3
	case "warning":
		return 2
	case "error":
		return 1
	default:
		return 1
	}
}
