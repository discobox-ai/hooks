# Daemon Review Notes

- The file-change quiet period is a fixed window from a batch's first change:
  `schedulerLoop` arms its timer only when none is pending and never resets it.
  Docs that call it a sliding debounce, or say continuous changes defer the
  batch, are wrong. That mistake was made in #4's `DESIGN.md` rewrite.

- Publish the terminal LSP runtime state and persisted startup failure before
  removing its pending startup marker. Otherwise check can settle while an
  immediate explicit retry still sees `starting` and is silently discarded.
- Preserve LSP startup errors across file changes and hook metadata refresh.
  A stopped failed runtime must never be reported successful without a retry.
- In LSP startup tests, wait for a terminal hook status as well as settled work.
  The startup marker can clear before the ready status is persisted.
- Exercise repeated rescan failures at the watch root when testing daemon audit
  deduplication. The watcher reports skipped subdirectories only once per
  failure, so a subdirectory fixture alone cannot catch daemon-side flooding.
- Never remove the daemon socket by path on exit. The listener unlinks the file
  it bound when it closes, and `http.Server.Shutdown` closes it before draining
  connections, so a later path-based remove can delete a newer daemon's live
  socket. A daemon that never bound the socket must not touch it either.

- Keep LSP startup pending through backoff and document replay. Publish a
  terminal lifecycle failure before removing the marker so check cannot settle
  on stale success. Use a workspace event for batch notification errors, since
  per-file update events require a path and kind.
- Use the server lifetime context for LSP replay bookkeeping and status writes.
  Notification timeouts end with the individual message and would otherwise
  discard buffered edits or suppress lifecycle errors.
- A workspace notification failure invalidates the stream. Keep check pending
  until replacement and replay, since diagnostics from unrelated documents
  cannot validate a batch the server missed.
- During startup, discover hooks after `watcher.New` returns. The watcher does
  not report a file that already matches its first snapshot, so a hook file
  created after an earlier discovery stayed unknown until another hook file
  changed (#36). Do not claim that the watcher reports every edit: it misses a
  file removed and restored unchanged between two scans.
- Filter the daemon's own paths (`ignoreHookRuntimePaths`) out of anything
  that reads the work tree, not only the watcher. Snapshot capture reads `git
  status`, so it listed the changed file lists of a running hook, which can be
  deleted before `git add` reaches them.
