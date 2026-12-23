//go:build !windows

package runner

// maxEnvEntry is the largest "NAME=value" entry, in bytes, that the changed
// file variables are given. Linux refuses to start a process with a longer one
// (MAX_ARG_STRLEN with 4 KiB pages, less the terminating NUL). macOS limits
// only the total, and uses the same size so that a hook gets the same
// environment on both. TestRunStartsWithChangedFilesAtTheEnvironmentLimit
// starts a hook at this size. CI does not run macOS, so the size has not been
// tried there.
const maxEnvEntry = 131071

// isEnvName reports whether the environment variable name k is name.
func isEnvName(k, name string) bool { return k == name }

// envEntryFits reports whether name=value is small enough for the environment.
func envEntryFits(name, value string) bool {
	return len(name)+1+len(value) <= maxEnvEntry
}
