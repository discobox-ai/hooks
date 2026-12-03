package matcher

import (
	"reflect"
	"testing"

	"github.com/discobox-ai/hooks/internal/watcher"
	"github.com/discobox-ai/hooks/pkg/hooks"
)

func TestMatchPreCommitSelectsPreCommitScriptHooks(t *testing.T) {
	defs := []hooks.Hook{
		{ID: "lint-go", Type: hooks.HookTypePreCommit, Engine: hooks.HookEngineScript, Pattern: "**/*.go", Ignore: []string{"gen/**"}},
		{ID: "always", Type: hooks.HookTypePreCommit, Engine: hooks.HookEngineScript, Phase: "review"},
		{ID: "docs", Type: hooks.HookTypePreCommit, Engine: hooks.HookEngineScript, Pattern: "docs/**"},
		{ID: "file-hook", Type: hooks.HookTypeFile, Engine: hooks.HookEngineScript, Pattern: "**/*.go"},
		{ID: "session", Type: hooks.HookTypeSession, Engine: hooks.HookEngineScript},
	}
	staged := []watcher.Change{
		{Path: "b/main.go", Kind: watcher.Modified},
		{Path: "gen/api.go", Kind: watcher.Created},
		{Path: "vendor/x.go", Kind: watcher.Deleted},
		{Path: "a/old.go", Kind: watcher.Deleted},
		{Path: "", Kind: watcher.Modified},
		{Path: "../outside.go", Kind: watcher.Modified},
	}
	res, err := MatchPreCommit(defs, staged, []string{"vendor/**"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]watcher.Change{}
	var order []string
	for _, m := range res.Matches {
		order = append(order, m.HookID)
		got[m.HookID] = m.Changes
	}
	if want := []string{"lint-go", "always"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("matched hooks = %v, want %v", order, want)
	}
	if want := []watcher.Change{{Path: "a/old.go", Kind: watcher.Deleted}, {Path: "b/main.go", Kind: watcher.Modified}}; !reflect.DeepEqual(got["lint-go"], want) {
		t.Fatalf("lint-go changes = %v, want %v", got["lint-go"], want)
	}
	if want := []watcher.Change{{Path: "a/old.go", Kind: watcher.Deleted}, {Path: "b/main.go", Kind: watcher.Modified}, {Path: "gen/api.go", Kind: watcher.Created}}; !reflect.DeepEqual(got["always"], want) {
		t.Fatalf("always changes = %v, want %v", got["always"], want)
	}
	if len(res.Unmatched) != 1 || res.Unmatched[0].ID != "docs" {
		t.Fatalf("unmatched = %v, want [docs]", res.Unmatched)
	}
}

func TestMatchPreCommitRunsUnpatternedHookWithNothingStaged(t *testing.T) {
	defs := []hooks.Hook{{ID: "always", Type: hooks.HookTypePreCommit, Engine: hooks.HookEngineScript}}
	res, err := MatchPreCommit(defs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 1 || len(res.Matches[0].Changes) != 0 {
		t.Fatalf("matches = %+v, want one hook with no files", res.Matches)
	}
}
