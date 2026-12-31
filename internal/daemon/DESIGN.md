# Daemon Design

The daemon package owns the long-lived session process. It composes discovery,
watching, matching, persistence, execution, and the local socket API into one
session-scoped runtime.

## Responsibilities

- Resolve and validate session configuration supplied by the CLI.
- Open the session store.
- Discover `.discobox/hooks` definitions and refresh stored definitions.
- Leave session hooks idle until an explicit run request.
- Start the watcher and collect watcher batches.
- Apply the five-second hook scheduling debounce, and end it early when a run
  request arrives (waiting at most two seconds) or before releasing hooks
  activated by a phase run, so those decisions see the edits the watcher has
  reported.
- Call matcher to enqueue affected hooks.
- Drain the hook queue through runner with daemon-configured bounded parallelism.
- Stop launching new queued hooks after a failed hook while allowing in-flight
  hooks to finish.
- Start and update LSP hook language servers, persist their diagnostics, and map
  diagnostics to hook status without passing them through the serial script
  queue.
- Schedule workspace snapshots on a separate, slower debounce without blocking
  watcher batching, hook queueing, or hook execution.
- Serve the Unix socket API for CLI/client commands through the generated
  OpenAPI server adapter, mapping generated request/response objects to the hook
  `manager` and API-oriented `service` operations.
- Track idle state and shut down after the idle timeout.

## Runtime Flow

```mermaid
flowchart TD
    start["daemon start"] --> store["open session store"]
    store --> discover["discover hooks"]
    discover --> snapshot["load watched_files checkpoint"]
    snapshot --> watch["start watcher"]
    watch --> rediscover["discover hooks again"]
    rediscover --> debounce["collect 5s quiet batch"]
    rediscover --> snapSignal["signal workspace snapshot scheduler"]
    debounce --> ignore["drop node_modules; best-effort drop .gitignore-ignored changes"]
    ignore --> changes["persist observed file changes + diffs"]
    ignore -->|"ignore check failed"| ignoreAudit["emit file.change.ignore.failed; continue unfiltered"]
    ignoreAudit --> changes
    changes --> match["match hooks"]
    match --> enqueue["persist queued hooks"]
    enqueue --> checkpoint["persist new watcher snapshot"]
    checkpoint --> drain["drain unphased + active phase queue up to parallel limit"]
    drain -->|"slot opens"| next["next queued hook"]
    drain -->|"failure"| blocked["stop new launches; leave queue blocked"]
    next --> drain
    snapSignal --> snapDebounce["collect snapshot quiet period"]
    snapDebounce --> capture["capture workspace snapshot asynchronously"]
    capture --> snapStore["persist workspace snapshot or omission metadata"]
    capture -->|"changes arrived while running"| snapDebounce
```

## Bounded Parallel Execution Policy

The daemon runs up to `MaxParallelHooks` script hooks at a time per session. The
default limit is three. Additional eligible hooks stay queued until a running
hook finishes and opens a slot. The daemon must not start two concurrent runs
for the same hook ID; if a hook is re-queued while it is running, that queued row
waits while other eligible hooks may use open slots.

A failure blocks future queued hook launches. The daemon may continue to watch
files and merge new changed files into queued state while blocked. Hooks that
were already in flight when the failure happened may finish, but the daemon must
not start more queued work past the failure unless a command or policy explicitly
pauses, clears, or runs the failed hook successfully.

Hooks with `phase` set are queue-gated. File changes may enqueue them, but
`NextPending` selection excludes them until the manager activates that phase from
a phase-targeted run request. The daemon clears active phases after no eligible
queued hook remains so later file changes do not keep auto-running phase hooks.

Changed-file inputs are consumed at run start and persisted on the run row. When
a hook fails, the next run for that hook must include the failed run's changed
files plus any newer changed files. Once a hook succeeds, later file-triggered
runs start from only newly observed changes. Forced manual runs intentionally
copy the latest run inputs even after success.

LSP hooks are exempt from the serial queue. The language server starts lazily on
the first change matching the hook pattern; until then the hook stays `idle`. An
explicit run request (`run <lsp-id>`) also activates an idle server, seeding it
with the working-tree files matching the hook pattern, and refreshes a running
one instead of enqueuing script work.
An initial startup failure clears the starting state and pending changes, and retains its
error across later file changes. Only an explicit run (or daemon restart) retries
that server. The startup worker owns the running-to-terminal status writes; its
callers must not mark it running after launch. A lifecycle failure blocks queued
scripts from starting, but wait/check settles once in-flight work finishes and
reports the failure. A retry or pausing the failed LSP hook releases that gate.

After the stdio session ends, the daemon clears stale diagnostics and retries
up to five times, with delays of 1, 2, 4, 8 and 16 seconds. A server that stays
initialized for a minute resets the budget. The startup marker keeps wait/check
pending during backoff, initialization and document replay. Buffered changes
and previously open documents are replayed from the current working tree.
After replay, the usual diagnostics grace period applies. Exhausted retries
settle as a lifecycle failure. An explicit run can then start a new cycle.
A failed workspace notification invalidates the stream and carries the batch
into recovery. Replacement initialization has a ten-second deadline.
Removing a hook or stopping the daemon cancels its retries and closes the
session through the process helper.

Once running, the daemon opens pattern-matching documents (`didOpen`/`didChange`/
`didSave`) so the server publishes diagnostics for them, and forwards
`workspace/didChangeWatchedFiles` for the files the server registered watchers
for via `client/registerCapability` (all changes when it registered none). This
is what lets an edit to `go.mod` reload the module graph and clear stale
diagnostics on unrelated `.go` files. Published diagnostics are stored as current
diagnostic rows. Current diagnostics at or above the hook's configured minimum
severity set the hook status to `failure`; no retained diagnostics set the hook
status to `success`.

## Pre-Commit Gate

`POST /pre-commit` runs a Git commit's pre-commit hooks beside the queue (root
`DESIGN.md` § Pre-Commit Integration has the contract). The daemon:

- selects the hooks with `matcher.MatchPreCommit` from the staged paths, when
  the request arrives;
- starts the gate in the background under the daemon context with a deadline
  of the request's `timeout_seconds` (default 10 minutes), so it keeps running
  if the client's connection drops. The client chooses the `gate_id`, so a
  repeated request reattaches to the running gate instead of starting another;
  finished gates stay waitable for 10 minutes. Gates live only in memory, so
  after a daemon restart the repeated request starts the gate again;
- answers a wait that reaches the gate's deadline only once the gate has
  recorded the hook it stopped, or a few seconds later, so the client learns
  which hook ran out of time;
- runs gates one after another (`preCommitGates.run`), and a gate's hooks one at
  a time. Before each hook it skips the hook if it or the session is paused,
  then takes the hook with `manager.TryAcquireHook`, waiting while a queued run
  of it is in flight. The drain loop takes hooks the same way, so neither starts
  a run of a hook the other holds. A gate run counts toward `MaxParallelHooks`
  while it runs but never waits for a slot;
- records the run with `store.MarkPreCommitRunning` / `FinishPreCommitRun`
  (trigger `pre-commit`), which leave queued work untouched, and passes
  `DISCOBOX_INDEX_TREE` to the hook. It returns each finished run's output tail
  with the result, so the CLI prints it without racing a later run;
- reports a hook it could not start before the deadline as failed, and a hook
  stopped by the deadline as failed with the runner's timeout exit code;
- emits `precommit.gate.requested`, `precommit.gate.started` and
  `precommit.gate.finished`, and `hook.run.*` events carrying `trigger` and
  `gate_id`.

A gate waiting or running keeps the daemon from idling out. A gate run
interrupted by a daemon crash is failed at the next startup and, unlike a
queued run, not requeued.

## Daemon Session Lifecycle

A daemon claims the session socket before resetting the runtime temp directory,
refreshing hooks, or writing session rows. A second daemon exits while the socket
is in use. The listener that bound the socket unlinks it on close.

Startup ends any prior open session row at its last heartbeat and emits
`daemon.terminated`, marking the gap in file monitoring. The daemon then inserts
its own `daemon_sessions` row and emits `daemon.started`. It updates
`last_heartbeat` about every 15 seconds. On graceful shutdown, it sets
`ended_at`, records an `end_reason`, and emits `daemon.shutdown`.

## Ignore Policy

The watcher always prunes `.git` and `node_modules` directory trees. The
database, the socket, and the temporary directory can be inside the repository
when the home directory is a Git repository. The watcher and workspace snapshot
capture ignore those three paths, and so does every other read of `git status`. Before the
daemon records observed changes or matches hooks, it also attempts to drop paths
ignored by Git ignore rules from `.gitignore` and related Git ignore sources.
That Git ignore filtering is best-effort: if the Git ignore check fails, the
daemon emits `file.change.ignore.failed` with the repo root, candidate change
count, and error, then continues with the unfiltered candidate changes rather
than dropping the whole watcher batch. This fail-open behavior preserves hook
responsiveness when Git ignore evaluation is temporarily unavailable, but it
means ignored paths may be recorded and matched for that batch.

The matcher performs the same Git ignore check as a final safety net before hook
pattern matching. If both daemon-level and matcher-level ignore checks fail, the
batch may enqueue hooks for paths that would otherwise have been ignored; the
audit event is the operator signal that the daemon ran fail-open.

## Git Invocation Policy

Every git call the daemon makes goes through `gitCommand`. The daemon reads git
state on background timers against a repository someone is actively working in,
so it must never contend for that repository's locks:

- `--no-optional-locks` is always passed. Without it `git status` takes
  `.git/index.lock` to write back an index it refreshed on the way past, which
  races the user's own git commands and strands the lock file if that git dies
  mid-write. Locks git genuinely needs are unaffected, including the one
  snapshot capture's `git add` takes on its temporary `GIT_INDEX_FILE`.
- Cancellation terminates the child rather than SIGKILLing it, so git's own
  lockfile signal handlers get to remove whatever it did lock. `r.ctx` is
  cancelled on idle shutdown, so this path runs routinely, not just on crashes.
  `gitTerminateGrace` bounds how long a git that ignores the signal may linger.

## Watch Snapshot Checkpoint

The daemon persists the watcher's full post-diff snapshot in `watched_files`.
On first startup with no checkpoint, `HEAD` is the baseline: a clean worktree
schedules nothing, while modified, deleted, staged, and untracked files are
queued as the initial change batch. The daemon records the current watcher
snapshot immediately only when that initial worktree is clean. If initial changes
exist, it advances the checkpoint only after those changes have been durably
recorded and matching hooks have been enqueued.

On later restarts, the daemon seeds the watcher with the persisted snapshot so
the watcher's startup scan can detect created, modified, and deleted files that
changed while the daemon was stopped. For watcher batches that contain changes,
the daemon advances the checkpoint only after observed changes and queued hook
work are durable. Batches with no semantic changes may update the checkpoint
immediately.

The daemon discovers hooks twice during startup. The first discovery runs
before the watcher scans the tree. A hook file created after the first discovery
may already match the watcher's snapshot, and the watcher then never reports it
as a change. The second discovery runs after `watcher.New` returns, and the
watcher reports a hook file that differs between its startup scan and a later
scan. If the second discovery fails, for example on a half-written hook file,
the daemon keeps the hooks from the first discovery, records
`discovery.reload.failed`, and keeps running. The next change to a hook file
runs discovery again.

One gap remains, during startup and at every later reload. The watcher does not
report a file that is removed and restored with the same content between two
scans. If discovery runs while the file is missing, the daemon drops that hook
until another change to a hook file is reported or the daemon restarts.

Checkpoint writes are diffs, not rewrites: each batch upserts the paths it
reported and deletes the ones that vanished, so write cost tracks the change
batch rather than repository size. The diff covers every path the watcher
reported, including git-ignored ones, because the checkpoint mirrors the
watcher's snapshot rather than the hook-visible subset. A diff applied to a
checkpoint that is already out of sync would silently persist that drift, so a
failed write marks the checkpoint stale and the next persist rewrites the whole
snapshot. A cold start with initial worktree changes is the same case: nothing
is persisted yet, so that first write is a full snapshot.

## Workspace Snapshot Scheduling

Workspace snapshots are separate from hook changed-file inputs. The daemon
requests a snapshot whenever it observes a relevant file-change batch, but
capture uses its own `SnapshotDebounce` quiet period and
`SnapshotMinInterval` rate limit so hooks remain responsive and the database
does not get a snapshot row for every editor write.

Snapshot capture must not run on the hook batching goroutine. The daemon owns a
single snapshot scheduler with three pieces of state:

- `snapshotPending`: a snapshot has been requested and is waiting for the
  snapshot debounce and rate-limit gate.
- `snapshotRunning`: a capture is currently building and storing a snapshot.
- `snapshotDirty`: file changes arrived while `snapshotRunning` was true.

When a request arrives and no snapshot is running, the scheduler starts or
resets the snapshot debounce, but never schedules a capture before the minimum
interval since the previous capture start has elapsed. The default quiet period
is 15 seconds and the default minimum capture interval is one minute. When a
request arrives during capture, it marks the scheduler dirty instead of starting
an overlapping capture. After capture finishes, the scheduler checks the dirty
flag; if it was set, it schedules another debounced and rate-limited capture so
long-running snapshots cannot miss later changes.

Capture builds a temporary Git index from `HEAD`, selectively adds tracked and
untracked non-ignored paths that are within the configured file-size cap, writes
a full tree, and persists snapshot metadata and patch bytes to
`workspace_snapshots` only when the resulting tree differs from the latest stored
snapshot. It records omitted paths, such as oversized or unsupported files, in
the snapshot payload. The daemon emits `workspace.snapshot.created` and
`workspace.snapshot.failed` audit events for successful and failed capture
attempts.

Before it creates or resets anything, the daemon checks its socket path against
the platform's Unix socket limit (`SocketPathLimit`) and fails with a
`SocketPathTooLongError` when it can never be bound, instead of the opaque
`bind: invalid argument` a listen would give.

Snapshot capture temporary files live under the session runtime directory, not
the process-global OS temp root. Daemon startup removes and recreates that
session temp directory before any capture can run, so stale temporary indexes or
object directories from a crashed daemon are scoped to and cleaned by the next
daemon for the same session/repository.

## State Files

Changed-file payloads, observed changes, hook logs, audit events, queue state,
workspace snapshots, and watcher checkpoints are database state. Do not write
per-run changed-file JSON payload files under the session state directory.
Only short-lived files may be written under the session runtime temp directory:
snapshot Git indexes and object directories, and the changed file lists of a
running hook. The daemon never reads the lists back, and the runner deletes them
when the run ends. The database stays the only lasting record of what changed.

A hook that could not be started produced no output, so the daemon writes the
error to the run's log, for queued runs and pre-commit gate runs.

## Audit Events

`hook_events` is a global audit stream, not just an index into normalized state.
When the daemon records an audit event, include enough duplicated details for the
event to be understood on its own. File-change audit events duplicate the
observed change path, kind, base commit, diff, timestamp, and row ID in event
details; hook enqueue events duplicate the changed-file list as well as observed
change IDs.

Ignore filtering failures are audited with `file.change.ignore.failed`. That
event means the daemon failed to evaluate Git ignore rules for a watcher batch
and intentionally continued fail-open with the candidate changes it had, so
subsequent observed-change or enqueue events from the same batch may include
paths Git would normally ignore.

Watcher errors are audited with `watch.failed`. The daemon records each distinct
message at most once per 10 minutes, with `repeats` counting suppressed reports.
See the [watcher design](../watcher/DESIGN.md) for scan and retry behavior.

The canonical event type and `details` field catalog lives in
`pkg/api.KnownEventTypes`. Production event emitters in daemon, manager, and
store code populate the required fields documented there so
`discobox-hooks events --list-types` stays useful as an operator reference.

`GET /events` returns a bounded JSON snapshot newest first. `GET /events/stream`
keeps the Unix-socket HTTP request open as Server-Sent Events and polls the store
once per second for events after the last sent cursor. Each SSE message includes
the event row ID as `id`, the audit type as `event`, and the full JSON `api.Event`
as `data`; reconnecting clients may resume with `Last-Event-ID`.

## Session Hooks

Session hooks are manual-only. They remain idle after discovery until the CLI or
client explicitly requests `run --session all` or a specific session hook run.
The default run path skips hooks that already succeeded unless the request is
forced.

## Socket API Ownership

The daemon owns the server side of the Unix socket. The endpoints are those of
the OpenAPI contract, [`pkg/api/openapi/hooks.yaml`](../../pkg/api/openapi/hooks.yaml).

Use the generated `pkg/api/gen` server as the route, request-decoding, and
response-encoding boundary for ordinary JSON endpoints. The daemon adapter may
convert through `pkg/api` DTOs while service boundaries still use those types.
Keep `GET /events/stream` hand-wired when necessary to preserve streaming flush
semantics; it must still follow the OpenAPI path and payload contract. Do not
define transport DTOs in daemon handlers.

## Idle Shutdown

The idle window is `Config.IdleTimeout`, defaulting to 30 minutes. A negative
value disables idle shutdown for daemons meant to run until stopped explicitly;
because zero selects the default, an auto-started daemon always has the timeout
armed.

Idle means:

- no active socket request
- no pre-commit gate waiting or running
- no running hook
- no queued hook eligible to run
- no pending or running workspace snapshot
- no recent watcher batch within the idle window

On idle shutdown, close watcher resources, close the socket, close DB pools, and
exit cleanly. File changes made after shutdown are recovered on the next daemon
start by diffing the current tree against the persisted `watched_files`
checkpoint.

## Non-Responsibilities

- Do not define the on-disk hook file format; use parser.
- Do not implement OS file watching; use watcher.
- Do not execute processes directly; use runner.
- Do not let CLI code mutate DB state outside daemon APIs.
