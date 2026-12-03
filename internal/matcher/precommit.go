package matcher

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/discobox-ai/hooks/internal/watcher"
	"github.com/discobox-ai/hooks/pkg/hooks"
)

// PreCommitResult is the selection of pre-commit hooks for one commit.
type PreCommitResult struct {
	// Matches holds the hooks that run, in input order, each with the staged
	// files it receives.
	Matches []MatchedHook `json:"matches"`
	// Unmatched holds pre-commit script hooks whose pattern matched no staged
	// path, in input order.
	Unmatched []hooks.Hook `json:"unmatched,omitempty"`
}

// MatchPreCommit selects the pre-commit script hooks that run for a commit.
// staged holds the commit's staged paths, repository-relative. Git-ignore rules
// are not applied: a staged path is committed whatever .gitignore says.
//
// A hook with a pattern runs when a staged path, after global and hook
// ignores, matches it, and receives those paths. A hook without a pattern
// always runs and receives every staged path that is not globally ignored.
// Phases do not apply: the commit is the trigger.
func MatchPreCommit(hookDefs []hooks.Hook, staged []watcher.Change, globalIgnore []string) (*PreCommitResult, error) {
	kept := make([]watcher.Change, 0, len(staged))
	for _, ch := range staged {
		p := filepath.ToSlash(strings.TrimSpace(ch.Path))
		if p == "" {
			continue
		}
		p = path.Clean(p)
		if p == "." || p == ".." || strings.HasPrefix(p, "../") || path.IsAbs(p) {
			continue
		}
		ignored, err := matchAny(globalIgnore, p)
		if err != nil {
			return nil, fmt.Errorf("global ignore: %w", err)
		}
		if ignored {
			continue
		}
		kept = append(kept, watcher.Change{Path: p, Kind: ch.Kind})
	}
	sortChanges(kept)

	result := &PreCommitResult{}
	for _, hook := range hookDefs {
		if hook.Type != hooks.HookTypePreCommit || !hook.IsScript() {
			continue
		}
		if strings.TrimSpace(hook.Pattern) == "" {
			result.Matches = append(result.Matches, MatchedHook{Hook: hook, HookID: hook.ID, Changes: append([]watcher.Change{}, kept...)})
			continue
		}
		matched := make([]watcher.Change, 0)
		for _, ch := range kept {
			ok, err := matchPattern(hook.Pattern, ch.Path)
			if err != nil {
				return nil, fmt.Errorf("hook %s pattern %q: %w", hook.ID, hook.Pattern, err)
			}
			if !ok {
				continue
			}
			ignored, err := matchAny(hook.Ignore, ch.Path)
			if err != nil {
				return nil, fmt.Errorf("hook %s ignore: %w", hook.ID, err)
			}
			if !ignored {
				matched = append(matched, ch)
			}
		}
		if len(matched) == 0 {
			result.Unmatched = append(result.Unmatched, hook)
			continue
		}
		result.Matches = append(result.Matches, MatchedHook{Hook: hook, HookID: hook.ID, Changes: matched})
	}
	return result, nil
}
