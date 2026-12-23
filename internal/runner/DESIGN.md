# Runner Design

The runner package executes one hook run and returns a complete result. It is the
only package that should spawn user hook processes.

## Responsibilities

- Execute script hooks from the Git root, started as `hooklaunch.Command`
  says: by path on Unix, where the kernel honors the shebang, and through
  Windows PowerShell for a `.ps1` hook on Windows.
- Apply timeouts and cancellation.
- Kill the full process group on Unix when a run is canceled or times out. On
  Windows only the direct child (`powershell.exe` for a `.ps1` hook) is killed
  today; what it started survives (#23).
- Stream combined stdout/stderr output to the caller-supplied writer while
  retaining an in-memory summary.
- Build the stable `DISCOBOX_` environment contract.
- Return normalized exit codes, duration, output summary, and error metadata.

## Execution Contract

Input should include:

- hook definition
- session ID
- repository root
- run ID
- output writer
- changed files
- directory for the changed file lists
- inherited or explicit environment values
- timeout

Output should include:

- success boolean
- exit code
- duration
- full output or truncated output summary
- timeout/cancellation flags
- execution error, if process startup failed
- whether the hook was not started
- whether the hook ran with its changed file list left out of the environment

## Environment Variables

Runner owns public hook environment variables such as:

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
- `DISCOBOX_INDEX_TREE`: for a pre-commit gate run, the tree ID written from
  the committer's index, so a hook can read exactly what is being committed
  (`git show <tree>:<path>`, `git diff <tree>`). Empty for every other run.

Do not expose secrets unless a future explicit credential policy is added.

## Changed Files

Operating systems limit the size of a new process's environment, so `Run` also
writes each run's changed files to two files in a new directory under
`Request.TempDir`. Only the user who runs the daemon can read the directory.
`Run` deletes it when the hook ends. A process that outlives its hook must copy
the list if it still needs it.

| Variable | File content |
|---|---|
| `DISCOBOX_CHANGED_FILES_FILE` | One path per line. Every line ends with a newline. |
| `DISCOBOX_CHANGED_FILES_JSON_FILE` | A JSON array of paths. Only this form holds a path with a newline correctly. |

`DISCOBOX_CHANGED_FILES` and `DISCOBOX_CHANGED_FILES_JSON` hold the list too
when both fit. The limit applies to each `NAME=value` entry:

| Platform | Limit |
|---|---|
| Linux and macOS | 131,071 bytes. Linux cannot start a process with a longer entry. |
| Windows | 16 MiB of UTF-16 code units. CI starts a PowerShell hook with entries of this size. |

When either variable does not fit, `Run` unsets both, sets
`DISCOBOX_CHANGED_FILES_OMITTED=1`, and writes a line to the hook's output. The
variables are unset rather than empty, because an empty list means that no files
changed. A pre-commit hook is not started in this case unless it declares
`changed_files: file`.

A language server is not started for a particular list. `BuildEnv` gives it
empty file variables.

## Exit Code Normalization

Use process exit status when available. Reserve normalized codes for local
execution failures:

- startup failure: command could not be started
- timeout: context deadline exceeded
- cancellation: daemon/client canceled the run

Exact numeric values can follow the Discobot executor conventions during
implementation, but must be documented once chosen.

## AI Workflows

Runner does not implement native AI hooks initially. AI behavior is represented
as normal script execution, where the script calls an external AI CLI and exits
`0` for pass or non-zero for feedback/failure.

## Non-Responsibilities

- Do not discover hooks.
- Do not decide which hooks are queued.
- Do not update database state directly.
- Do not own daemon lifecycle or socket APIs.
