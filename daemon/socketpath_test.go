package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckSocketPath(t *testing.T) {
	limit := SocketPathLimit()
	if err := CheckSocketPath(strings.Repeat("x", limit)); err != nil {
		t.Fatalf("a %d-byte path at the limit: %v", limit, err)
	}
	err := CheckSocketPath(strings.Repeat("x", limit+1))
	var tooLong *SocketPathTooLongError
	if !errors.As(err, &tooLong) || tooLong.Limit != limit {
		t.Fatalf("a path over the limit: err = %v", err)
	}
}

// A daemon given a socket path it can never bind fails before it creates or
// resets anything, with an error that names the path and the limit.
func TestRunRejectsOverlongSocketPath(t *testing.T) {
	dir := t.TempDir()
	socketDir := filepath.Join(dir, strings.Repeat("s", SocketPathLimit()))
	tempDir := filepath.Join(socketDir, "tmp")
	err := Run(context.Background(), Config{
		SessionID:  "s",
		RepoRoot:   dir,
		DBPath:     filepath.Join(dir, "hooks.db"),
		SocketPath: filepath.Join(socketDir, "daemon.sock"),
		TempDir:    tempDir,
	})
	var tooLong *SocketPathTooLongError
	if !errors.As(err, &tooLong) {
		t.Fatalf("Run: err = %v, want a SocketPathTooLongError", err)
	}
	if _, statErr := os.Stat(socketDir); !os.IsNotExist(statErr) {
		t.Fatalf("socket directory was created: %v", statErr)
	}
}
