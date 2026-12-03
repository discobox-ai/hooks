package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/x/shorttmp"
)

// TestGitCommitRunsPreCommitHooksThroughTheDaemon builds the CLI, installs the
// Git hook and commits through it, with a real daemon.
func TestGitCommitRunsPreCommitHooksThroughTheDaemon(t *testing.T) {
	if os.Getenv("HOOKS_E2E") != "1" || testing.Short() {
		t.Skip("set HOOKS_E2E=1 to build the CLI and start a daemon")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the hooks here are /bin/sh scripts, which the runner cannot exec on Windows")
	}
	temp := shorttmp.Dir(t)
	bin := filepath.Join(temp, "discobox-hooks")
	build := exec.CommandContext(context.Background(), "go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	repo := filepath.Join(temp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	initTestRepo(t, repo)
	env := append(os.Environ(),
		"XDG_STATE_HOME="+filepath.Join(temp, "state"),
		"XDG_RUNTIME_DIR="+filepath.Join(temp, "run"),
		"DISCOBOX_SESSION_ID=commit-test",
	)
	cli := func(args ...string) (string, error) {
		cmd := exec.CommandContext(context.Background(), bin, args...)
		cmd.Dir = repo
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repo
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	t.Cleanup(func() { _, _ = cli("daemon", "shutdown") })

	// The hook fails when a staged Go file contains "BROKEN", reading the
	// staged bytes through DISCOBOX_INDEX_TREE rather than the working tree.
	writeFile(t, filepath.Join(repo, ".discobox", "hooks", "no-broken"), `#!/bin/sh
#---
# name: No broken
# type: pre-commit
# pattern: "**/*.go"
#---
for f in $DISCOBOX_CHANGED_FILES; do
  if git show "$DISCOBOX_INDEX_TREE:$f" 2>/dev/null | grep -q BROKEN; then
    echo "$f is broken"
    exit 1
  fi
done
`)
	if err := os.Chmod(filepath.Join(repo, ".discobox", "hooks", "no-broken"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := cli("install-pre-commit"); err != nil {
		t.Fatalf("install-pre-commit: %v\n%s", err, out)
	}

	writeFile(t, filepath.Join(repo, "main.go"), "package main\n")
	if out, err := git("add", "."); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	if out, err := git("commit", "-m", "good"); err != nil {
		t.Fatalf("a clean commit failed: %v\n%s", err, out)
	}

	writeFile(t, filepath.Join(repo, "main.go"), "package main\n// BROKEN\n")
	out, err := git("commit", "-am", "bad")
	if err == nil {
		t.Fatalf("a commit with a failing pre-commit hook succeeded:\n%s", out)
	}
	if !strings.Contains(out, "main.go is broken") || !strings.Contains(out, "--no-verify") {
		t.Fatalf("commit output does not show the hook's failure:\n%s", out)
	}
	if head, _ := git("log", "--format=%s", "-1"); strings.TrimSpace(head) != "good" {
		t.Fatalf("HEAD moved to %q", head)
	}

	// The result is in the committer's session, like any other run.
	runsOut, err := cli("runs", "no-broken", "-o", "json")
	if err != nil {
		t.Fatalf("runs: %v\n%s", err, runsOut)
	}
	if !strings.Contains(runsOut, `"trigger": "pre-commit"`) || !strings.Contains(runsOut, `"status": "failure"`) {
		t.Fatalf("runs did not show the gate run:\n%s", runsOut)
	}

	// The daemon the first commit started kept no hook-time Git variables:
	// a later commit with a different index still sees its own files.
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n// fixed\n")
	if out, err := git("commit", "-am", "fixed"); err != nil {
		t.Fatalf("commit after the fix failed: %v\n%s", err, out)
	}

	// Paused hooks are skipped, not failed.
	if out, err := cli("pause", "no-broken"); err != nil {
		t.Fatalf("pause: %v\n%s", err, out)
	}
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n// BROKEN again\n")
	if out, err := git("commit", "-am", "paused"); err != nil || !strings.Contains(out, "skipped pre-commit hook no-broken (paused)") {
		t.Fatalf("commit with the hook paused: %v\n%s", err, out)
	}

	// With the daemon unreachable and not allowed to start, the commit fails.
	if out, err := cli("resume", "no-broken"); err != nil {
		t.Fatalf("resume: %v\n%s", err, out)
	}
	if out, err := cli("daemon", "shutdown"); err != nil {
		t.Fatalf("shutdown: %v\n%s", err, out)
	}
	waitForSocketGone(t, computeSessionPathsWithEnv(t, env, repo, "commit-test").Socket)
	writeFile(t, filepath.Join(repo, "README"), "x\n")
	if out, err := git("add", "README"); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	hookPath := filepath.Join(repo, ".git", "hooks", "pre-commit")
	writeFile(t, hookPath, "#!/bin/sh\n"+preCommitHookMarker+"\nexec "+shellQuote(bin)+" --no-start pre-commit\n")
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := git("commit", "-m", "no daemon"); err == nil || !strings.Contains(out, "could not run") {
		t.Fatalf("commit without a daemon: %v\n%s", err, out)
	}
	if out, err := cli("uninstall-pre-commit"); err != nil {
		t.Fatalf("uninstall-pre-commit: %v\n%s", err, out)
	}
	if out, err := git("commit", "-m", "no hook"); err != nil {
		t.Fatalf("commit after uninstall: %v\n%s", err, out)
	}
}

func computeSessionPathsWithEnv(t *testing.T, env []string, repo, session string) sessionPaths {
	t.Helper()
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "XDG_STATE_HOME="); ok {
			t.Setenv("XDG_STATE_HOME", v)
		}
		if v, ok := strings.CutPrefix(kv, "XDG_RUNTIME_DIR="); ok {
			t.Setenv("XDG_RUNTIME_DIR", v)
		}
	}
	return computeSessionPaths(repo, session)
}

func waitForSocketGone(t *testing.T, socket string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(socket); os.IsNotExist(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("daemon socket %s still exists", socket)
}
