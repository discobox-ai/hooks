# Hooks Design

This module owns the standalone Discobox hook runner. It turns repository-local
hook definitions into session-scoped daemon work: watch file changes, batch them,
run matching hooks with bounded parallelism, and persist hook state through the common GORM DB
path.

## Scope

Hooks are defined at the Git repository root under `.discobox/hooks`. The runner
assumes it is operating inside a Git worktree and resolves the repository root
before discovery, watching, daemon startup, or pre-commit integration.

The module provides reusable hook primitives plus a CLI/daemon runtime. It must
not depend on server internals or control-plane DTOs. Server or CLI integrations
call public APIs exposed by this module.

## High-Level Architecture

```mermaid
flowchart TD
    cli["discobox hooks CLI"] -->|"connect/start"| socket["session Unix socket"]
    socket --> daemon["session hook daemon"]
    daemon --> manager["hook manager"]
    daemon --> db[("session GORM DB")]
    daemon --> watcher["file watcher"]
    daemon --> discovery[".discobox/hooks discovery"]
    manager --> service["API service"]
    service --> db
    watcher --> batcher["5s debounce batcher"]
    watcher --> snapshotter["workspace snapshot scheduler"]
    batcher --> matcher["git-ignore filter + pattern matcher"]
    matcher --> queue["hook queue"]
    queue --> runner["bounded parallel hook runner"]
    snapshotter --> db
    runner --> db
    runner --> events["hook.log events"]
```

Each session has at most one daemon, one Unix socket, one lock, and one default
SQLite database. CLI commands start the daemon on
demand when the session socket is absent, using a startup lock to avoid duplicate
daemons.

Only hook configuration lives in the Git repository. Runtime/session state must
use XDG-style paths outside the repo:

- hook definitions: `$GIT_ROOT/.discobox/hooks`
- database: `$XDG_STATE_HOME/discobox/session/<session>/hooks/<repo-key>/`, falling back to each platform's own state home — `~/.local/state` on Unix, `%LOCALAPPDATA%` on Windows (`statehome_unix.go`, `statehome_windows.go`)
- socket, startup lock, and runtime metadata: `$XDG_RUNTIME_DIR/discobox/session/<session>/hooks/<repo-key>/`, falling back to the state directory's `run` subdirectory

The session directory is the root namespace for all future session-scoped Discobox
state. Hooks use the repository key under that session so multiple repositories in
the same session do not share daemon state.

## Module Map

| Package/path | Ownership |
| --- | --- |
| root package | Public hook model and orchestration-facing types shared across subpackages. |
| [`models`](models/DESIGN.md) | GORM database models and storage-facing value types. |
| [`api`](api/DESIGN.md) | Unix-socket OpenAPI contract, generated API scaffolding, generated core-model aliases, request/response DTOs, and the audit event type catalog shared by daemon, manager, service, client, and CLI. |
| [`parser`](parser/DESIGN.md) | Hook file format, front matter parsing, discovery, validation, and metadata normalization. |
| [`matcher`](matcher/DESIGN.md) | Git-ignore filtering, glob matching, and changed-file-to-hook mapping. |
| [`watcher`](watcher/DESIGN.md) | Stable filesystem change detection from the Git root. |
| [`runner`](runner/DESIGN.md) | Single hook process execution, environment construction, timeout, and output capture. |
| [`processhelper`](processhelper/DESIGN.md) | Reusable self-reexec stdio helper for tying child process trees to parent liveness. |
| [`store`](store/DESIGN.md) | GORM-backed session persistence, migrations, statuses, queue, and run history. |
| [`service`](service/DESIGN.md) | API-level hook operations over store state and the manager-provided current hook set. |
| [`manager`](manager/DESIGN.md) | Hook-domain runtime state and API-triggered side effects between daemon socket adapters/runtime loops, service, and store. |
| [`daemon`](daemon/DESIGN.md) | Session process lifecycle, watcher/scheduler/runtime loops, bounded parallel queue draining, socket server, SSE transport, and idle shutdown. |
| [`client`](client/DESIGN.md) | Unix-socket client used by CLI and future integrations. |
| [`cmd/discobox-hooks`](cmd/discobox-hooks/DESIGN.md) | CLI entrypoint and on-demand daemon startup. |

`daemon` owns process lifecycle and transport adapters. It constructs `manager`
with the discovered hook set, store, session metadata, drain-loop wakeup callback,
and shutdown cancellation callback. API handlers call `manager`, not `service`
directly, so API-triggered pause/resume, manual runs, audit events, run wakeups,
and shutdown requests have one hook-domain coordination point. `manager` delegates
durable API-shaped reads and writes to `service`/`store`; daemon runtime loops
still own watching, matching, runner execution, snapshot scheduling, and SSE
transport.

## Hook Discovery

Discovery reads non-hidden files directly under `.discobox/hooks` and delegates
file-format details to [`parser/DESIGN.md`](parser/DESIGN.md). At this level, the
important contracts are:

- `.discobox/hooks` is repository-root relative.
- hook IDs are stable and filename-derived.
- file hooks must declare a changed-file `pattern`.
- supported hook types are `session`, `file`, and `pre-commit`.
- supported engines are `script`, `lsp`, compatibility `ai`, and reserved
  `builtin`.

The first implementation should execute command/script hooks only. Native AI hook
execution is intentionally out of scope; AI behavior should be prototyped with
script hooks that call tools such as Claude Code or Codex and exit non-zero when
feedback should block progress.

LSP hooks are file hooks whose script starts a language server over stdio. The
daemon owns the LSP client lifecycle: it starts the server lazily on the first
change matching the hook pattern, forwards file changes the server asks to watch
(falling back to all changes when the server registers no watchers), stores
published diagnostics as first-class current state, and updates the hook status
from diagnostics. LSP hooks do not run through the serial script queue.

## File Watching and Batching

The daemon watches the Git root, ignores `.git`, and ignores paths Git would
ignore. File changes with kind `created`, `modified`, or `deleted` are relevant
if their repository-relative path matches a hook pattern and is not excluded by
hook-specific or global hook ignore patterns.

Use a two-level stability model:

1. The filesystem watcher coalesces low-level editor/kernel noise into stable
   tree change batches.
2. The hook scheduler applies a five-second quiet-period debounce before matching
   hooks and enqueueing work. A run request, or the release of an active phase,
   ends the quiet period early (see Execution Semantics).

If file changes keep arriving continuously, add a maximum batch window before
running a batch so hook execution cannot be starved forever.

## Execution Semantics

Hooks run with daemon-configured bounded parallelism. The default limit is three
in-flight script hooks per session; additional eligible hooks remain in queued
state until a slot opens. The hook queue is deterministic, and the daemon never
starts two concurrent runs for the same hook ID. Hooks with a non-empty `phase`
may be enqueued by file changes, but the daemon does not auto-run them until a
run request explicitly targets them. Phase names are free-form lowercase
identifiers declared in hook files; `all` is reserved for selectors. The CLI
resolves `run` selectors to hook IDs and requests each run individually:
explicit hook IDs always target their hook regardless of phase, while the `all`
ID selector (or an omitted ID list) expands within the phase scope — no
`--phase` selects unphased hooks, `--phase <p1>,<p2>` selects hooks in those
phases, and `--phase all` selects every hook. `run` without at least one phase
or ID selector is an error. The CLI marks each request for a hook it selected by
expanding `all` or a phase, rather than one named explicitly, as `expanded`. The
daemon decides per hook whether a requested run executes. Without `--force`:

- hooks that already succeeded, already ran, or are queued or running are
  skipped;
- a failed hook re-runs with the failed run's changed files and observed change
  IDs, merged with any changes recorded for that hook since that run, so a
  re-run re-checks what failed instead of running with an empty change list;
- a file hook that has never run and has no queued changes is skipped with
  reason `nothing_changed` when the request is `expanded`; naming its ID runs it
  with an empty change list.

A run request ends the quiet period early: before deciding, the daemon queues
every edit the watcher has already reported, so a run made right after an edit
sees it. The request waits at most two seconds for that; a larger batch (each
path gets a `git diff`, and LSP hooks are notified) keeps being queued in the
background while the request decides on what is queued so far. Before releasing
hooks activated by a phase run, the daemon waits for any such queuing to finish
and runs matching edits under the still-active phase. Edits
after that go through the normal quiet-period batching, and edits that land
while a hook runs queue a follow-up run. Without a run request or an active
phase, edits still wait for the quiet period. An edit saved within the watcher's
own stability window (about 200ms) of the request is not reported yet.

`--force` re-runs any selected hook with its latest run's inputs.
Session hooks do not run during daemon startup; use the
CLI's session-hook run mode to trigger session hooks for the current session.
Failed hooks block future queued hook launches until the failure is resolved by
a later matching change, a manual run, pausing/skipping that hook, or clearing
queued state; hooks already in flight may finish.

Each hook run receives a stable environment. Prefer `DISCOBOX_` names for public
contract variables, including at least:

- `DISCOBOX_SESSION_ID`
- `DISCOBOX_REPO_ROOT`
- `DISCOBOX_WORKSPACE`
- `DISCOBOX_HOOK_ID`
- `DISCOBOX_HOOK_NAME`
- `DISCOBOX_HOOK_TYPE`
- `DISCOBOX_HOOK_PATH`
- `DISCOBOX_HOOK_PATTERN`
- `DISCOBOX_HOOK_RUN_ID`
- `DISCOBOX_CHANGED_FILES`
- `DISCOBOX_CHANGED_FILES_JSON`
- `DISCOBOX_DB_PATH`
- `DISCOBOX_SOCKET_PATH`
- `DISCOBOX_INDEX_TREE` (pre-commit gate runs only; see Pre-Commit Integration)

Persist hook output as line-oriented database log rows for each run. Each output
line should also emit a `hook.log` event so live watchers can stream output from
the daemon audit/event feed. Persist every observed file change as a database row
with its base commit and per-file Git diff; hook invocations link to those change
record IDs instead of writing payload files under the state directory.

Workspace snapshots are persisted separately from hook inputs. They use a
snapshot quiet period plus a minimum capture interval, run asynchronously, and
must not block file batching or hook execution. Snapshot capture builds a
temporary Git index from `HEAD`, selectively adds tracked and untracked
non-ignored files up to the configured size cap, records omitted paths, writes a
full tree, and stores tree metadata plus base-commit and parent-snapshot patch
bytes in the database instead of creating Git refs. If a file change arrives
while capture is running, the daemon marks snapshot state dirty and schedules
another capture after the current one completes.

## Persistence

Use the shared `gormdb` opener for database access. Default to a session-scoped
SQLite database; keep the schema compatible with other GORM-supported backends
where practical.

Generated hook store row IDs must use the root `id` package's lowercase ULID
strings, matching the server database convention. Fixed singleton or natural
keys, such as hook IDs and daemon state keys, may remain non-generated strings.

The daemon owns writes to the session DB. CLI commands communicate with the
daemon over the session Unix socket rather than mutating SQLite directly.
Read-only commands may use daemon APIs so status reflects in-memory scheduling
state consistently.

Persist these concepts:

- discovered hook definitions and config hash
- current per-hook status (`idle`, `queued`, `running`, `success`, `failure`)
- hook run history, with what triggered each run (the queue or a commit's
  pre-commit gate)
- current LSP diagnostics by hook and document
- hook queue with accumulated changed files
- workspace snapshot history with captured patch metadata and explicit omissions
- daemon/session metadata needed for status and idle shutdown

## Daemon Lifecycle

CLI commands resolve Git root and session ID, compute session paths, and connect
to the Unix socket. If the socket is unavailable, the CLI acquires a startup
lock, starts the daemon detached, waits for readiness, and retries the command.

The daemon exits after a 30-minute idle timeout when there are no active client
requests, no running hook, no queued hook, no pending/running snapshot, and no
file changes within the idle window. `daemon --idle-timeout` overrides the
window; a negative value disables idle shutdown.

## Pre-Commit Integration

Hooks of `type: pre-commit` run when Git commits, through the committing
session's daemon, and a failure blocks the commit. Installation is explicit:
`discobox-hooks install-pre-commit` writes the repository's Git pre-commit hook,
and nothing else ever installs one (decided in
[26-11-24-767](docs/adr/26-11-24-767-run-git-pre-commit-hooks-through-the-resolved-session-daemon.md)).

```mermaid
sequenceDiagram
    participant git as git commit
    participant sh as .git/hooks/pre-commit (sh)
    participant cli as discobox-hooks pre-commit
    participant d as session daemon
    git->>sh: run hook (GIT_INDEX_FILE = index being committed)
    sh->>cli: exec recorded binary, else PATH
    cli->>cli: staged paths (git diff --cached), index tree (git write-tree)
    cli->>d: POST /pre-commit {staged_files, index_tree}
    d->>d: run matching pre-commit hooks, one at a time, outside the queue
    d-->>cli: per-hook results
    cli-->>git: exit 0, or non-zero and the failed hooks' output
```

**Session.** The Git hook is shared by every session and worktree of the
repository, so it holds no session ID. `discobox-hooks pre-commit` resolves the
session the way every command does: `--session-id`, then
`DISCOBOX_SESSION_ID`, then the repository-root hash. An agent committing
inside its session therefore gates through that session's daemon, and the runs
appear in its own `runs`, `events` and `ls`; a commit from a plain terminal
uses the repository's default session. The gate never looks for another live
session to run in.

**What hooks see.** Gate runs execute in the working tree, like every other
hook, so they find the tools, caches and dependencies they need.
`DISCOBOX_CHANGED_FILES` / `_JSON` hold the staged paths (deletions included),
and `DISCOBOX_INDEX_TREE` names the tree written from the committer's index, so
a hook that needs the exact staged bytes reads them with `git show
$DISCOBOX_INDEX_TREE:<path>`. When a staged path also has unstaged edits, the
CLI warns that the hooks see content that is not being committed, and goes on.

**Selection and running.** Every discovered pre-commit script hook runs if it
has no `pattern`, or if a staged path matches its pattern after the global and
hook ignore lists. `phase` does not apply, and neither do the
`already_succeeded` / `already_ran` skips: each commit is new input. A paused
hook (globally or by ID) is skipped and reported as skipped. Gate runs bypass the
queue: a blocked queue does not hold them up, and a failed gate run does not
block it or add queued work. They still get run rows (`trigger: pre-commit`),
logs, `hook.run.*` events and hook status. A gate runs its hooks one at a time,
and gates run one after another; each gate run holds its hook the way a queued
run does, so one hook never runs twice at once, and it counts toward the
session's parallel limit while it runs.

**Blocking.** The CLI exits non-zero, failing the commit, when a hook fails,
the gate runs out of time (`--timeout`, default 10 minutes), or the daemon
cannot be reached or started. Each message names `git commit --no-verify` as
the way to commit anyway. The gate keeps an honest committer from committing
broken code by mistake; it is not a security boundary.

**Install shape.** The hook is written at `git rev-parse --git-path
hooks/pre-commit`, which follows `core.hooksPath`. It is a short POSIX `sh`
script marked as ours that runs the executable recorded at install time, or
`discobox-hooks` on `PATH`, with no other logic. An existing hook without our
marker is left alone, and the command prints the line to add to it
(`discobox-hooks pre-commit || exit $?`). `uninstall-pre-commit` removes only
our hook.

**Daemon environment.** Git exports repository-local variables
(`GIT_INDEX_FILE`, `GIT_DIR`, and the rest of `git rev-parse --local-env-vars`)
into hooks. A daemon the CLI starts never inherits them, so a daemon started by
a commit does not keep using that commit's temporary index.
