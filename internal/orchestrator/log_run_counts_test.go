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

// Decision 29 through the three callers that used to return before the read-back when the
// run log was never opened: the counts and the exit code equal those of a run with a good log.
func TestRunCountsThroughTheCallersWithoutAnOpenedLog(t *testing.T) {
	type step func(l *logging.Logger)
	cases := []struct {
		name     string
		log      step
		run      func(o *Orchestrator, stats *BackupStats)
		wantExit int
		wantErr  int
		wantWarn int
		wantNot  int
	}{
		{"success path, only a failed notification", func(l *logging.Logger) { l.NotifyError("Telegram: failed") },
			func(o *Orchestrator, s *BackupStats) { o.finalizeSuccessIssueStats(s) }, types.ExitGenericError.Int(), 0, 0, 1},
		{"success path, a warning", func(l *logging.Logger) { l.Warning("w") },
			func(o *Orchestrator, s *BackupStats) { o.finalizeSuccessIssueStats(s) }, types.ExitGenericError.Int(), 0, 1, 0},
		{"success path, an error", func(l *logging.Logger) { l.Error("e") },
			func(o *Orchestrator, s *BackupStats) { o.finalizeSuccessIssueStats(s) }, types.ExitBackupError.Int(), 1, 0, 0},
		{"dry run, a warning", func(l *logging.Logger) { l.Warning("w") },
			func(o *Orchestrator, s *BackupStats) { o.finalizeDryRunIssueStats(s) }, types.ExitGenericError.Int(), 0, 1, 0},
		{"dry run, an error", func(l *logging.Logger) { l.Error("e") },
			func(o *Orchestrator, s *BackupStats) { o.finalizeDryRunIssueStats(s) }, types.ExitBackupError.Int(), 1, 0, 0},
		{"failed run, a warning and an error", func(l *logging.Logger) { l.Warning("w"); l.Error("e") },
			func(o *Orchestrator, s *BackupStats) { o.parseFailedBackupLogCounts(s) }, types.ExitSuccess.Int(), 1, 1, 0},
	}
	for _, tc := range cases {
		for _, opened := range []bool{false, true} {
			name := tc.name + " / no log"
			if opened {
				name = tc.name + " / good log"
			}
			t.Run(name, func(t *testing.T) {
				l := countsLogger(t)
				stats := &BackupStats{ExitCode: types.ExitSuccess.Int()}
				if opened {
					path := filepath.Join(t.TempDir(), "run.log")
					if err := l.OpenLogFile(path); err != nil {
						t.Fatal(err)
					}
					defer func() { _ = l.CloseLogFile() }()
					stats.LogFilePath = path
				}
				tc.log(l)
				tc.run(&Orchestrator{logger: l}, stats)
				if stats.ErrorCount != tc.wantErr || stats.WarningCount != tc.wantWarn || stats.NotifyCount != tc.wantNot || stats.ExitCode != tc.wantExit {
					t.Fatalf("err=%d warn=%d notify=%d exit=%d, want %d %d %d %d", stats.ErrorCount, stats.WarningCount, stats.NotifyCount, stats.ExitCode,
						tc.wantErr, tc.wantWarn, tc.wantNot, tc.wantExit)
				}
			})
		}
	}
}
