package daemon

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/hooks/internal/manager"
	"github.com/discobox-ai/hooks/internal/store"
	hooks "github.com/discobox-ai/hooks/pkg/hooks"
	"github.com/discobox-ai/hooks/pkg/parser"
)

// A stdio server that exits right after initializing the first time it runs
// (the marker file is absent), and stays up on every later start.
func TestLSPCrashOnceServer(_ *testing.T) {
	marker := os.Getenv("HOOKS_TEST_LSP_CRASH_MARKER")
	if marker == "" {
		return
	}
	_, statErr := os.Stat(marker)
	crash := os.IsNotExist(statErr)
	reader := bufio.NewReader(os.Stdin)
	for {
		var size int
		if _, err := fmt.Fscanf(reader, "Content-Length: %d\r\n", &size); err != nil {
			os.Exit(0)
		}
		if _, err := reader.ReadString('\n'); err != nil {
			os.Exit(1)
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(reader, body); err != nil {
			os.Exit(1)
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(body, &msg); err != nil {
			os.Exit(1)
		}
		switch {
		case msg.Method == "exit":
			os.Exit(0)
		case msg.Method == "initialized" && crash:
			_ = os.WriteFile(marker, nil, 0o644)
			os.Exit(3)
		case len(msg.ID) > 0:
			if msg.Method == "initialize" && !crash {
				for {
					if _, err := os.Stat(marker + ".resume"); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			reply := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"capabilities":{}}}`, msg.ID)
			fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(reply), reply)
		}
	}
}

func TestLSPServerThatExitsIsRestarted(t *testing.T) {
	ctx := t.Context()
	repo := t.TempDir()
	st, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	serverName := "server"
	if runtime.GOOS == "windows" {
		serverName = "server.ps1"
	}
	hook := hooks.Hook{ID: "lsp", Name: "LSP", Engine: hooks.HookEngineLSP, Type: hooks.HookTypeFile, Pattern: "**/*.go", RelPath: ".discobox/hooks/" + serverName, AbsPath: filepath.Join(repo, serverName), LanguageID: "go"}
	marker := filepath.Join(t.TempDir(), "crashed")
	script := "#!/bin/sh\nHOOKS_TEST_LSP_CRASH_MARKER='" + strings.ReplaceAll(marker, "'", "'\\''") + "' exec '" + strings.ReplaceAll(exe, "'", "'\\''") + "' -test.run '^TestLSPCrashOnceServer$'\n"
	if runtime.GOOS == "windows" {
		script = "$env:HOOKS_TEST_LSP_CRASH_MARKER = '" + strings.ReplaceAll(marker, "'", "''") + "'\n" +
			"$p = Start-Process -FilePath '" + strings.ReplaceAll(exe, "'", "''") + "' -ArgumentList '-test.run','^TestLSPCrashOnceServer$' -NoNewWindow -Wait -PassThru\n" +
			"exit $p.ExitCode\n"
	}
	if err := os.WriteFile(hook.AbsPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshDefinitions(ctx, []hooks.Hook{hook}); err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(manager.Config{SessionID: "restart-test", Store: st, Hooks: []hooks.Hook{hook}, RepoRoot: repo})
	if err != nil {
		t.Fatal(err)
	}
	rt := &lspRuntime{hook: hook, open: map[string]struct{}{}}
	r := &runtimeState{ctx: ctx, cfg: Config{RepoRoot: repo}, store: st, manager: mgr, discovery: &parser.Discovery{Hooks: []hooks.Hook{hook}}, lspClients: map[string]*lspRuntime{hook.ID: rt}}
	defer r.closeLSPClients()

	r.activateLSPHook(hook, rt, nil)

	// The first server exits right after it starts. With no further input, the
	// daemon must notice and start it again.
	started := 0
	exited, restarting, checked := false, false, false
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		events, err := st.ListEvents(ctx, store.EventQuery{HookID: hook.ID, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		started = 0
		for _, event := range events {
			switch event.Type {
			case "lsp.started":
				started++
			case "lsp.exited":
				exited = true
			case "lsp.restarting":
				restarting = true
			}
		}
		if exited && restarting && !checked {
			snapshot, err := r.waitSnapshot(ctx)
			if err != nil || snapshot.Settled || !snapshot.PendingLSP {
				t.Fatalf("restarting LSP must remain pending: %+v, %v", snapshot, err)
			}
			if err := os.WriteFile(marker+".resume", nil, 0o644); err != nil {
				t.Fatal(err)
			}
			checked = true
		}
		if started >= 2 && checked {
			snapshot, err := r.waitSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.Settled && len(snapshot.Hooks) == 1 && snapshot.Hooks[0].Status == hooks.StatusSuccess {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("server never crashed: %v", err)
	}
	t.Fatalf("language server exited after starting and was never restarted: %d lsp.started events, want 2", started)
}
