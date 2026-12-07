# Hook Launch Design

`hooklaunch` is the one place that knows each platform's hook file forms and
how each form is started (ADR 26-11-25-832). It has no state and starts
nothing itself.

## Forms

- On Windows a hook is a file with a Windows extension, for now only `.ps1`.
- On every other platform a hook is any other file; `.ps1` files are not hooks.

`IsPlatformForm(name, goos)` answers this for discovery (`parser`), and
`IsWindowsForm` tells the parser which validation a file gets: a `.ps1` hook
needs no shebang and no executable bit. Extensions compare without case.

## Starting a hook

`Command(path, args)` returns the program and arguments to start the hook file:

- a `.ps1` file on Windows:
  `%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe -NoLogo
  -NoProfile -NonInteractive -ExecutionPolicy Bypass -File <path> <args>`.
  Windows PowerShell 5.1 ships at that fixed path on every supported Windows,
  so the program never comes from `PATH`. `-ExecutionPolicy Bypass` applies to
  that process only; the default client policy refuses every script file.
  `-File` exits with the script's `exit` code.
- anything else: `path` and `args` unchanged. On Unix the kernel honors the
  shebang.

Nothing in the file is read to choose the program: the extension alone decides.

Both spawn sites call it in the parent process: `runner.Run` before
`exec.CommandContext`, and `lspclient.Start` before
`processhelper.CommandContext`, so the process helper stays free of hook
semantics.

## PowerShell hook example

A repository that wants a hook on both Unix and Windows keeps two files, such
as `go-check.sh` and `go-check.ps1`. A Windows hook is a PowerShell script with
the same `#---` front matter and no shebang:

```powershell
#---
# name: Go tests
# type: file
# pattern: "**/*.go"
#---
go test ./...
exit $LASTEXITCODE
```

Windows PowerShell 5.1 does not stop a script when a native command fails, and
`-File` exits with the value of an explicit `exit` (or 1 after a terminating
error). A `.ps1` hook therefore ends with `exit $LASTEXITCODE`, or its own
`exit`, so its exit status reflects the command it ran.
