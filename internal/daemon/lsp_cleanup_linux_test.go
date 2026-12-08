package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/hooks/internal/watcher"
)

func TestLSPCleanupTerminatesServerProcessTree(t *testing.T) {
	for _, action := range []string{"remove", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			r, rt, marker := newLSPRestartTestRuntime(t)
			writeLSPRestartMarker(t, marker)
			writeLSPRestartMarker(t, marker+".stubborn")
			writeLSPRestartMarker(t, marker+".resume")
			r.activateLSPHook(rt.hook, rt, nil)
			var server, child int
			waitForLSPRestartTest(t, func() bool {
				data, _ := os.ReadFile(marker + ".pids")
				_, err := fmt.Sscanf(string(data), "%d %d", &server, &child)
				return err == nil
			})
			t.Cleanup(func() {
				_ = syscall.Kill(server, syscall.SIGKILL)
				_ = syscall.Kill(child, syscall.SIGKILL)
			})
			if action == "remove" {
				removeLSPRestartTestHook(r)
			} else {
				r.closeLSPClients()
			}
			waitForLSPRestartTest(t, func() bool {
				return !lspTestProcessAlive(server) && !lspTestProcessAlive(child)
			})
		})
	}
}

func lspTestProcessAlive(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return !os.IsNotExist(err)
	}
	_, stat, _ := strings.Cut(string(data), ") ")
	return !strings.HasPrefix(stat, "Z ")
}

func TestLSPWorkspaceWriteFailureRestartsAndReplays(t *testing.T) {
	r, rt, marker := newLSPRestartTestRuntime(t)
	r.lspRestartDelays = []time.Duration{time.Millisecond}
	writeLSPRestartMarker(t, marker+".stall")
	writeLSPRestartMarker(t, marker+".resume")
	if err := os.WriteFile(filepath.Join(r.cfg.RepoRoot, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.activateLSPHook(rt.hook, rt, nil)
	waitForLSPRestartTest(t, func() bool { return restartTestFileExists(marker) })
	changes := []watcher.Change{{Path: "main.go", Kind: watcher.Created}}
	// Exceed both stdio pipes' capacity while the first server isn't reading.
	for i := range 2048 {
		changes = append(changes, watcher.Change{Path: fmt.Sprintf("%04d-%s.txt", i, strings.Repeat("x", 240)), Kind: watcher.Created})
	}
	r.handleLSPHookChanges(rt.hook, changes)
	waitForLSPRestartTest(t, func() bool { return restartTestFileExists(marker + ".opened") })
	if got := countLSPRestartEvents(t, r, "lsp.workspace.update.failed"); got != 1 {
		t.Fatalf("got %d failed workspace notifications, want 1", got)
	}
}
