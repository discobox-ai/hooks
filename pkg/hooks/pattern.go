package hooks

import (
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// MatchPattern reports whether the repository-relative path matches the hook
// glob pattern. Patterns are doublestar globs over "/"-separated paths, and a
// pattern ending in "/**" also matches the directory itself, as Discobot's
// picomatch patterns do. An empty pattern matches nothing.
func MatchPattern(pattern, path string) (bool, error) {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	if pattern == "" {
		return false, nil
	}
	path = filepath.ToSlash(path)
	ok, err := doublestar.Match(pattern, path)
	if err != nil || ok {
		return ok, err
	}
	if dir, ok := strings.CutSuffix(pattern, "/**"); ok {
		return doublestar.Match(dir, path)
	}
	return false, nil
}

// MatchAnyPattern reports whether path matches any of patterns, as
// MatchPattern does: the form of the global ignore list and of a hook's
// ignore list.
func MatchAnyPattern(patterns []string, path string) (bool, error) {
	for _, pattern := range patterns {
		ok, err := MatchPattern(pattern, path)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// MatchesPath reports whether the repository-relative path triggers h: it
// matches h's pattern and none of h's ignore patterns. Global ignores and
// Git-ignore rules are the caller's; h's type and engine are not consulted.
func (h Hook) MatchesPath(path string) (bool, error) {
	ok, err := MatchPattern(h.Pattern, path)
	if err != nil || !ok {
		return false, err
	}
	ignored, err := MatchAnyPattern(h.Ignore, path)
	if err != nil {
		return false, err
	}
	return !ignored, nil
}
