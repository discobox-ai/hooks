# 26-12-22-318 — Hooks read the changed file list from a file, and lists too large for the environment are left out of it

- **Status**: Accepted
- **Date**: 2026-12-22
- Accepted by merging #35, 2026-12-23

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
blocks the other queued hooks. The store adds a failed run's files to the
hook's next run, so the next run gets the same list and fails the same way. The
session cannot recover. This happens even when the script never reads the list.

A pre-commit hook that does not start fails the gate, so the commit is blocked.
ADR 26-11-24-767 made the gate block the commit when it cannot run, because a
gate that passes without checking is worse than one that stops the commit.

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
the files therefore needs no second way to get the list. A path can contain a
newline, and only the JSON file represents that path correctly.

The files go in a directory for that run, under the daemon's existing
temporary directory (`Config.TempDir`). Only the user who runs the daemon can
read a run's directory. `Config.TempDir` can be inside the repository, for
example when the home directory is a Git repository. The watcher must therefore
ignore it, so that writing the files does not trigger hooks.

The runner deletes the run's directory when the run ends. If the daemon dies
first, the next daemon deletes it, because a daemon empties its temporary
directory when it starts. A process that outlives its hook must copy the list if
it still needs it.

This is an exception to a rule in `internal/daemon/DESIGN.md`. The rule allows
only short-lived Git files for snapshots in the temporary directory, and it
forbids a JSON file of changed files for each run under the state directory.
Without `XDG_RUNTIME_DIR`, the temporary directory is inside the state home. The
rule keeps the database as the only lasting record of what changed. These files
do not change that: the daemon never reads them back, and they are deleted when
the run ends. The implementation must add this exception to the rule in
`internal/daemon/DESIGN.md`, and to the similar sentence in the root
`DESIGN.md`.

If the runner cannot write the files, the run fails without starting the hook,
and section 4 applies to the error.

A language server is not started for a particular list of files. It gets both
new variables empty.

### 2. A list that does not fit is left out of a file hook's environment

When both existing variables fit, the runner sets them as it does today.
When either is too large, a pre-commit hook follows section 3. For every other
script hook, the runner:

- unsets both `DISCOBOX_CHANGED_FILES` and `DISCOBOX_CHANGED_FILES_JSON`,
  including any value inherited from the daemon's own environment;
- sets `DISCOBOX_CHANGED_FILES_OMITTED=1`, which is empty on every other run;
- writes a line to the hook's output that gives the number of changed files
  and names the two file variables.

"Too large" is a fixed size for each platform, applied to each variable
separately: 131,071 bytes for the whole entry on Linux and macOS, and 32,767
characters on Windows. The implementation must measure the macOS and Windows
sizes by starting a real hook on each. It must lower a size that does not
start. It must raise the Windows size if larger variables start and the hook
can read them, so that a hook does not lose a list that it gets today.

Unset is different from empty. An empty `DISCOBOX_CHANGED_FILES` still means
that no files changed. In a script that uses `set -u`, reading the unset
variable stops the script with an error, so the hook fails instead of passing
without checking anything. Windows PowerShell reads unset and empty variables
the same way by default, so a `.ps1` hook must test
`DISCOBOX_CHANGED_FILES_OMITTED` or read the files.

A hook that reads an old variable without `set -u` can still pass without
checking anything. `check` must not hide this. When a hook's latest run passed
with its list left out, `check` names the hook and says that it may not have
checked every file. It does this in its text and JSON output, even when all
hooks passed. The exit code does not change.

A hook author can declare in the front matter that the hook does not need the
old variables:

```
# changed_files: file
```

This is correct for a hook that reads the new files, and for a hook that never
reads the list. `check` does not print the warning for a hook with this line.

### 3. A pre-commit hook must declare that it does not need the old variables

When the list does not fit, a pre-commit hook without `changed_files: file` is
not started. The hook fails and the commit is blocked, as it is today. The error
gives the number of staged files, names the two file variables, and says which
front matter line to add.

A pre-commit hook with `changed_files: file` runs. It gets the environment that
section 2 describes for a list that does not fit.

A gate is stricter than a file hook because its result decides whether the
commit is made. A hook that loops over an unset variable would let every staged
file through unchecked, and the `pre-commit` command does not print the output
of a hook that passes.

### 4. A hook that does not start says why in its output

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
- **Require the declaration from file hooks too.** This prevents every false
  pass. It also stops hooks that never read the list, such as the `review-lint`
  hook in issue #34, until someone edits them. A stopped file hook also blocks
  the hooks queued behind it, which is the failure that issue #34 reports.
- **Run every pre-commit hook and print a warning when one passes with its list
  left out.** Git makes the commit whether or not anyone reads the warning.
  Commits that are blocked today would go through unchecked.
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

- The size of the list no longer stops a file hook from starting. If a session
  is already stuck on a hook that ignores the list, it recovers when the user
  upgrades and runs that hook again.
- A session stays stuck on a file hook that uses `set -u` and reads an old
  variable. The hook now starts, then fails with an error that names the
  variable, and it still blocks the hooks behind it. Someone must edit the hook
  to read the files and run it again.
- An existing file hook that reads the old variables without `set -u` can pass
  without checking anything when the list does not fit. The warning from `check`
  and the line in the hook's output are the only signs. The hook documentation
  must tell authors to read the files.
- A commit with too many staged files stays blocked until each matching
  pre-commit hook declares `changed_files: file`. No commit that is blocked
  today passes because of this decision alone. A wrong declaration on a hook that
  still reads the old variables can let a commit through unchecked.
- The parser gets a new front matter field. An older runner does not know the
  field and does not set the new variables, so a hook that reads only the files
  needs an upgraded runner.
- On macOS, a list between 128 KiB and the system's limit reaches hooks in the
  environment today. It will now be left out, so that Linux and macOS behave
  the same. A commit with a list of that size is blocked if a matching
  pre-commit hook does not declare `changed_files: file`.
- Every script hook run writes two small files. A full disk or a full
  `$XDG_RUNTIME_DIR` now stops hooks from starting, and the output says so.
- A hook can still exceed the limit itself by passing the whole list as an
  argument to another command. The AI review example in `DESIGN.md` does this
  with `claude -p "$prompt"`, and it also reads an old variable with `set -u`.
  The implementation must change that example to
  read the JSON file and send the prompt on standard input.
- An environment that is too large for another reason still stops the hook from
  starting. The output now shows the error.
