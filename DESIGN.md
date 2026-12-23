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
- socket, startup lock, runtime metadata, and the daemon's `tmp` directory: `$XDG_RUNTIME_DIR/discobox/hooks/<runtime-key>/`, falling back to the state directory's `run` subdirectory. `<runtime-key>` is 16 hex digits of the SHA-256 of the session component, a NUL, and the repository root, so the socket path stays short enough for `sockaddr_un` with an ordinary home directory (ADR 26-11-24-740). A socket path that is still too long (107 bytes on Linux and Windows, 103 on macOS and the BSDs) fails the command at once with an error that names `XDG_RUNTIME_DIR`.

The session directory is the root namespace for all future session-scoped Discobox
durable state. Hooks use the repository key under that session so multiple
repositories in the same session do not share daemon state. The runtime
directory is keyed by the same session component and repository, so sessions
that share a database share a daemon.

## Module Map

| Package/path | Ownership |
| --- | --- |
| [`pkg/hooks`](pkg/hooks) | Public hook model, orchestration-facing types shared across subpackages, and hook pattern matching (`MatchPattern`, `Hook.MatchesPath`). |
| [`pkg/parser`](pkg/parser/DESIGN.md) | Hook file format, front matter parsing, discovery, validation, and metadata normalization. |
| [`pkg/hooklaunch`](pkg/hooklaunch/DESIGN.md) | Each platform's hook file forms and how they start. |
| [`pkg/api`](pkg/api/DESIGN.md) | Unix-socket OpenAPI contract, generated API scaffolding, generated core-model aliases, request/response DTOs, and the audit event type catalog shared by daemon, manager, service, client, and CLI. |
| [`pkg/client`](pkg/client/DESIGN.md) | Unix-socket client used by CLI and future integrations. |
| [`internal/models`](internal/models/DESIGN.md) | GORM database models and storage-facing value types. |
| [`internal/matcher`](internal/matcher/DESIGN.md) | Git-ignore filtering and changed-file-to-hook mapping, over `pkg/hooks` pattern matching. |
| [`internal/watcher`](internal/watcher/DESIGN.md) | Stable filesystem change detection from the Git root. |
| [`internal/runner`](internal/runner/DESIGN.md) | Single hook process execution, environment construction, timeout, and output capture. |
| [`internal/processhelper`](internal/processhelper/DESIGN.md) | Reusable self-reexec stdio helper for tying child process trees to parent liveness. |
| [`internal/store`](internal/store/DESIGN.md) | GORM-backed session persistence, migrations, statuses, queue, and run history. |
| [`internal/service`](internal/service/DESIGN.md) | API-level hook operations over store state and the manager-provided current hook set. |
| [`internal/manager`](internal/manager/DESIGN.md) | Hook-domain runtime state and API-triggered side effects between daemon socket adapters/runtime loops, service, and store. |
| [`internal/daemon`](internal/daemon/DESIGN.md) | Session process lifecycle, watcher/scheduler/runtime loops, bounded parallel queue draining, socket server, SSE transport, and idle shutdown. |
| [`internal/cmd/genmodelaliases`](internal/cmd/genmodelaliases) | Code generator for `pkg/api/model`'s core-model aliases, run by `go tool task generate`. |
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
file-format details to [`pkg/parser/DESIGN.md`](pkg/parser/DESIGN.md). At this level, the
important contracts are:

- `.discobox/hooks` is repository-root relative.
- hook IDs are stable and filename-derived.
- file hooks must declare a changed-file `pattern`.
- supported hook types are `session`, `file`, and `pre-commit`.
- supported engines are `script`, `lsp`, compatibility `ai`, and reserved
  `builtin`.

Hooks other than LSP hooks run as scripts. There is no native AI execution: an
`engine: ai` hook's file body is kept as its prompt, and the hook runs as a script
like any other. AI behaviour is a script hook that calls a tool such as Claude
Code or Codex, reading the changed files from the hook environment, and exits
non-zero when its feedback should block progress:

```bash
#!/usr/bin/env bash
#---
# name: Claude Review
# type: file
# pattern: "**/*.go"
# changed_files: file
#---
set -euo pipefail

response="$({
  echo "Review these changed files. Reply SUCCESS if acceptable, otherwise FEEDBACK."
  cat "$DISCOBOX_CHANGED_FILES_JSON_FILE"
} | claude -p)"
printf '%s\n' "$response"

case "$response" in
  SUCCESS*) exit 0 ;;
  *) exit 1 ;;
esac
```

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
2. The hook scheduler holds changes for a five-second quiet period before
   matching hooks and enqueueing work. A run request, or the release of an
   active phase, ends the quiet period early (see Execution Semantics).

The quiet period starts with a batch's first change and is not extended by
later ones, so changes that keep arriving are still flushed five seconds after
the first of them.

## Execution Semantics

The daemon admits queued script hooks up to its configured parallelism limit
(default three in-flight runs per session). A pre-commit gate can start at
capacity and counts toward the limit while running. The hook queue is
deterministic, and the daemon never starts two concurrent runs for the same
hook ID. Hooks with a non-empty `phase`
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
- `DISCOBOX_CHANGED_FILES_FILE`
- `DISCOBOX_CHANGED_FILES_JSON_FILE`
- `DISCOBOX_CHANGED_FILES_OMITTED`
- `DISCOBOX_DB_PATH`
- `DISCOBOX_SOCKET_PATH`
- `DISCOBOX_INDEX_TREE` (pre-commit gate runs only; see Pre-Commit Integration)

Every script hook run gets its changed files in two temporary files, which the
runner deletes when the run ends. When the list is too large for the
environment, the hook reads it from those files. The
[runner design](internal/runner/DESIGN.md#changed-files) has the rules. A hook
that cannot be started has the reason written to its run's log. `check` warns
about a hook that passed without the list in its environment, unless the hook
declares `changed_files: file`.

Persist hook output as line-oriented database log rows for each run. Each output
line should also emit a `hook.log` event so live watchers can stream output from
the daemon audit/event feed. Persist every observed file change as a database row
with its base commit and per-file Git diff; hook invocations link to those change
record IDs instead of writing payload files under the state directory. The one exception is
the two changed file lists of a running hook. The daemon never reads them back,
and they are deleted when the run ends.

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

`discobox-hooks install-pre-commit` explicitly installs a shared Git hook.
Each commit runs matching `type: pre-commit` hooks through the committer's
daemon. The CLI resolves the session from `--session-id`, then
`DISCOBOX_SESSION_ID`, then the repository-root hash.

Hooks run in the working tree and receive the staged paths in
`DISCOBOX_CHANGED_FILES` and `DISCOBOX_CHANGED_FILES_JSON`, and in the files
that `DISCOBOX_CHANGED_FILES_FILE` and `DISCOBOX_CHANGED_FILES_JSON_FILE` name.
When the list is too large for the environment, a pre-commit hook is not started
and the commit is blocked, unless the hook declares `changed_files: file`. Hooks
can read the
exact staged bytes with `git show "$DISCOBOX_INDEX_TREE:<path>"`. The CLI warns
when a staged path also has unstaged edits.

The gate runs outside the file-hook queue and records its own runs, logs and
events in the committer's session. A failed hook, a timeout or an unreachable
daemon blocks the commit. See the [CLI design](cmd/discobox-hooks/DESIGN.md)
for installation and recovery and the
[daemon design](internal/daemon/DESIGN.md#pre-commit-gate) for selection,
scheduling and persistence.
