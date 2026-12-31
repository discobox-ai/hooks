package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/hooks/internal/models"
	"github.com/discobox-ai/hooks/pkg/hooks"
)

func TestListStatusReportsAPassThatLeftOutItsChangedFiles(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "hooks.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.RefreshDefinitions(ctx, []hooks.Hook{{ID: "lint", Type: hooks.HookTypeFile, ChangedFiles: hooks.ChangedFilesFile}}); err != nil {
		t.Fatal(err)
	}
	status := func() StatusRow {
		t.Helper()
		rows, err := st.ListStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Hook.ChangedFiles != hooks.ChangedFilesFile {
			t.Fatalf("rows = %+v", rows)
		}
		return rows[0]
	}
	finish := func(result models.RunResult) {
		t.Helper()
		run, err := st.MarkRunningWithChangeIDs(ctx, "lint", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.FinishRun(ctx, run.ID, result); err != nil {
			t.Fatal(err)
		}
	}

	finish(models.RunResult{Status: hooks.StatusSuccess, ChangedFilesOmitted: true})
	if !status().LastRunOmittedChangedFiles {
		t.Fatal("a pass that left out its list is not reported")
	}
	finish(models.RunResult{Status: hooks.StatusFailure, ExitCode: 1, ChangedFilesOmitted: true})
	if status().LastRunOmittedChangedFiles {
		t.Fatal("a failed run is reported as an unchecked pass")
	}
	finish(models.RunResult{Status: hooks.StatusSuccess})
	if status().LastRunOmittedChangedFiles {
		t.Fatal("a pass that had its list is reported")
	}
}
