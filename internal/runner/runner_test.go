package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestBuildEnvConstructsDiscoboxContract(t *testing.T) {
	req := Request{
		Hook: HookDefinition{
			ID:      "hook-id",
			Name:    "Hook Name",
			Type:    "file",
			Path:    ".discobox/hooks/hook-id",
			Pattern: "**/*.go",
		},
		SessionID:    "session-1",
		RepoRoot:     "/repo",
		RunID:        "run-1",
		ChangedFiles: []string{"a.go", "dir/b.go"},
		DBPath:       "/tmp/hooks.db",
		SocketPath:   "/tmp/hooks.sock",
		IndexTree:    "4b825dc642cb6eb9a060e54bf8d69288fbee4904",
		Environ:      []string{"PATH=/bin", "DISCOBOX_SESSION_ID=old", "CUSTOM=base"},
		Env:          map[string]string{"CUSTOM": "override", "EXTRA": "value"},
	}

	list, err := newChangedFileList(req.ChangedFiles)
	if err != nil {
		t.Fatal(err)
	}
	env := envMap(buildEnv(req, list))

	assertEnv(t, env, "PATH", "/bin")
	assertEnv(t, env, "CUSTOM", "override")
	assertEnv(t, env, "EXTRA", "value")
	assertEnv(t, env, "DISCOBOX_SESSION_ID", "session-1")
	assertEnv(t, env, "DISCOBOX_REPO_ROOT", "/repo")
	assertEnv(t, env, "DISCOBOX_WORKSPACE", "/repo")
	assertEnv(t, env, "DISCOBOX_HOOK_ID", "hook-id")
	assertEnv(t, env, "DISCOBOX_HOOK_NAME", "Hook Name")
	assertEnv(t, env, "DISCOBOX_HOOK_TYPE", "file")
	assertEnv(t, env, "DISCOBOX_HOOK_PATH", ".discobox/hooks/hook-id")
	assertEnv(t, env, "DISCOBOX_HOOK_PATTERN", "**/*.go")
	assertEnv(t, env, "DISCOBOX_HOOK_RUN_ID", "run-1")
	assertEnv(t, env, "DISCOBOX_CHANGED_FILES", "a.go\ndir/b.go")
	assertEnv(t, env, "DISCOBOX_CHANGED_FILES_JSON", `["a.go","dir/b.go"]`)
	assertEnv(t, env, "DISCOBOX_DB_PATH", "/tmp/hooks.db")
	assertEnv(t, env, "DISCOBOX_SOCKET_PATH", "/tmp/hooks.sock")
	assertEnv(t, env, "DISCOBOX_INDEX_TREE", "4b825dc642cb6eb9a060e54bf8d69288fbee4904")
}

func TestBuildEnvClearsInheritedIndexTreeOutsideAGate(t *testing.T) {
	req := Request{Hook: HookDefinition{ID: "hook-id"}, Environ: []string{"DISCOBOX_INDEX_TREE=stale"}}
	env := envMap(BuildEnv(req))
	assertEnv(t, env, "DISCOBOX_INDEX_TREE", "")
}

func TestRunSuccessCapturesCombinedOutputAndChangedFiles(t *testing.T) {
	repo := t.TempDir()
	script := writePlatformScript(t, repo, "hook", `#!/bin/sh
printf 'cwd=%s\n' "$PWD"
printf 'session=%s\n' "$DISCOBOX_SESSION_ID"
printf 'stderr-line\n' >&2
`, `[Console]::Out.WriteLine("cwd=" + (Get-Location).Path)
[Console]::Out.WriteLine("session=" + $env:DISCOBOX_SESSION_ID)
[Console]::Error.WriteLine("stderr-line")
`)
	res := Run(context.Background(), Request{
		Hook:         HookDefinition{ID: "h1", Name: "Hook", Type: "file", Command: script},
		SessionID:    "s1",
		RepoRoot:     repo,
		RunID:        "r1",
		ChangedFiles: []string{"main.go"},
		Environ:      os.Environ(),
	})

	if !res.Success {
		t.Fatalf("Run success = false, exit=%d err=%v output=%q", res.ExitCode, res.Err, res.Output)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}
	cwdLine, _, _ := strings.Cut(res.Output, "\n")
	cwd, found := strings.CutPrefix(strings.TrimSuffix(cwdLine, "\r"), "cwd=")
	if !found {
		t.Fatalf("Output missing working directory: %q", res.Output)
	}
	// Windows can report the same directory with a different spelling.
	gotDir, err := os.Stat(cwd)
	if err != nil {
		t.Fatalf("stat reported working directory %q: %v", cwd, err)
	}
	wantDir, err := os.Stat(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(gotDir, wantDir) {
		t.Fatalf("Working directory = %q, want %q", cwd, repo)
	}
	if !strings.Contains(res.Output, "session=s1") || !strings.Contains(res.Output, "stderr-line") {
		t.Fatalf("Output missing expected combined content: %q", res.Output)
	}
}

func TestRunFailureReturnsExitCodeAndOutput(t *testing.T) {
	repo := t.TempDir()
	script := writePlatformScript(t, repo, "fail", `#!/bin/sh
echo before-failure
exit 7
`, `Write-Output before-failure
exit 7
`)
	res := Run(context.Background(), Request{
		Hook:     HookDefinition{ID: "h1", Type: "file", Command: script},
		RepoRoot: repo,
		Environ:  os.Environ(),
	})

	if res.Success {
		t.Fatal("Run success = true, want false")
	}
	if res.ExitCode != 7 {
		t.Fatalf("ExitCode = %d, want 7", res.ExitCode)
	}
	if res.Err != nil {
		t.Fatalf("Err = %v, want nil for process exit failure", res.Err)
	}
	if !strings.Contains(res.Output, "before-failure") {
		t.Fatalf("Output missing process output: %q", res.Output)
	}
}

func TestRunTimeoutKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		// On Windows a timeout kills powershell.exe but not what it started
		// (#23), so the late child here would survive.
		t.Skip("process group timeout test is Unix-only")
	}
	repo := t.TempDir()
	marker := filepath.Join(repo, "late-marker")
	script := writeScript(t, repo, "timeout.sh", `#!/bin/sh
(sleep 1; echo late > late-marker)&
echo started
sleep 5
`)

	res := Run(context.Background(), Request{
		Hook:     HookDefinition{ID: "h1", Type: "file", Command: script},
		RepoRoot: repo,
		Timeout:  300 * time.Millisecond,
		Environ:  []string{"PATH=" + os.Getenv("PATH")},
	})

	if res.Success {
		t.Fatal("Run success = true, want timeout failure")
	}
	if !res.TimedOut {
		t.Fatalf("TimedOut = false, result: %+v", res)
	}
	if res.ExitCode != ExitCodeTimeout {
		t.Fatalf("ExitCode = %d, want %d", res.ExitCode, ExitCodeTimeout)
	}
	if !strings.Contains(res.Output, "started") {
		t.Fatalf("Output missing pre-timeout output: %q", res.Output)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("process group child was not killed; marker stat err=%v", err)
	}
}

func TestRunStartsWhenChangedFilesOutgrowTheEnvironment(t *testing.T) {
	repo := t.TempDir()
	script := writePlatformScript(t, repo, "hook", `#!/bin/sh
echo ran
`, `Write-Output ran
`)
	changed := make([]string, 5000)
	for i := range changed {
		changed[i] = fmt.Sprintf("internal/some/package/directory/file_%05d.go", i)
	}
	res := Run(context.Background(), Request{
		Hook:         HookDefinition{ID: "h1", Type: "file", Command: script},
		RepoRoot:     repo,
		ChangedFiles: changed,
		Environ:      os.Environ(),
	})
	if !res.Success {
		t.Fatalf("Run with %d changed files: exit=%d err=%v output=%q, want success", len(changed), res.ExitCode, res.Err, res.Output)
	}
	if !strings.Contains(res.Output, "ran") {
		t.Fatalf("Output = %q, want the hook's output", res.Output)
	}
}

func envMap(env []string) map[string]string {
	out := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			out[k] = v
		}
	}
	return out
}

func assertEnv(t *testing.T, env map[string]string, key, want string) {
	t.Helper()
	if got := env[key]; got != want {
		t.Fatalf("%s = %q, want %q", key, got, want)
	}
}

func writeScript(t *testing.T, dir, name, contents string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return path
}

// writePlatformScript writes a hook script named base in the running platform's
// hook form: base.ps1 with the PowerShell body on Windows, an executable base.sh
// with the shell body (shebang included) elsewhere.
func writePlatformScript(t *testing.T, dir, base, sh, ps1 string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return writeScript(t, dir, base+".ps1", ps1)
	}
	return writeScript(t, dir, base+".sh", sh)
}
