package lspclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDidSaveSendsDocumentURIAndText(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()

	client := &Client{stdin: write, repoRoot: dir}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.DidSave(ctx, "main.go"); err != nil {
		t.Fatalf("did save: %v", err)
	}
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}

	body, err := readMessage(bufio.NewReader(read))
	if err != nil {
		t.Fatalf("read message: %v", err)
	}
	var got struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Text string `json:"text"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode message: %v", err)
	}
	if got.JSONRPC != "2.0" || got.Method != "textDocument/didSave" {
		t.Fatalf("unexpected notification: %#v", got)
	}
	if got.Params.TextDocument.URI != FileURI(filepath.Join(dir, "main.go")) {
		t.Fatalf("unexpected uri %q", got.Params.TextDocument.URI)
	}
	if got.Params.Text != "package main\n" {
		t.Fatalf("unexpected text %q", got.Params.Text)
	}
}

func TestDidChangeWatchedFilesSendsWorkspaceNotification(t *testing.T) {
	dir := t.TempDir()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()

	client := &Client{stdin: write, repoRoot: dir}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.DidChangeWatchedFiles(ctx, []FileChange{
		{URI: FileURI(filepath.Join(dir, "go.mod")), Type: FileChanged},
		{URI: FileURI(filepath.Join(dir, "old.go")), Type: FileDeleted},
	}); err != nil {
		t.Fatalf("did change watched files: %v", err)
	}
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}

	body, err := readMessage(bufio.NewReader(read))
	if err != nil {
		t.Fatalf("read message: %v", err)
	}
	var got struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  struct {
			Changes []struct {
				URI  string `json:"uri"`
				Type int    `json:"type"`
			} `json:"changes"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode message: %v", err)
	}
	if got.JSONRPC != "2.0" || got.Method != "workspace/didChangeWatchedFiles" {
		t.Fatalf("unexpected notification: %#v", got)
	}
	if len(got.Params.Changes) != 2 {
		t.Fatalf("changes = %#v, want 2 entries", got.Params.Changes)
	}
	if got.Params.Changes[0].URI != FileURI(filepath.Join(dir, "go.mod")) || got.Params.Changes[0].Type != int(FileChanged) {
		t.Fatalf("unexpected first change: %#v", got.Params.Changes[0])
	}
	if got.Params.Changes[1].URI != FileURI(filepath.Join(dir, "old.go")) || got.Params.Changes[1].Type != int(FileDeleted) {
		t.Fatalf("unexpected second change: %#v", got.Params.Changes[1])
	}
}

func TestRegisterCapabilityTracksWatchers(t *testing.T) {
	dir := t.TempDir()
	client := &Client{repoRoot: dir, watchers: map[string][]watchGlob{}}

	if client.HasWatchers() {
		t.Fatal("expected no watchers before registration")
	}
	regParams := fmt.Appendf(nil, `{"registrations":[{"id":"watch-1","method":"workspace/didChangeWatchedFiles","registerOptions":{"watchers":[{"globPattern":"**/*.go"},{"globPattern":{"baseUri":%q,"pattern":"**/*.{mod,sum}"}}]}}]}`, FileURI(dir))
	client.applyRegistrations(regParams)

	if !client.HasWatchers() {
		t.Fatal("expected watchers after registration")
	}
	for _, rel := range []string{"proxy/http.go", "go.mod", "cli/go.sum"} {
		if !client.WatchesPath(rel) {
			t.Fatalf("expected %q to be watched", rel)
		}
	}
	if client.WatchesPath("README.md") {
		t.Fatal("did not expect README.md to be watched")
	}

	client.applyUnregistrations([]byte(`{"unregisterations":[{"id":"watch-1"}]}`))
	if client.HasWatchers() {
		t.Fatal("expected watchers cleared after unregistration")
	}
}

func TestServerRequestReceivesResponse(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()
	client := &Client{stdin: write, watchers: map[string][]watchGlob{}}

	client.handleServerRequest(7, "workspace/configuration", []byte(`{"items":[{"section":"gopls"},{"section":"other"}]}`))

	reader := bufio.NewReader(read)
	body, err := readMessage(reader)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var got struct {
		JSONRPC string            `json:"jsonrpc"`
		ID      int               `json:"id"`
		Result  []json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.JSONRPC != "2.0" || got.ID != 7 {
		t.Fatalf("unexpected response envelope: %#v", got)
	}
	if len(got.Result) != 2 {
		t.Fatalf("result = %#v, want 2 null entries", got.Result)
	}
}

func TestDocumentVersionsIncrementPerURI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.go")
	if err := os.WriteFile(path, []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()

	client := &Client{stdin: write, repoRoot: dir, language: "go"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.DidOpen(ctx, "main.go"); err != nil {
		t.Fatalf("did open: %v", err)
	}
	if err := os.WriteFile(path, []byte("package main\nfunc main() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := client.DidChange(ctx, "main.go"); err != nil {
		t.Fatalf("did change: %v", err)
	}
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}

	reader := bufio.NewReader(read)
	first := decodeTestNotification(t, reader)
	second := decodeTestNotification(t, reader)
	if first.Method != "textDocument/didOpen" || first.Params.TextDocument.Version != 1 {
		t.Fatalf("unexpected first notification: %#v", first)
	}
	if second.Method != "textDocument/didChange" || second.Params.TextDocument.Version != 2 {
		t.Fatalf("unexpected second notification: %#v", second)
	}
}

func TestStderrRetainsOnlyTail(t *testing.T) {
	input := strings.Repeat("older output\n", 2000) + "last line\n"
	client := &Client{}
	_, _ = io.WriteString(&client.stderr, input[:len(input)-10])
	_, _ = io.WriteString(&client.stderr, input[len(input)-10:])
	if got := client.Stderr(); got != input[len(input)-4096:] {
		t.Fatalf("stderr tail length = %d, want last 4096 bytes", len(got))
	}
}

type testNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  struct {
		TextDocument struct {
			URI     string `json:"uri"`
			Version int    `json:"version"`
		} `json:"textDocument"`
		Text string `json:"text"`
	} `json:"params"`
}

func decodeTestNotification(t *testing.T, reader *bufio.Reader) testNotification {
	t.Helper()
	body, err := readMessage(reader)
	if err != nil {
		if errors.Is(err, io.EOF) {
			t.Fatal("expected notification, got EOF")
		}
		t.Fatalf("read message: %v", err)
	}
	var got testNotification
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode message: %v", err)
	}
	return got
}
