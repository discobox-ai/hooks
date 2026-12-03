package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/hooks/internal/daemon"
	"github.com/discobox-ai/hooks/pkg/api/model"
	"github.com/discobox-ai/hooks/pkg/client"
	"github.com/discobox-ai/x/shorttmp"
)

// A daemon has to be able to listen on the session socket that
// computeSessionPaths derives from an ordinary state home. The runtime
// directory falls back to the state home when XDG_RUNTIME_DIR is unset (always
// on Windows and macOS, and on Linux without a systemd login session), and a
// harness session id is a UUID.
func TestSessionSocketFitsUnderOrdinaryStateHome(t *testing.T) {
	// Pad a short temp root out to the length of a typical state home:
	// /home/darren/.local/state is 25 bytes, C:\Users\darren\AppData\Local 29.
	const stateHomeLen = 25
	root := shorttmp.Dir(t)
	if len(root)+1 >= stateHomeLen {
		t.Skipf("temp root %q is already longer than a typical state home", root)
	}
	state := filepath.Join(root, strings.Repeat("s", stateHomeLen-len(root)-1))
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_RUNTIME_DIR", "")
	os.Unsetenv("XDG_RUNTIME_DIR")

	paths := computeSessionPaths(filepath.Join(root, "repo"), "0b9c6a52-3f7e-4d0a-9a51-6c2f1e8d4b37")
	if err := os.MkdirAll(paths.RuntimeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", paths.Socket)
	if err != nil {
		t.Fatalf("listen on session socket (%d bytes) %q: %v", len(paths.Socket), paths.Socket, err)
	}
	ln.Close()
}

// Sessions that share a database (their IDs reduce to one path component)
// share a runtime directory and so a daemon; a different session or repository
// gets its own. The layout after the runtime home is a fixed 44 bytes.
func TestRuntimeDirIsKeyedBySessionComponentAndRepo(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	repo := filepath.Clean("/tmp/repo")

	a := computeSessionPaths(repo, "s/1")
	if b := computeSessionPaths(repo, "s-1"); b.RuntimeDir != a.RuntimeDir || b.DB != a.DB {
		t.Fatalf("sessions sharing a database got different runtime dirs: %q, %q", a.RuntimeDir, b.RuntimeDir)
	}
	if b := computeSessionPaths(repo, "s-2"); b.RuntimeDir == a.RuntimeDir {
		t.Fatalf("different sessions share runtime dir %q", a.RuntimeDir)
	}
	if b := computeSessionPaths(filepath.Clean("/tmp/other"), "s-1"); b.RuntimeDir == a.RuntimeDir {
		t.Fatalf("different repositories share runtime dir %q", a.RuntimeDir)
	}
	long := computeSessionPaths(repo, strings.Repeat("x", 500))
	if got := len(long.Socket) - len(runtimeHome()); got != 44 {
		t.Fatalf("socket path after runtime home is %d bytes, want 44: %q", got, long.Socket)
	}
}

// A runtime home too long for the socket fails the command at once, naming the
// path, its length and the remedy, before anything is created or started.
func TestOverlongSocketPathFailsBeforeStarting(t *testing.T) {
	root := shorttmp.Dir(t)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	runtime := filepath.Join(root, strings.Repeat("r", 100))
	t.Setenv("XDG_RUNTIME_DIR", runtime)

	var stdout, stderr bytes.Buffer
	cmd := newRootCommand(cliOptions{repoRoot: filepath.Join(root, "repo"), sessionID: "s", stdout: &stdout, stderr: &stderr})
	cmd.SetArgs([]string{"ls"})
	err := cmd.Execute()
	var tooLong *daemon.SocketPathTooLongError
	if !errors.As(err, &tooLong) {
		t.Fatalf("ls with an overlong socket path: err = %v, want a SocketPathTooLongError", err)
	}
	for _, want := range []string{tooLong.Path, fmt.Sprint(len(tooLong.Path)), fmt.Sprint(daemon.SocketPathLimit()), "XDG_RUNTIME_DIR"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
	if _, statErr := os.Stat(runtime); !os.IsNotExist(statErr) {
		t.Fatalf("runtime home was created: %v", statErr)
	}
}

// A daemon an older build started at the legacy runtime path is asked to shut
// down, and the legacy runtime metadata of a dead process is cleared, before a
// daemon starts at the new path.
func TestShutdownLegacyDaemon(t *testing.T) {
	root := shorttmp.Dir(t)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "s"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "r"))
	paths := computeSessionPaths(filepath.Join(root, "repo"), "sess")
	legacy := paths.inRuntimeDir(paths.LegacyRuntimeDir)
	if err := os.MkdirAll(legacy.RuntimeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Record a process that has exited in the legacy runtime.json.
	//nolint:gosec // Re-executes this test binary with a fixed test selector.
	exited := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(hookDaemonRuntimeFile{SessionID: paths.SessionID, RepoRoot: paths.RepoRoot, PID: exited.Process.Pid})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy.Runtime, data, 0o644); err != nil {
		t.Fatal(err)
	}

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", legacy.Socket)
	if err != nil {
		t.Fatal(err)
	}
	shutdowns := make(chan struct{}, 1)
	var srv *http.Server
	srv = &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/ping":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(client.PingResponse{OK: true, SessionID: "sess"}); err != nil {
				t.Errorf("encode legacy ping: %v", err)
			}
		case "/shutdown":
			shutdowns <- struct{}{}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(model.ShutdownResponse{OK: true}); err != nil {
				t.Errorf("encode legacy shutdown: %v", err)
			}
			go func() { _ = srv.Shutdown(context.Background()) }()
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Shutdown(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := shutdownLegacyDaemon(ctx, paths); err != nil {
		t.Fatalf("shutdownLegacyDaemon: %v", err)
	}
	select {
	case <-shutdowns:
	default:
		t.Fatal("the legacy daemon was not asked to shut down")
	}
	if _, err := os.Stat(legacy.Runtime); !os.IsNotExist(err) {
		t.Fatalf("legacy runtime.json of an exited process was kept: %v", err)
	}
	if _, err := os.Stat(legacy.RuntimeDir); err != nil {
		t.Fatalf("legacy runtime directory was removed: %v", err)
	}

	// With no legacy daemon, nothing is in the way.
	if err := shutdownLegacyDaemon(ctx, paths); err != nil {
		t.Fatalf("shutdownLegacyDaemon with no legacy daemon: %v", err)
	}
}
