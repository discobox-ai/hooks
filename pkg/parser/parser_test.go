package parser

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	hooks "github.com/discobox-ai/hooks/pkg/hooks"
	"github.com/discobox-ai/x/frontmatter"
)

// The id is frontmatter's to derive, but it is this package's to depend on:
// status and run history reference hook IDs, so a change to normalization
// upstream is a data migration here. This is the contract test that catches
// one.
func TestNormalizeID(t *testing.T) {
	tests := map[string]string{
		"go-check.sh":         "go-check",
		"01 Review Go.md":     "review-go",
		"90-review-lint.sh":   "review-lint",
		"001_review_lint.sh":  "review-lint",
		"v2-review-lint.sh":   "v2-review-lint",
		"terraform.plan.bash": "terraform-plan",
		"!!!.sh":              "",
		"lint.ps1":            "lint",
		"20-Go Check.PS1":     "go-check",
		"open.cmd":            "open",
		"open.BAT":            "open",
		"desktop.yaml":        "desktop",
		"vscode.yml":          "vscode",
	}
	for in, want := range tests {
		if got := frontmatter.NormalizeID(in); got != want {
			t.Fatalf("NormalizeID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseShellCommentScriptHook(t *testing.T) {
	root := t.TempDir()
	path := writeHook(t, root, "go-check.sh", `#!/usr/bin/env bash
#---
# name: Go tests
# type: file
# pattern: "**/*.go"
# exclude:
#   - vendor/**
# run-as: root
# phase: review
# extra-field: kept
#---
go test ./...
`, 0o755)

	hook, err := ParseFile(root, path)
	if err != nil {
		t.Fatalf("ParseFile returned error: %v", err)
	}
	if hook.ID != "go-check" || hook.Name != "Go tests" {
		t.Fatalf("unexpected id/name: %#v", hook)
	}
	if hook.Type != hooks.HookTypeFile || hook.Engine != hooks.HookEngineScript {
		t.Fatalf("unexpected type/engine: %#v", hook)
	}
	if hook.Pattern != "**/*.go" {
		t.Fatalf("unexpected pattern %q", hook.Pattern)
	}
	if len(hook.Ignore) != 1 || hook.Ignore[0] != "vendor/**" {
		t.Fatalf("unexpected ignore %#v", hook.Ignore)
	}
	if hook.RunAs != hooks.RunAsRoot || hook.Phase != "review" {
		t.Fatalf("aliases/fields not normalized: %#v", hook)
	}
	if !hook.HasShebang {
		t.Fatalf("script validation flags not set: %#v", hook)
	}
	// Executable mirrors the mode bit, which Windows does not carry — which is
	// why Validate only requires it off Windows. Asserting it here would be
	// asserting the filesystem, not the parser.
	if runtime.GOOS != "windows" && !hook.Executable {
		t.Fatalf("script validation flags not set: %#v", hook)
	}
	if hook.Extensions["extra_field"] != "kept" {
		t.Fatalf("unknown field not preserved: %#v", hook.Extensions)
	}
	if hook.RelPath != ".discobox/hooks/go-check.sh" || hook.AbsPath != path {
		t.Fatalf("unexpected paths rel=%q abs=%q", hook.RelPath, hook.AbsPath)
	}
}

func TestParseSlashCommentScriptHook(t *testing.T) {
	root := t.TempDir()
	path := writeHook(t, root, "lint.js", `#!/usr/bin/env node
//---
// type: session
// blocking: true
//---
console.log("lint")
`, 0o755)

	hook, err := ParseFile(root, path)
	if err != nil {
		t.Fatalf("ParseFile returned error: %v", err)
	}
	if hook.Type != hooks.HookTypeSession || !hook.Blocking {
		t.Fatalf("unexpected hook: %#v", hook)
	}
	if hook.Name != "Lint" {
		t.Fatalf("default name = %q, want Lint", hook.Name)
	}
}

func TestParseAIPromptCompatibility(t *testing.T) {
	root := t.TempDir()
	path := writeHook(t, root, "01 Review Go.md", `---
name: Go review
type: file
engine: ai
pattern: "**/*.go"
subagent: reviewer
---
Review changed Go files.
`, 0o644)

	hook, err := ParseFile(root, path)
	if err != nil {
		t.Fatalf("ParseFile returned error: %v", err)
	}
	if hook.ID != "review-go" || hook.Engine != hooks.HookEngineAI {
		t.Fatalf("unexpected hook: %#v", hook)
	}
	if hook.Prompt != "Review changed Go files." {
		t.Fatalf("prompt = %q", hook.Prompt)
	}
	if hook.Subagent != "reviewer" {
		t.Fatalf("subagent = %q", hook.Subagent)
	}
}

func TestDiscoverRulesSortingAndGlobalIgnore(t *testing.T) {
	root := t.TempDir()
	writePlatformHook(t, root, "b", "# name: B hook\n# type: session\n")
	writePlatformHook(t, root, "a", "# name: A hook\n# type: session\n")
	writePlatformHook(t, root, ".hidden", "# type: session\n")
	if err := os.Mkdir(filepath.Join(root, HooksDirName, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, HooksDirName, GlobalIgnoreName), []byte("# comment\n\nnode_modules/**\ndist/**\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	disc, err := Discover(root)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}
	if got := len(disc.Hooks); got != 2 {
		t.Fatalf("hook count = %d, want 2", got)
	}
	if disc.Hooks[0].ID != "a" || disc.Hooks[1].ID != "b" {
		t.Fatalf("hooks not sorted by name/id: %#v", disc.Hooks)
	}
	if strings.Join(disc.GlobalIgnore, ",") != "node_modules/**,dist/**" {
		t.Fatalf("unexpected global ignore: %#v", disc.GlobalIgnore)
	}
}

// Each platform reads only its own hook forms: a .ps1 file on Windows, and every
// other file elsewhere. The other platform's files are skipped, not reported as
// invalid, so a repository can keep lint.sh and lint.ps1 side by side.
func TestDiscoverReadsOnlyThePlatformsHookForms(t *testing.T) {
	root := t.TempDir()
	writeHook(t, root, "lint.sh", `#!/bin/sh
#---
# name: Lint (sh)
# type: file
# pattern: "**/*.go"
#---
:
`, 0o755)
	writeHook(t, root, "lint.ps1", `#---
# name: Lint (ps1)
# type: file
# pattern: "**/*.go"
#---
exit 0
`, 0o644)
	writeHook(t, root, "Session.PS1", `#---
# type: session
#---
exit 0
`, 0o644)
	writeHook(t, root, "review.md", `---
type: file
engine: ai
pattern: "**/*.go"
---
Review.
`, 0o644)

	for goos, want := range map[string][]string{
		"windows": {"Session.PS1", "lint.ps1"},
		"linux":   {"lint.sh", "review.md"},
		"darwin":  {"lint.sh", "review.md"},
	} {
		t.Run(goos, func(t *testing.T) {
			disc, err := discover(root, goos)
			if err != nil {
				t.Fatalf("discover returned error: %v", err)
			}
			var got []string
			for _, h := range disc.Hooks {
				got = append(got, filepath.Base(h.AbsPath))
			}
			sort.Strings(got)
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("discovered %v, want %v", got, want)
			}
		})
	}
}

// A Windows hook is a PowerShell script: it carries #--- front matter, needs no
// shebang and no executable bit, and shares its ID with the Unix file of the
// same name. Its form decides this, not the platform parsing it.
func TestParsePowerShellHook(t *testing.T) {
	root := t.TempDir()
	script := writeHook(t, root, "go-check.ps1", "#---\r\n# name: Go tests\r\n# type: file\r\n# pattern: \"**/*.go\"\r\n#---\r\ngo test ./...\r\nexit $LASTEXITCODE\r\n", 0o644)
	hook, err := ParseFile(root, script)
	if err != nil {
		t.Fatalf("ParseFile returned error: %v", err)
	}
	if hook.ID != "go-check" || hook.Name != "Go tests" || hook.Engine != hooks.HookEngineScript || hook.Pattern != "**/*.go" {
		t.Fatalf("unexpected hook: %#v", hook)
	}
	if hook.HasShebang {
		t.Fatalf("HasShebang = true for a file without one: %#v", hook)
	}

	lsp := writeHook(t, root, "gopls.ps1", `#---
# type: file
# engine: lsp
# language_id: go
# pattern: "**/*.go"
#---
gopls serve
`, 0o644)
	hook, err = ParseFile(root, lsp)
	if err != nil {
		t.Fatalf("ParseFile(lsp) returned error: %v", err)
	}
	if hook.ID != "gopls" || hook.Engine != hooks.HookEngineLSP {
		t.Fatalf("unexpected lsp hook: %#v", hook)
	}
}

func TestDiscoverAbsentHooksDirReturnsEmpty(t *testing.T) {
	disc, err := Discover(t.TempDir())
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}
	if len(disc.Hooks) != 0 {
		t.Fatalf("hooks = %#v, want empty", disc.Hooks)
	}
}

func TestValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		file    string
		content string
		mode    os.FileMode
		field   string
	}{
		{
			name: "missing front matter",
			file: "missing.sh",
			content: `#!/bin/sh
:
`,
			mode:  0o755,
			field: "front_matter",
		},
		{
			name: "missing type",
			file: "missing-type.sh",
			content: `#!/bin/sh
#---
# name: Missing Type
#---
:
`,
			mode:  0o755,
			field: "type",
		},
		{
			name: "unsupported type",
			file: "bad-type.sh",
			content: `#!/bin/sh
#---
# type: save
#---
:
`,
			mode:  0o755,
			field: "type",
		},
		{
			name: "unsupported engine",
			file: "bad-engine.sh",
			content: `#!/bin/sh
#---
# type: session
# engine: native
#---
:
`,
			mode:  0o755,
			field: "engine",
		},
		{
			name: "builtin engine without registration",
			file: "builtin.sh",
			content: `#!/bin/sh
#---
# type: session
# engine: builtin
#---
:
`,
			mode:  0o755,
			field: "engine",
		},
		{
			name: "file missing pattern",
			file: "no-pattern.sh",
			content: `#!/bin/sh
#---
# type: file
#---
:
`,
			mode:  0o755,
			field: "pattern",
		},
		{
			name: "reserved phase",
			file: "reserved-phase.sh",
			content: `#!/bin/sh
#---
# type: file
# pattern: "**/*.go"
# phase: all
#---
:
`,
			mode:  0o755,
			field: "phase",
		},
		{
			name: "bad phase",
			file: "bad-phase.sh",
			content: `#!/bin/sh
#---
# type: file
# pattern: "**/*.go"
# phase: bad/phase
#---
:
`,
			mode:  0o755,
			field: "phase",
		},
		{
			name: "script missing shebang",
			file: "no-shebang.sh",
			content: `#---
# type: session
#---
:
`,
			mode:  0o755,
			field: "shebang",
		},
	}
	if runtime.GOOS != "windows" {
		tests = append(tests, struct {
			name    string
			file    string
			content string
			mode    os.FileMode
			field   string
		}{
			name: "script not executable",
			file: "not-executable.sh",
			content: `#!/bin/sh
#---
# type: session
#---
:
`,
			mode:  0o644,
			field: "mode",
		})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := writeHook(t, root, tt.file, tt.content, tt.mode)
			_, err := ParseFile(root, path)
			if err == nil {
				t.Fatal("expected validation error")
			}
			var verr *ValidationError
			if !errors.As(err, &verr) {
				t.Fatalf("error %T = %v, want ValidationError", err, err)
			}
			if verr.Field != tt.field {
				t.Fatalf("field = %q, want %q (err %v)", verr.Field, tt.field, err)
			}
			if !strings.Contains(verr.Path, tt.file) {
				t.Fatalf("path = %q, want it to include %q", verr.Path, tt.file)
			}
		})
	}
}

// writePlatformHook writes a hook named base in the running platform's form,
// with the given #--- front matter lines: base.ps1 on Windows, an executable
// base.sh with a shebang elsewhere.
func writePlatformHook(t *testing.T, root, base, frontMatter string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return writeHook(t, root, base+".ps1", "#---\n"+frontMatter+"#---\nexit 0\n", 0o644)
	}
	return writeHook(t, root, base+".sh", "#!/bin/sh\n#---\n"+frontMatter+"#---\n:\n", 0o755)
}

func writeHook(t *testing.T, root, name, content string, mode os.FileMode) string {
	t.Helper()
	dir := filepath.Join(root, HooksDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseChangedFilesDeclaration(t *testing.T) {
	root := t.TempDir()
	file := func(value string) string {
		return "#!/bin/sh\n#---\n# type: pre-commit\n# changed_files: " + value + "\n#---\n"
	}
	hook, err := ParseFile(root, writeHook(t, root, "lint.sh", file("file"), 0o755))
	if err != nil {
		t.Fatal(err)
	}
	if hook.ChangedFiles != hooks.ChangedFilesFile || hook.Extensions != nil {
		t.Fatalf("ChangedFiles = %q, extensions = %v", hook.ChangedFiles, hook.Extensions)
	}
	if _, err := ParseFile(root, writeHook(t, root, "bad.sh", file("env"), 0o755)); err == nil || !strings.Contains(err.Error(), "changed_files") {
		t.Fatalf("ParseFile with an unknown value: err = %v", err)
	}
}
