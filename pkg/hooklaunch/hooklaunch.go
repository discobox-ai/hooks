// Package hooklaunch knows the hook file forms of each platform and how each
// form is started. It is the one place that maps a hook file to the program the
// OS runs (ADR 26-11-25-832).
package hooklaunch

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// windowsExtensions is the set of hook forms that exist on Windows. On Windows
// only these files are hooks; on every other platform these files are not.
var windowsExtensions = map[string]struct{}{
	".ps1": {},
}

// IsWindowsForm reports whether the hook file name has a Windows hook form's
// extension. The comparison ignores case, as Windows file names do.
func IsWindowsForm(name string) bool {
	_, ok := windowsExtensions[strings.ToLower(filepath.Ext(name))]
	return ok
}

// IsPlatformForm reports whether the hook file name is a hook form of the
// platform goos (a runtime.GOOS value): a Windows form on Windows, any other
// file elsewhere.
func IsPlatformForm(name, goos string) bool {
	return IsWindowsForm(name) == (goos == "windows")
}

// Command returns the program and arguments that start the hook file at path
// with args on this platform.
func Command(path string, args []string) (string, []string) {
	return command(runtime.GOOS, os.Getenv("SystemRoot"), path, args)
}

// command is Command for the platform goos with %SystemRoot% systemRoot.
//
// A Windows PowerShell script on Windows is started by Windows PowerShell 5.1
// at its fixed path under %SystemRoot%, never one found on PATH, so what runs a
// hook does not depend on the user's PATH. Everything else is returned
// unchanged: on Unix the kernel honors the file's shebang.
func command(goos, systemRoot, path string, args []string) (string, []string) {
	if goos != "windows" || strings.ToLower(filepath.Ext(path)) != ".ps1" {
		return path, append([]string(nil), args...)
	}
	if systemRoot == "" {
		systemRoot = `C:\Windows`
	}
	// -ExecutionPolicy Bypass applies to this process only: the default policy
	// on client Windows refuses every script file, and a hook is repository
	// code that runs without such a gate on Unix. -File makes powershell.exe
	// exit with the script's exit code.
	argv := []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path}
	argv = append(argv, args...)
	return powershellPath(systemRoot), argv
}

// powershellPath joins Windows PowerShell's fixed location onto systemRoot with
// backslashes, whatever platform builds the string, so tests of the Windows
// command read the same on every platform.
func powershellPath(systemRoot string) string {
	return strings.TrimRight(systemRoot, `\/`) + `\System32\WindowsPowerShell\v1.0\powershell.exe`
}
