# Discobox Hooks CLI Design

The `discobox-hooks` command is the user-facing entrypoint for the hooks module.
It resolves session context, starts the daemon on demand, and forwards commands
to the session daemon over the client package.

## Responsibilities

- Resolve the Git repository root.
- Resolve or accept the session ID.
- Compute session paths for socket, lock, DB, and runtime metadata.
- Start the daemon on demand when the socket is absent.
- Use a startup lock to avoid duplicate daemon processes.
- Wait for daemon readiness before sending commands.
- Expose commands for daemon status/control, hook listing, run, pause/resume,
  output, events, queue/run/change/snapshot inspection, daemon shutdown, and
  pre-commit integration.

## Path Layout

The CLI keeps hook configuration and runtime state separate:

- configuration is repository-local at `$GIT_ROOT/.discobox/hooks`
- durable session state is under `$XDG_STATE_HOME/discobox/session/<session>/hooks/<repo-key>/`
- socket, lock, runtime metadata, and the daemon's `tmp` directory are under `$XDG_RUNTIME_DIR/discobox/hooks/<runtime-key>/`

If `XDG_STATE_HOME` is unset, use the platform's state home (`~/.local/state`,
or `%LOCALAPPDATA%` on Windows). If `XDG_RUNTIME_DIR` is unset, use a `run`
directory under the state root. Never place the session DB, socket, lock, or
hook output under the repository's `.discobox/hooks` directory.

`<runtime-key>` is the first 16 hex digits of the SHA-256 of the session
component (the session ID after path sanitizing, the same string that names the
state directory), a NUL byte, and the cleaned repository root (ADR
26-11-24-740). It keeps the layout after the runtime home at a fixed 44 bytes,
so the socket fits in `sockaddr_un` under an ordinary home directory, and two
session IDs that share a database share a runtime directory and so a daemon.

The CLI checks the socket path against the platform's limit (107 bytes on Linux
and Windows, 103 on macOS and the BSDs, `daemon.SocketPathLimit`) as soon as it
computes the paths, before it connects or starts anything. An overlong path
fails the command with the path, its length, the limit, and the advice to set
`XDG_RUNTIME_DIR` to a shorter directory. The daemon repeats the check before
it creates or listens on anything.

## Legacy Runtime Directory

Builds before the digest-keyed layout put the runtime directory at
`<runtime-home>/discobox/session/<session>/hooks/<repo-key>/`. Under the startup
lock, before it starts a daemon, the CLI shuts down a daemon still answering on
that legacy socket (when its path fits the limit) and terminates a live PID
recorded in the legacy `runtime.json`, so two daemons never share the session
database across an upgrade. The legacy directory is left on disk. An older
client binary run after an upgrade still uses the legacy path and can start a
second daemon; that mixed-build exposure is accepted. When to remove the legacy
probe is an open question in `PLAN.md`.

## Startup Flow

```mermaid
flowchart TD
    command["CLI command"] --> root["resolve Git root"]
    root --> session["resolve session ID"]
    session --> socket["try session socket"]
    socket -->|"connected"| request["send client request"]
    socket -->|"missing"| lock["acquire startup lock"]
    lock --> spawn["spawn detached daemon"]
    spawn --> ready["wait for readiness"]
    ready --> request
```

## Commands

Initial command surface:

- `daemon`: run foreground daemon for tests/debugging.
- `daemon status`: show hook daemon status summary.
- `daemon shutdown`: ask the daemon to exit.
- `ls` / `list`: list discovered hooks and their state.
- `run [--session] [--phase PHASE[,PHASE...]] [--force] [all|hook-id ...]`:
  request hook runs. `all` (or no IDs with `--phase`) expands to unphased hooks,
  or to the selected phases' hooks; `--phase all` selects every hook and
  `--session` narrows the expansion to session hooks. Explicit IDs always target
  their hook. Requests for expanded hooks carry `expanded`, so the daemon skips
  a never-run file hook with nothing queued as `nothing_changed`. Without
  `--force` the daemon also skips hooks that succeeded or are queued/running,
  and re-runs failed hooks with the failed run's changed files plus any changes
  since. `--force` re-runs every selected hook with its latest run's inputs. See
  the root `DESIGN.md` Execution Semantics.
- `check`: wait for eligible work to settle and report unsuccessful hooks.
  LSP output includes lifecycle errors as well as retained diagnostics, so a
  failed startup reports its cause even when no diagnostics exist.
- `pause` / `resume`: global execution control.
- `pause <hook-id>` / `resume <hook-id>`: per-hook execution control.
- `output [all|hook-id ...]`: print captured output for each selected hook's
  latest run. With no arguments or `all`, expand to every discovered hook;
  multiple hooks are formatted with per-hook headers.
- `runs [hook-id]`: list hook run history through the daemon API.
- `changes`: list observed file changes and captured diff metadata through the
  daemon API.
- `snapshots`: list workspace snapshots through the daemon API.
- `queue`: list queued hook work through the daemon API.
- `events [-f|--follow] [all|hook-id]`: list audit events or follow the daemon's
  SSE event stream; follow mode supports all events or one hook filter. The
  table MESSAGE column appends the event's `error` detail so failure rows carry
  their cause without switching to JSON output.
- `events --list-types`: print every known audit event type and its description
  without contacting the daemon.
- `install-pre-commit`: install Git pre-commit integration when implemented.

## Daemon Replacement

Before sending a normal command, the CLI calls daemon `PingInfo`. If the daemon's
reported numeric version is older than the current client build version, and
its build ID differs from the client's, the CLI asks the daemon to shut down,
waits for the socket to become unavailable, and then starts the current
executable as the new daemon under the startup lock.

Development builds derive the client/daemon version from the executable mtime,
which is the Unix epoch of the last local build. Release builds may inject an
explicit numeric version with Go linker flags.

The build ID is a SHA-256 of the running executable's content (read through
`/proc/self/exe` where it exists, so an unlinked or rebuilt-over image still
hashes as what is running). The daemon computes it once at startup; the client
computes it only when the versions call for a replacement. It exists because an
mtime orders builds but does not identify them: two copies of one build, such
as two `go tool discobox-hooks` clients started together, can carry mtimes a
second apart, and without the ID the later client replaces the daemon the
earlier one just started. A daemon that reports no build ID (an older build)
is compared by version alone.

## Daemonization

Use a conservative detach strategy:

1. Acquire the session startup lock.
2. Recheck socket readiness.
3. Start the daemon process with explicit session arguments.
4. Wait for a readiness response with timeout.
5. Release lock.

Avoid silently starting multiple daemons for the same session.

## Non-Responsibilities

- Do not implement hook scheduling.
- Do not execute hooks directly except for an explicit debug mode, if one is ever
  added.
- Do not read or write the store directly for normal commands; expose state
  through daemon API endpoints and the typed client.
