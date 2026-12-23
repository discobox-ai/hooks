package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/hooks/pkg/hooks"
)

// printList prints the list files and what the environment holds of the list.
const (
	printListSh = `#!/bin/sh
echo "text:$(tr '\n' '|' < "$DISCOBOX_CHANGED_FILES_FILE")"
echo "json:$(cat "$DISCOBOX_CHANGED_FILES_JSON_FILE")"
echo "vars:${DISCOBOX_CHANGED_FILES+set},${DISCOBOX_CHANGED_FILES_JSON+set},$DISCOBOX_CHANGED_FILES_OMITTED"
echo "path:$DISCOBOX_CHANGED_FILES_FILE"
`
	printListPs1 = `Write-Output ("text:" + ([IO.File]::ReadAllText($env:DISCOBOX_CHANGED_FILES_FILE) -replace "` + "`n" + `", "|"))
Write-Output ("json:" + [IO.File]::ReadAllText($env:DISCOBOX_CHANGED_FILES_JSON_FILE))
$v = if ($null -ne $env:DISCOBOX_CHANGED_FILES) { "set" }
$j = if ($null -ne $env:DISCOBOX_CHANGED_FILES_JSON) { "set" }
Write-Output "vars:$v,$j,$env:DISCOBOX_CHANGED_FILES_OMITTED"
Write-Output "path:$env:DISCOBOX_CHANGED_FILES_FILE"
`
)

// tooManyFiles returns a changed file list that does not fit in the environment.
func tooManyFiles() []string {
	return []string{strings.Repeat("a", maxEnvEntry), "b.go"}
}

func outputLine(t *testing.T, output, prefix string) string {
	t.Helper()
	for line := range strings.SplitSeq(output, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), prefix); ok {
			return rest
		}
	}
	t.Fatalf("output has no %q line: %.500q", prefix, output)
	return ""
}

func runPrintList(t *testing.T, changed []string, environ ...string) (Result, string) {
	t.Helper()
	repo := t.TempDir()
	tempDir := filepath.Join(t.TempDir(), "tmp")
	res := Run(context.Background(), Request{
		Hook:               HookDefinition{ID: "h1", Type: "file", Command: writePlatformScript(t, repo, "hook", printListSh, printListPs1)},
		RepoRoot:           repo,
		ChangedFiles:       changed,
		TempDir:            tempDir,
		Environ:            append(os.Environ(), environ...),
		OutputSummaryBytes: -1,
	})
	if !res.Success {
		t.Fatalf("Run: exit=%d err=%v output=%.500q", res.ExitCode, res.Err, res.Output)
	}
	listPath := outputLine(t, res.Output, "path:")
	if !strings.HasPrefix(listPath, tempDir) {
		t.Fatalf("list file %q is not under %q", listPath, tempDir)
	}
	if _, err := os.Stat(filepath.Dir(listPath)); !os.IsNotExist(err) {
		t.Fatalf("run directory was not deleted: %v", err)
	}
	return res, res.Output
}

func TestRunWritesChangedFileLists(t *testing.T) {
	for name, tc := range map[string]struct {
		changed    []string
		text, json string
	}{
		"none": {nil, "", "[]"},
		"two":  {[]string{"a.go", "dir/b.go"}, "a.go|dir/b.go|", `["a.go","dir/b.go"]`},
	} {
		t.Run(name, func(t *testing.T) {
			res, out := runPrintList(t, tc.changed, "DISCOBOX_CHANGED_FILES_OMITTED=1")
			if got := outputLine(t, out, "text:"); got != tc.text {
				t.Fatalf("text file = %q, want %q", got, tc.text)
			}
			if got := outputLine(t, out, "json:"); got != tc.json {
				t.Fatalf("json file = %q, want %q", got, tc.json)
			}
			if res.ChangedFilesOmitted {
				t.Fatal("ChangedFilesOmitted = true for a small list")
			}
		})
	}
}

func TestRunLeavesOversizedListOutOfEnvironment(t *testing.T) {
	changed := tooManyFiles()
	res, out := runPrintList(t, changed, "DISCOBOX_CHANGED_FILES=inherited", "DISCOBOX_CHANGED_FILES_JSON=inherited")
	if !res.ChangedFilesOmitted {
		t.Fatal("ChangedFilesOmitted = false")
	}
	if got := outputLine(t, out, "vars:"); got != ",,1" {
		t.Fatalf("vars = %q, want both unset and the marker set", got)
	}
	if got := outputLine(t, out, "text:"); got != changed[0]+"|b.go|" {
		t.Fatalf("text file has %d bytes, want the whole list", len(got))
	}
	notice := outputLine(t, out, "discobox-hooks: ")
	for _, want := range []string{"2 changed files", "DISCOBOX_CHANGED_FILES_FILE", "DISCOBOX_CHANGED_FILES_JSON_FILE"} {
		if !strings.Contains(notice, want) {
			t.Fatalf("notice %q does not contain %q", notice, want)
		}
	}
}

// A real hook starts with each variable at the largest size it is given, and
// reads all of it.
func TestRunStartsWithChangedFilesAtTheEnvironmentLimit(t *testing.T) {
	// The JSON entry, the longer of the two, is exactly maxEnvEntry: the name,
	// "=", and one path between [" and "].
	path := strings.Repeat("a", maxEnvEntry-len("DISCOBOX_CHANGED_FILES_JSON=")-4)
	repo := t.TempDir()
	res := Run(context.Background(), Request{
		Hook: HookDefinition{ID: "h1", Type: "file", Command: writePlatformScript(t, repo, "hook", `#!/bin/sh
echo "lengths:${#DISCOBOX_CHANGED_FILES},${#DISCOBOX_CHANGED_FILES_JSON}"
`, `Write-Output "lengths:$($env:DISCOBOX_CHANGED_FILES.Length),$($env:DISCOBOX_CHANGED_FILES_JSON.Length)"
`)},
		RepoRoot:     repo,
		ChangedFiles: []string{path},
		Environ:      os.Environ(),
	})
	if !res.Success || res.ChangedFilesOmitted {
		t.Fatalf("Run: success=%t omitted=%t exit=%d err=%v", res.Success, res.ChangedFilesOmitted, res.ExitCode, res.Err)
	}
	if got, want := outputLine(t, res.Output, "lengths:"), fmt.Sprintf("%d,%d", len(path), len(path)+4); got != want {
		t.Fatalf("hook read lengths %s, want %s", got, want)
	}

	list, err := newChangedFileList([]string{path + "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !list.omitted {
		t.Fatal("a list one over the limit was not omitted")
	}
}

func TestRunRefusesPreCommitHookThatNeedsTheOmittedList(t *testing.T) {
	repo := t.TempDir()
	script := writePlatformScript(t, repo, "hook", "#!/bin/sh\necho ran\n", "Write-Output ran\n")
	req := Request{
		Hook:         HookDefinition{ID: "h1", Type: "pre-commit", Command: script},
		RepoRoot:     repo,
		ChangedFiles: tooManyFiles(),
		Environ:      os.Environ(),
	}
	res := Run(context.Background(), req)
	if res.Success || !res.StartFailed || res.ExitCode != ExitCodeStartup || res.Output != "" {
		t.Fatalf("Run = success=%t startFailed=%t exit=%d output=%q, want the hook not started", res.Success, res.StartFailed, res.ExitCode, res.Output)
	}
	for _, want := range []string{"2 staged files", "DISCOBOX_CHANGED_FILES_FILE", "DISCOBOX_CHANGED_FILES_JSON_FILE", `"changed_files: file"`} {
		if !strings.Contains(res.Err.Error(), want) {
			t.Fatalf("error %q does not contain %q", res.Err, want)
		}
	}

	req.Hook.ChangedFiles = hooks.ChangedFilesFile
	res = Run(context.Background(), req)
	if !res.Success || !res.ChangedFilesOmitted || !strings.Contains(res.Output, "ran") {
		t.Fatalf("declared hook: success=%t omitted=%t err=%v", res.Success, res.ChangedFilesOmitted, res.Err)
	}
}

func TestRunFailsWhenListFilesCannotBeWritten(t *testing.T) {
	repo := t.TempDir()
	notADir := writeScript(t, repo, "file", "")
	res := Run(context.Background(), Request{
		Hook:     HookDefinition{ID: "h1", Type: "file", Command: writePlatformScript(t, repo, "hook", "#!/bin/sh\necho ran\n", "Write-Output ran\n")},
		RepoRoot: repo,
		TempDir:  notADir,
		Environ:  os.Environ(),
	})
	if res.Success || !res.StartFailed || res.Err == nil || !strings.Contains(res.Err.Error(), "write changed file lists") || res.Output != "" {
		t.Fatalf("Run = success=%t startFailed=%t err=%v output=%q", res.Success, res.StartFailed, res.Err, res.Output)
	}
}
