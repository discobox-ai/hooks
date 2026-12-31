package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	envChangedFiles         = "DISCOBOX_CHANGED_FILES"
	envChangedFilesJSON     = "DISCOBOX_CHANGED_FILES_JSON"
	envChangedFilesFile     = "DISCOBOX_CHANGED_FILES_FILE"
	envChangedFilesJSONFile = "DISCOBOX_CHANGED_FILES_JSON_FILE"
	envChangedFilesOmitted  = "DISCOBOX_CHANGED_FILES_OMITTED"
)

// changedFileList is one run's changed files in each form a hook gets them.
type changedFileList struct {
	display string
	json    string
	// file and jsonFile are the paths of the run's list files. They are empty
	// for a process that is not started for a particular list.
	file     string
	jsonFile string
	// omitted reports that the list is too large for the environment, so
	// display and json are left out of it.
	omitted bool
}

func newChangedFileList(files []string) (changedFileList, error) {
	if files == nil {
		files = []string{}
	}
	payload, err := json.Marshal(files)
	if err != nil {
		return changedFileList{}, fmt.Errorf("marshal changed files json: %w", err)
	}
	list := changedFileList{display: strings.Join(files, "\n"), json: string(payload)}
	list.omitted = !envEntryFits(envChangedFiles, list.display) || !envEntryFits(envChangedFilesJSON, list.json)
	return list, nil
}

// write puts the list in two files in a new directory under tempDir that only
// the current user can read, and returns the function that deletes it. An empty
// tempDir means the system's temporary directory.
func (l *changedFileList) write(tempDir string, files []string) (func(), error) {
	if tempDir == "" {
		tempDir = os.TempDir()
	}
	tempDir, err := filepath.Abs(tempDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(tempDir, "run-*")
	if err != nil {
		return nil, err
	}
	remove := func() { _ = os.RemoveAll(dir) }

	var lines strings.Builder
	for _, file := range files {
		lines.WriteString(file)
		lines.WriteByte('\n')
	}
	l.file = filepath.Join(dir, "changed-files")
	l.jsonFile = filepath.Join(dir, "changed-files.json")
	if err := os.WriteFile(l.file, []byte(lines.String()), 0o600); err != nil {
		remove()
		return nil, err
	}
	if err := os.WriteFile(l.jsonFile, []byte(l.json), 0o600); err != nil {
		remove()
		return nil, err
	}
	return remove, nil
}
