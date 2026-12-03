package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/hooks/api/model"
	"github.com/discobox-ai/x/shorttmp"
)

func TestDaemonEnvironDropsGitHookVariables(t *testing.T) {
	got := daemonEnviron([]string{
		"PATH=/bin",
		"GIT_INDEX_FILE=/repo/.git/next-index-123.lock",
		"GIT_DIR=/repo/.git",
		"GIT_WORK_TREE=/repo",
		"GIT_PREFIX=sub/",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=x",
		"GIT_AUTHOR_NAME=kept",
		"DISCOBOX_SESSION_ID=other",
		"HOME=/home/u",
	}, "session-1")
	want := []string{"PATH=/bin", "GIT_AUTHOR_NAME=kept", "HOME=/home/u", "DISCOBOX_SESSION_ID=session-1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("daemonEnviron = %v, want %v", got, want)
	}
}

func TestStagedFilesListsTheIndexBeingCommitted(t *testing.T) {
	repo := t.TempDir()
	initTestRepo(t, repo)
	ctx := context.Background()
	writeFile(t, filepath.Join(repo, "keep.txt"), "one\n")
	writeFile(t, filepath.Join(repo, "gone.txt"), "bye\n")
	runTestGit(t, repo, "add", ".")

	// Before the first commit there is no HEAD to compare against.
	files, err := stagedFiles(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if want := []model.ChangedFile{{Path: "gone.txt", Kind: "created"}, {Path: "keep.txt", Kind: "created"}}; !reflect.DeepEqual(files, want) {
		t.Fatalf("initial staged files = %v, want %v", files, want)
	}
	runTestGit(t, repo, "commit", "-m", "init")

	writeFile(t, filepath.Join(repo, "keep.txt"), "two\n")
	writeFile(t, filepath.Join(repo, "sub dir", "new.txt"), "new\n")
	runTestGit(t, repo, "add", "keep.txt", "sub dir/new.txt")
	runTestGit(t, repo, "rm", "-q", "gone.txt")
	writeFile(t, filepath.Join(repo, "keep.txt"), "three\n")
	files, err = stagedFiles(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.ChangedFile{{Path: "gone.txt", Kind: "deleted"}, {Path: "keep.txt", Kind: "modified"}, {Path: "sub dir/new.txt", Kind: "created"}}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("staged files = %v, want %v", files, want)
	}
	partial, err := partiallyStagedPaths(ctx, repo, files)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(partial, []string{"keep.txt"}) {
		t.Fatalf("partially staged = %v, want [keep.txt]", partial)
	}

	// Git hands a hook its index in GIT_INDEX_FILE (a temporary one under
	// commit -a); the staged list and tree follow it.
	alt := filepath.Join(t.TempDir(), "index")
	cmd := exec.CommandContext(ctx, "git", "read-tree", "HEAD")
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+alt)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("read-tree: %v\n%s", err, out)
	}
	t.Setenv("GIT_INDEX_FILE", alt)
	files, err = stagedFiles(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("staged files with GIT_INDEX_FILE at HEAD = %v, want none", files)
	}
	tree, err := indexTree(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if head := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD^{tree}")); tree != head {
		t.Fatalf("index tree = %s, want HEAD's tree %s", tree, head)
	}
}

func TestIndexTreeLeavesALockedIndexAlone(t *testing.T) {
	repo := t.TempDir()
	initTestRepo(t, repo)
	ctx := context.Background()

	// Nothing staged yet, no index file: the empty tree.
	tree, err := indexTree(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if tree != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" {
		t.Fatalf("index tree of an empty repository = %s, want the empty tree", tree)
	}

	writeFile(t, filepath.Join(repo, "a.txt"), "a\n")
	runTestGit(t, repo, "add", "a.txt")
	indexPath := filepath.Join(repo, ".git", "index")
	before := mustReadFile(t, indexPath)
	// Another git process holds the index lock, as during any git command.
	writeFile(t, filepath.Join(repo, ".git", "index.lock"), "")
	tree, err = indexTree(ctx, repo)
	if err != nil {
		t.Fatalf("index tree with index.lock held: %v", err)
	}
	if got := strings.TrimSpace(runTestGit(t, repo, "cat-file", "-p", tree)); !strings.Contains(got, "a.txt") {
		t.Fatalf("tree %s = %q, want it to hold a.txt", tree, got)
	}
	if after := mustReadFile(t, indexPath); !bytes.Equal(before, after) {
		t.Fatal("indexTree rewrote the index")
	}
}

func TestInstallPreCommitHookRefusesAForeignHook(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hooks", "pre-commit")
	if err := installPreCommitHook(path, "/opt/it's/discobox-hooks"); err != nil {
		t.Fatal(err)
	}
	script := string(mustReadFile(t, path))
	if !strings.Contains(script, preCommitHookMarker) || !strings.Contains(script, `bin='/opt/it'"'"'s/discobox-hooks'`) {
		t.Fatalf("hook script:\n%s", script)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0) {
		t.Fatalf("hook is not executable: %v %v", info, err)
	}
	// Reinstalling rewrites our own hook.
	if err := installPreCommitHook(path, "/usr/bin/discobox-hooks"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mustReadFile(t, path)), "bin='/usr/bin/discobox-hooks'") {
		t.Fatal("reinstall did not update the executable path")
	}
	removed, err := uninstallPreCommitHook(path)
	if err != nil || !removed {
		t.Fatalf("uninstall = %v, %v", removed, err)
	}
	if removed, err := uninstallPreCommitHook(path); err != nil || removed {
		t.Fatalf("uninstall with nothing installed = %v, %v", removed, err)
	}

	foreign := "#!/bin/sh\nnpx lint-staged\n"
	writeFile(t, path, foreign)
	err = installPreCommitHook(path, "/usr/bin/discobox-hooks")
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), preCommitChainLine) {
		t.Fatalf("install over a foreign hook: %v", err)
	}
	if _, err := uninstallPreCommitHook(path); err == nil {
		t.Fatal("uninstall removed a foreign hook")
	}
	if got := string(mustReadFile(t, path)); got != foreign {
		t.Fatalf("foreign hook changed to:\n%s", got)
	}
}

func TestInstallPreCommitFollowsCoreHooksPath(t *testing.T) {
	repo := t.TempDir()
	initTestRepo(t, repo)
	runTestGit(t, repo, "config", "core.hooksPath", "tools/githooks")
	var out bytes.Buffer
	code := run(context.Background(), []string{"--repo-root", repo, "-o", "json", "install-pre-commit"}, cliOptions{stdout: &out, stderr: &out})
	if code != 0 {
		t.Fatalf("install-pre-commit exited %d: %s", code, out.String())
	}
	var resp struct {
		Path       string `json:"path"`
		InWorkTree bool   `json:"in_work_tree"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	want := filepath.Join(repo, "tools", "githooks", "pre-commit")
	if resp.Path != want || !resp.InWorkTree {
		t.Fatalf("install = %+v, want %s inside the work tree", resp, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatal(err)
	}

	runTestGit(t, repo, "config", "--unset", "core.hooksPath")
	out.Reset()
	if code := run(context.Background(), []string{"--repo-root", repo, "-o", "json", "install-pre-commit"}, cliOptions{stdout: &out, stderr: &out}); code != 0 {
		t.Fatalf("install-pre-commit exited %d: %s", code, out.String())
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Path != filepath.Join(repo, ".git", "hooks", "pre-commit") || resp.InWorkTree {
		t.Fatalf("install = %+v, want .git/hooks/pre-commit", resp)
	}
}

// TestGitCommitRunsPreCommitHooksThroughTheDaemon builds the CLI, installs the
// Git hook and commits through it, with a real daemon.
func TestGitCommitRunsPreCommitHooksThroughTheDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the CLI and starts a daemon")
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

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakePreCommitDaemon serves /pre-commit on the session socket for repo with
// handle, which gets the 1-based request number.
func fakePreCommitDaemon(t *testing.T, handle func(n int, w http.ResponseWriter, req model.PreCommitRequest)) *app {
	t.Helper()
	temp := shorttmp.Dir(t)
	t.Setenv("XDG_STATE_HOME", filepath.Join(temp, "state"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(temp, "run"))
	repo := filepath.Join(temp, "repo")
	paths := computeSessionPaths(repo, "fake")
	if err := os.MkdirAll(paths.RuntimeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", paths.Socket)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req model.PreCommitRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		n++
		handle(n, w, req)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return &app{opts: cliOptions{repoRoot: repo, sessionID: "fake", noStart: true}}
}

func TestWaitForPreCommitReattachesAfterADroppedConnection(t *testing.T) {
	var first model.PreCommitRequest
	a := fakePreCommitDaemon(t, func(n int, w http.ResponseWriter, req model.PreCommitRequest) {
		if n == 1 {
			first = req
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		if req.GateID != first.GateID || len(req.StagedFiles) != 1 || req.IndexTree != "tree1" {
			t.Errorf("retry = %+v, want the first request again (%+v)", req, first)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(model.PreCommitResponse{GateID: req.GateID, Done: true, Passed: true})
	})
	req := model.PreCommitRequest{StagedFiles: []model.ChangedFile{{Path: "a.go", Kind: "modified"}}, IndexTree: "tree1"}
	resp, err := a.waitForPreCommit(context.Background(), req, time.Minute, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Passed || first.GateID == "" {
		t.Fatalf("response = %+v, first gate id %q", resp, first.GateID)
	}
}

func TestWaitForPreCommitNamesTheHookThatDidNotFinish(t *testing.T) {
	a := fakePreCommitDaemon(t, func(_ int, w http.ResponseWriter, req model.PreCommitRequest) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(model.PreCommitResponse{GateID: req.GateID, Hooks: []model.PreCommitHookResult{{HookID: "hangs", Status: model.PreCommitHookRunning}}})
	})
	_, err := a.waitForPreCommit(context.Background(), model.PreCommitRequest{}, 200*time.Millisecond, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "unfinished: hangs") {
		t.Fatalf("err = %v, want it to name the unfinished hook", err)
	}
}
