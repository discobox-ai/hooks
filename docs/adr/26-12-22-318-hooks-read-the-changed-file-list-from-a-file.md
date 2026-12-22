# 26-12-22-318 — Hooks read the changed file list from a file, and lists too large for the environment are left out of it

- **Status**: Proposed
- **Date**: 2026-12-22

## Context

The runner gives a script hook its changed files in two environment
variables. `DISCOBOX_CHANGED_FILES` holds one path per line, and
`DISCOBOX_CHANGED_FILES_JSON` holds a JSON array (`BuildEnv` in
`internal/runner/runner.go`). Both always hold the whole list. File hooks and
pre-commit hooks use the same code.

Operating systems limit the environment of a new process:

- Linux limits each variable. With 4 KiB pages, the longest entry that starts
  is 131,071 bytes, counting the name and the `=` (measured on x86_64 for this
  ADR). Two variables of that size together also start.
- macOS documents a limit of 1 MiB for all arguments and variables together.
- Windows documents a limit of 32,767 characters for each variable.

The macOS and Windows limits come from their documentation and were not
measured.

When a variable is over the limit, the hook does not start. In issue #34,
3,295 changed files were enough. `FinishRun` (`internal/store/store.go`) then
puts the failed run's files back in the hook's pending list and blocks the
other queued hooks. The next run gets the same list and fails the same way, so
the session cannot recover. This happens even when the script never reads the
list.

The reason is also hidden. The run row and the hook status store the start
error, but the hook has written no log lines. `check` and `output` read only
log lines for a script hook, so they show no output.

The two variables are public. Repositories have hooks that read them, and
those hooks do not know about any new variable.

## Decision

### 1. Every script hook run gets the full list in files

Before it starts a script hook, the runner writes the changed files to two
files and exports their absolute paths:

| Variable | File content |
|---|---|
| `DISCOBOX_CHANGED_FILES_FILE` | One path per line. Every line ends with a newline. |
| `DISCOBOX_CHANGED_FILES_JSON_FILE` | The JSON array that `DISCOBOX_CHANGED_FILES_JSON` holds. |

Both files are UTF-8 without a byte order mark. The runner writes them on
every run, whatever the size of the list. For a run with no changed files, the
first file is empty and the second holds an empty array. A hook that reads
the files therefore needs no second way to get the list.

The files go in a directory for that run, under the daemon's existing
temporary directory (`Config.TempDir`). That directory is outside the
repository, so writing there does not trigger hooks. The runner deletes the
run's directory when the run ends. If the daemon dies first, the next daemon
deletes it, because a daemon empties its temporary directory when it starts. A
process that outlives its hook must copy the list if it still needs it.

The files are temporary copies. The database is still the record of what
changed.

If the runner cannot write the files, the run fails without starting the hook,
and section 3 applies to the error.

A language server is not started for a particular list of files. It gets both
new variables empty.

### 2. A list that does not fit is left out of the environment

When both existing variables fit, the runner sets them as it does today.
When either is too large, the runner:

- unsets both `DISCOBOX_CHANGED_FILES` and `DISCOBOX_CHANGED_FILES_JSON`,
  including any value inherited from the daemon's own environment;
- sets `DISCOBOX_CHANGED_FILES_OMITTED=1`, which is empty on every other run;
- writes a line to the hook's output that gives the number of changed files
  and names the two file variables.

"Too large" is a fixed size for each platform, applied to each variable
separately: 131,071 bytes for the whole entry on Linux and macOS, and 32,767
characters on Windows. The implementation must confirm the macOS and Windows
sizes by starting a real hook on each, and lower them if the hook does not
start.

Unset is different from empty. An empty `DISCOBOX_CHANGED_FILES` still means
that no files changed. In a script that uses `set -u`, reading the unset
variable stops the script with an error, so the hook fails instead of passing
without checking anything. Windows PowerShell reads unset and empty variables
the same way by default, so a `.ps1` hook must test
`DISCOBOX_CHANGED_FILES_OMITTED` or read the files.

### 3. A hook that does not start says why in its output

When a run ends because the hook could not be started, the daemon writes the
error to that run's log. `check`, `output` and the live event stream already
read the log, so all three show the reason. The CLI needs no special case for
script hooks.

The error stays in the run row and in the hook status. The `pre-commit`
command already prints the error and must not print it twice.

## Alternatives rejected

- **Leave the two variables empty and set only the marker variable.** Issue
  #34's triage recommended this. An existing hook does not know the marker. If
  it loops over an empty list, it checks nothing and passes. Unsetting the
  variables makes the same hook fail if it uses `set -u`.
- **Put a shortened list in the variables.** A hook that checks only the listed
  files would pass without checking the others, and nothing in the value would
  show that files are missing.
- **Send the list on standard input.** Hooks read an empty standard input
  today. A command inside a hook that reads standard input would start to
  consume the list. A script can also read standard input only once.
- **Fail any hook whose list does not fit, unless it declares that it reads the
  files.** This prevents every false pass. It also stops hooks that never
  read the list, such as the `review-lint` hook in issue #34, until someone
  edits them.
- **Split the list and run the hook once for each part.** Many hooks check the
  whole repository and ignore the list, so they would repeat the same work.
  One run would also need several exit codes and outputs.
- **Have the hook ask the daemon for the list, using
  `DISCOBOX_HOOK_RUN_ID`.** Every hook that reads the list would need the
  `discobox-hooks` binary on its `PATH`, or its own socket client. A file needs
  neither.
- **Write the files only when the list does not fit.** Hook authors would have
  to support both ways to get the list, and the file path would be used only
  on very large changes, where it is least likely to have been tested.
- **Try the full environment first, and drop the variables if the start
  fails.** This needs no size for each platform. But the result would depend on
  the size of the user's other variables, so the same change could give a
  hook the list on one machine and not on another.

## Consequences

- A hook starts however many files changed. A session that is already stuck
  recovers when the user upgrades and runs the failed hook again.
- An existing hook that reads the old variables without `set -u` can still
  pass without checking anything when the list does not fit. The line in its
  output is the only sign. The hook documentation must tell authors to read the
  files.
- On macOS, a list between 128 KiB and the system's limit reaches hooks in the
  environment today. It will now be left out, so that Linux and macOS behave
  the same.
- Every script hook run writes two small files. A full disk or a full
  `$XDG_RUNTIME_DIR` now stops hooks from starting, and the output says so.
- A hook can still exceed the limit itself by passing the whole list as an
  argument to another command. The AI review example in `DESIGN.md` does this
  with `claude -p "$prompt"`. The implementation must change that example to
  read the JSON file and send the prompt on standard input.
- An environment that is too large for another reason still stops the hook from
  starting. The output now shows the error.
