# 26-11-25-832 — On Windows, hooks are PowerShell scripts, and each platform ignores the other's

- **Status**: Accepted
- **Date**: 2026-11-25
  Accepted by the owner by merging #22, 2026-12-02

## Context

A hook file is a script with a shebang, front matter, and a body
(`parser/DESIGN.md`, Hook File Shapes). The parser requires the shebang for
both engines that start a process, `engine: script` and `engine: lsp`
(`parser/parser.go:311`, `:319`). It checks the executable bit everywhere
except Windows (`:314`, `:322`), so a hook passes discovery on Windows.

Both places that start a hook hand the file's path to the OS as the program:

- **Script hooks.** `runner.Run` resolves `Hook.Command` against the
  repository root and calls `exec.CommandContext(ctx, cmdPath, Args...)`
  (`runner/runner.go:135`). The daemon fills `Command` with the hook's
  absolute path (`runnerHookDefinition`, `daemon/daemon.go:1200`).
- **LSP hooks.** `lspclient.Start` passes the hook's path as
  `CommandOptions.Command` to `processhelper.CommandContext`
  (`lspclient/client.go:119`). That re-execs the daemon binary as a helper.
  The helper then runs `exec.CommandContext(…, childArgs[0], …)`
  (`processhelper/helper.go:84`).

On Unix the kernel reads the shebang and starts the interpreter. Windows
doesn't. `CreateProcess` only starts PE images (and, through `cmd.exe`,
`.bat` and `.cmd` files). So every hook fails to start with
`%1 is not a valid Win32 application`. A script hook records exit 126
(`runner.ExitCodeStartup`). An LSP hook's helper exits 126 with
`start child: …`.

Because of this, the tests that need a hook to run skip on Windows:
`runner/runner_test.go:53,83` and `daemon/daemon_test.go:43`
(`requireExecutableHooks`). That helper is called by five daemon tests and by
the LSP startup test in `daemon/lsp_startup_test.go:67`. The owner decided on
2026-11-24 (#1) that discobox-hooks targets Windows too.

Windows has no single way to run a shell script. `sh` and `bash` come from Git
for Windows (whose installer doesn't put them on `PATH`), from MSYS2 or
Cygwin, or from the WSL launcher in `System32`, which runs the script in a
Linux VM. Honoring a `#!` line on Windows means deciding what `/bin/sh` or
`/usr/bin/env python3` names there, and that is a mapping this project would
have to invent and maintain. The first draft of this ADR proposed that
mapping. The owner rejected it on PR #22 (2026-11-25), choosing a
Windows-native hook form instead. On #18 (2026-12-02), the owner limited that
form to PowerShell (`.ps1`) for now.

Other facts the decision depends on:

- **Front matter.** `discobox-ai/x/frontmatter` reads a `#---` block of `#`
  comment lines (`DelimiterHash`). In PowerShell, `#` starts a comment, so a
  `.ps1` file can carry front matter with no change to the format. The
  library also normalizes CRLF line endings before parsing.
- **Hook IDs.** `frontmatter.NormalizeID` drops a known extension before
  deriving the ID. `.ps1` isn't in its list (`idExtensions`), so `lint.ps1`
  would get the ID `lint-ps1` and `lint.sh` would get `lint`.
- **PowerShell on Windows.** Windows PowerShell 5.1
  (`%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe`) ships with
  every supported Windows. PowerShell 7 (`pwsh.exe`) is a separate install.
  Neither runs a `.ps1` file handed to `CreateProcess`. The default execution
  policy on Windows client editions (`Restricted`) refuses to run any script
  file.
- **Process trees.** `runner/process_windows.go` and
  `processhelper/process_windows.go` kill only the direct child. That's #23.

## Decision

1. **Each platform has its own hook forms, chosen by file extension.** On
   Windows, discovery reads only files whose extension is in the Windows set.
   That set is `.ps1` for now. On every other platform, discovery skips files
   with an extension in the Windows set and reads the rest as it does today.
   A skipped file isn't a validation error and doesn't appear in status. It
   is ignored the way hidden files are. A repository that wants a hook on both
   platforms keeps two files, such as `lint.sh` and `lint.ps1`.

2. **A Windows hook is a PowerShell script with `#---` front matter.** For
   example:

   ```powershell
   #---
   # name: Go tests
   # type: file
   # pattern: "**/*.go"
   #---
   go test ./...
   exit $LASTEXITCODE
   ```

   The fields and their meaning are the same as for any other hook, and so is
   every validation rule except the two about the file itself. A `.ps1` hook
   needs no shebang and no executable bit. `engine: script` and `engine: lsp`
   both apply. The rules for Unix hooks (a shebang, and the executable bit) are
   unchanged.

3. **The daemon starts a `.ps1` hook with Windows PowerShell, always the same
   way.** The command is:

   ```
   %SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe
     -NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass
     -File <hook's absolute path> <hook's arguments>
   ```

   The program is found from `%SystemRoot%` and not looked up on `PATH`, so
   what starts the hook doesn't depend on the user's `PATH`. Nothing in the
   file is read to choose it: the extension alone decides. `-ExecutionPolicy
   Bypass` applies to that process only. It's needed because the default
   policy refuses every script file. The hook is code from the repository,
   which runs without any such gate on Unix. `-NoProfile` keeps the user's
   profile out of the run. `powershell.exe -File` exits with the script's
   `exit` code, so the runner records it as it records a Unix hook's exit
   status. The working directory, the environment (`runner.BuildEnv`), output
   capture, and timeout handling don't change.

4. **One launcher serves both spawn sites, and it runs in the parent.** A small
   function maps a hook path and its arguments to the program and arguments to
   start. For a `.ps1` file it returns the command in step 3. For anything
   else it returns them unchanged, and on Unix the kernel keeps honoring the
   shebang. `runner.Run` calls it before `exec.CommandContext`.
   `lspclient.Start` calls it before `processhelper.CommandContext`, so the
   helper is handed `powershell.exe … -File <hook>` and stays free of hook
   semantics. It is the only place that knows how a hook form is started.

5. **`.ps1` becomes a known ID extension, so the two files of one hook share an
   ID.** `lint.sh` and `lint.ps1` both have the ID `lint`. Status, run
   history and diagnostics, which are all keyed by hook ID, then read the same
   on every platform. This means adding `.ps1` to `idExtensions` in
   `discobox-ai/x/frontmatter`. That change comes first, and this repository
   then moves to the new version. `parser_test.go`'s ID contract test gains a
   `.ps1` case.

6. **Unix doesn't change.** Hooks are still exec'd by path. The kernel still
   interprets the shebang. The executable bit is still required. The only
   difference is that `.ps1` files in the hooks directory are now skipped,
   where today they fail validation for lacking a shebang or the executable
   bit.

7. **The tests that skip because hooks can't run, run.** On Windows, the
   runner's success and failure tests and the six tests that call
   `requireExecutableHooks` stop skipping. Each writes a `.ps1` hook there in
   place of its `#!/bin/sh` one, with the same output and exit status. The
   parser gets tests for step 1 (each platform skips the other's files) and
   step 2 (a `.ps1` hook needs no shebang), run on every platform with the
   platform as a parameter. The launcher gets a test for step 3's command. The
   process-tree tests (`runner_test.go:112`, `lspclient/client_test.go:222`,
   `processhelper/helper_test.go:21`) still skip on Windows until #23.

## Alternatives rejected

- **Read the shebang on Windows and start its interpreter** (this ADR's first
  draft). Resolve `/bin/sh` and `/usr/bin/env X` by base name on `PATH`,
  skipping the WSL launcher, then in Git for Windows. That would let one hook
  file serve both platforms. But it means interpreting what a Unix path names
  on a system that has no such path, choosing among several shells, and
  keeping that mapping working as installs vary. The owner doesn't want this
  project to define how a shell script runs on Windows.
- **Run every hook through one shell on Windows** (Git Bash's `bash.exe`, or
  one the user configures). This needs less code than mapping shebangs, but
  it still picks a POSIX shell for the user. It also feeds a
  `#!/usr/bin/env python3` hook to `bash`.
- **Run the hook through Git for Windows' `sh`, and let MSYS honor the
  shebang.** This makes Git for Windows a prerequisite for every hook. It adds
  a shell to every run and relies on MSYS path mapping.
- **Run hooks in WSL.** The hook would run in a Linux VM, where the
  repository's Windows path, the `DISCOBOX_*` paths and the socket aren't the
  paths the hook sees. WSL is also often not installed.
- **Start `.ps1` hooks with PowerShell 7 (`pwsh.exe`), or look PowerShell up on
  `PATH`.** `pwsh` isn't installed by default, and a `PATH` lookup makes the
  host depend on the user's environment. Windows PowerShell 5.1 is on every
  machine at a fixed path. A hook that needs PowerShell 7 can start `pwsh`
  itself.
- **Also accept `.cmd` and `.bat` now.** These are the only script forms that
  Windows starts by itself. But they can't carry front matter:
  `discobox-ai/x/frontmatter` has no `::` or `REM` delimiter, and `cmd.exe`
  would try to run a `#---` line as a command. The owner limited the first
  form to `.ps1`. The Windows extension set in step 1 is where they would be
  added later.
- **Run `.ps1` hooks on every platform** (with `pwsh` on Linux and macOS). It
  would let one PowerShell file serve both platforms. But it adds a
  dependency Unix users don't have, and it gives Unix two hook forms for one
  hook. The owner chose that each platform ignores the other's forms.
- **Choose the platform with a front-matter field** (`platform: windows`)
  instead of the extension. The extension already decides how the file is
  started, and a field would need to agree with it. The field could also be
  set wrong.
- **Resolve the launch command in the process helper.** The helper would need
  hook knowledge that `processhelper/DESIGN.md` keeps out of it. The runner
  would also need its own copy.

## Consequences

- On Windows, a `.ps1` hook runs, with its output and exit status recorded as
  on Unix. A repository's existing shell hooks are ignored there. Until it adds
  `.ps1` files, a Windows machine runs no hooks for it, and status shows none.
- A hook that should run everywhere is written twice, once per platform, and
  the two copies can drift. Sharing an ID (step 5) at least makes their status
  and history line up.
- A `.ps1` hook has to set its exit status itself. In Windows PowerShell 5.1,
  a native command's non-zero exit doesn't stop the script. `-File` exits with
  the value of an explicit `exit`, and with 1 after a terminating error.
  Without either, the exit code doesn't reliably reflect a failed command. The
  example in step 2, and the one `parser/DESIGN.md` will show, end with
  `exit $LASTEXITCODE`.
- `engine: ai` prompt files (`.md`) aren't in the Windows set, so step 1
  ignores them on Windows. They're never executed, but they no longer appear in
  Windows status (Open).
- On Windows, a hook's timeout or cancellation kills `powershell.exe` but not
  what it started. That's #23. It doesn't block hooks running.
- `parser/DESIGN.md` (Discovery Scope, Hook File Shapes, Engines, IDs, the
  validation summary), `runner/DESIGN.md` and `processhelper/DESIGN.md` are
  updated with the implementation.
- "Passes on Windows CI" depends on the Windows CI job that #12 adds.

## Open (for implementation)

- Whether `engine: ai` prompt files (`.md`) stay visible on Windows as an
  exception to step 1. They're never started, so step 1's reason doesn't apply
  to them. This ADR follows the owner's rule as written and ignores them.
- Whether an LSP server started from a `.ps1` gets its stdin and stdout passed
  through unchanged under Windows PowerShell 5.1. If PowerShell re-encodes the
  stream, the hook has to start the server another way. Windows CI decides,
  with `daemon/lsp_startup_test.go`.
- The launcher's package name, and whether it also reports the launch command
  in status.
