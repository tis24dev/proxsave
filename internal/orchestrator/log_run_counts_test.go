package orchestrator

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

func countsLogger(t *testing.T) *logging.Logger {
	t.Helper()
	l := logging.New(types.LogLevelInfo, false)
	l.SetOutput(&bytes.Buffer{})
	return l
}

// Decision 29: a run log that is missing, was never opened, or is not the file of this
// run must not read as a clean run; the logger's own counters decide.
func TestRunCountsFromLoggerWhenLogNeverOpened(t *testing.T) {
	l := countsLogger(t)
	l.Warning("something odd")
	l.Error("something broke")
	o := &Orchestrator{logger: l}
	stats := &BackupStats{ExitCode: types.ExitSuccess.Int()}
	o.refreshLogIssuesFromFile(stats, true)
	applyIssueExitCode(stats)
	if stats.ErrorCount != 1 || stats.WarningCount != 1 {
		t.Fatalf("errors=%d warnings=%d, want 1 and 1", stats.ErrorCount, stats.WarningCount)
	}
	if stats.ExitCode != types.ExitBackupError.Int() {
		t.Fatalf("exit = %d", stats.ExitCode)
	}
	if len(stats.LogCategories) != 2 {
		t.Fatalf("categories = %+v", stats.LogCategories)
	}
}

func TestRunCountsFromLoggerWhenOpenFailedAndAStaleFileExists(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "run.log")
	if err := os.WriteFile(stale, []byte("[2026-01-01 00:00:00] ERROR    old run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := countsLogger(t)
	if err := l.OpenLogFile(filepath.Join(dir, "missing-dir", "x.log")); err == nil {
		t.Fatal("open unexpectedly worked")
	}
	l.Warning("this run")
	o := &Orchestrator{logger: l}
	stats := &BackupStats{LogFilePath: stale}
	o.refreshLogIssuesFromFile(stats, false)
	if stats.ErrorCount != 0 || stats.WarningCount != 1 {
		t.Fatalf("errors=%d warnings=%d, want 0 and 1 (the stale file is not this run)", stats.ErrorCount, stats.WarningCount)
	}
}

func TestRunCountsFromLoggerWhenLogFileIsGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")
	l := countsLogger(t)
	if err := l.OpenLogFile(path); err != nil {
		t.Fatal(err)
	}
	l.Warning("kept in memory")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	o := &Orchestrator{logger: l}
	stats := &BackupStats{LogFilePath: path}
	o.refreshLogIssuesFromFile(stats, false)
	if stats.WarningCount != 1 {
		t.Fatalf("warnings = %d, want 1", stats.WarningCount)
	}
}

func TestRunCountsFromLoggerWhenNameBecomesASymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "run.log")
	l := countsLogger(t)
	if err := l.OpenLogFile(path); err != nil {
		t.Fatal(err)
	}
	l.Warning("real warning")
	other := filepath.Join(dir, "other.log")
	if err := os.WriteFile(other, []byte("[2026-01-01 00:00:00] INFO     clean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	o := &Orchestrator{logger: l}
	stats := &BackupStats{LogFilePath: path}
	o.refreshLogIssuesFromFile(stats, false)
	if stats.WarningCount != 1 {
		t.Fatalf("warnings = %d, want 1 from the logger", stats.WarningCount)
	}
}

func TestRunCountsFromLoggerWhenNameBecomesAnotherFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")
	l := countsLogger(t)
	if err := l.OpenLogFile(path); err != nil {
		t.Fatal(err)
	}
	l.Warning("real warning")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[2026-01-01 00:00:00] INFO     clean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := &Orchestrator{logger: l}
	stats := &BackupStats{LogFilePath: path}
	o.refreshLogIssuesFromFile(stats, false)
	if stats.WarningCount != 1 {
		t.Fatalf("warnings = %d, want 1 from the logger", stats.WarningCount)
	}
}

// With a good log file nothing changes: the file counts decide.
func TestRunCountsUnchangedWithAGoodLogFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")
	l := countsLogger(t)
	if err := l.OpenLogFile(path); err != nil {
		t.Fatal(err)
	}
	l.Warning("w1")
	l.Error("e1")
	l.Info("fine")
	o := &Orchestrator{logger: l}
	stats := &BackupStats{LogFilePath: path}
	o.refreshLogIssuesFromFile(stats, true)
	if stats.ErrorCount != 1 || stats.WarningCount != 1 || len(stats.LogCategories) != 2 {
		t.Fatalf("errors=%d warnings=%d categories=%+v", stats.ErrorCount, stats.WarningCount, stats.LogCategories)
	}
	// The log is closed by the time the success path re-parses it.
	_ = l.CloseLogFile()
	o.refreshLogIssuesFromFile(stats, false)
	if stats.ErrorCount != 1 || stats.WarningCount != 1 {
		t.Fatalf("after close: errors=%d warnings=%d", stats.ErrorCount, stats.WarningCount)
	}
}
