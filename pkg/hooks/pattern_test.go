package hooks

import "testing"

func TestMatchPattern(t *testing.T) {
	for _, tc := range []struct {
		pattern, path string
		want          bool
	}{
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/b/c.go", true},
		{"*.go", "a/b.go", false},
		{"src/**/*.ts", "src/x/y.ts", true},
		{"*.{ts,tsx}", "a.tsx", true},
		{"{package.json,pnpm*.yaml}", "pnpm-lock.yaml", true},
		{"docs/**", "docs", true},
		{"docs/**", "docs/a/b.md", true},
		{"docs/**", "docsx", false},
		{"  ", "anything", false},
		{"", "", false},
	} {
		got, err := MatchPattern(tc.pattern, tc.path)
		if err != nil {
			t.Fatalf("MatchPattern(%q, %q): %v", tc.pattern, tc.path, err)
		}
		if got != tc.want {
			t.Errorf("MatchPattern(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
	if _, err := MatchPattern("[", "a"); err == nil {
		t.Error("MatchPattern accepted a malformed pattern")
	}
}

func TestMatchAnyPattern(t *testing.T) {
	ok, err := MatchAnyPattern([]string{"vendor/**", "**/*.pb.go"}, "api/x.pb.go")
	if err != nil || !ok {
		t.Fatalf("MatchAnyPattern = %v, %v; want true", ok, err)
	}
	ok, err = MatchAnyPattern(nil, "a.go")
	if err != nil || ok {
		t.Fatalf("MatchAnyPattern(nil) = %v, %v; want false", ok, err)
	}
}

func TestHookMatchesPath(t *testing.T) {
	h := Hook{Pattern: "**/*.go", Ignore: []string{"vendor/**"}}
	for path, want := range map[string]bool{
		"main.go":       true,
		"vendor/x/y.go": false,
		"README.md":     false,
		"internal/a.go": true,
	} {
		got, err := h.MatchesPath(path)
		if err != nil {
			t.Fatalf("MatchesPath(%q): %v", path, err)
		}
		if got != want {
			t.Errorf("MatchesPath(%q) = %v, want %v", path, got, want)
		}
	}
}
