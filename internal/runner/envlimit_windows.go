//go:build windows

package runner

import (
	"strings"
	"unicode/utf16"
)

// maxEnvEntry is the largest "NAME=value" entry, in UTF-16 code units, that the
// changed file variables are given. Windows documents 32,767 characters for a
// variable, but starts processes with far larger ones and PowerShell reads
// them, so this is a size the tests start a hook with.
const maxEnvEntry = 16 << 20

// isEnvName reports whether the environment variable name k is name. Windows
// compares names without case.
func isEnvName(k, name string) bool { return strings.EqualFold(k, name) }

// envEntryFits reports whether name=value is small enough for the environment.
func envEntryFits(name, value string) bool {
	units := len(name) + 1
	for _, r := range value {
		units += utf16.RuneLen(r)
	}
	return units <= maxEnvEntry
}
