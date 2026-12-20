package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

const unsafeStopText = "unsafe paths in the backup, nothing restored"

func analyzeForTest(t *testing.T, entries []rpEntry) (error, string) {
	t.Helper()
	rpUseRealFS(t)
	logger, buf := rpLogger()
	archive := rpWriteTar(t, entries)
	_, _, err := AnalyzeRestoreArchive(archive, logger)
	return err, buf.String()
}

func infoLines(out string) []string {
	var got []string
	for _, l := range rpLines(out) {
		if strings.Contains(l, "INFO") {
			got = append(got, l)
		}
	}
	return got
}

func TestAnalyzeRestoreArchive_DotDotNameStopsBeforeAnyWrite(t *testing.T) {
	err, out := analyzeForTest(t, []rpEntry{
		rpDir("./etc/corosync/"),
		rpFile("./etc/corosync/../../var/x", "x"),
	})
	if !errors.Is(err, errUnsafeRestoreArchive) {
		t.Fatalf("err=%v; want errUnsafeRestoreArchive", err)
	}
	if err.Error() != unsafeStopText {
		t.Fatalf("text=%q; want %q", err.Error(), unsafeStopText)
	}
	if !strings.Contains(out, `  ./etc/corosync/../../var/x: ".." in the path`) {
		t.Fatalf("missing the .. line in:\n%s", out)
	}
	if strings.Contains(out, "Detected") {
		t.Fatalf("analysis went on after the stop:\n%s", out)
	}
}

func TestAnalyzeRestoreArchive_InsideSymlinkStops(t *testing.T) {
	for name, entries := range map[string][]rpEntry{
		"link first": {
			rpDir("./etc/ssh/"),
			rpSym("./etc/ssh/link", "/etc/cron.d"),
			rpFile("./etc/ssh/link/marker", "x"),
		},
		"child first": {
			rpDir("./etc/ssh/"),
			rpFile("./etc/ssh/link/marker", "x"),
			rpSym("./etc/ssh/link", "/etc/cron.d"),
		},
		"directory named like the link": {
			rpDir("./etc/ssh/"),
			rpSym("./etc/ssh/link", "/etc/cron.d"),
			rpDir("./etc/ssh/link/"),
		},
		"hardlink through the link": {
			rpDir("./etc/ssh/"),
			rpSym("./etc/ssh/link", "/etc/cron.d"),
			rpHard("./etc/ssh/alias", "etc/ssh/link/shadow"),
		},
		"entry two levels below a link": {
			rpSym("a", "/tmp"),
			rpFile("./a/b/c", "x"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			err, out := analyzeForTest(t, entries)
			if !errors.Is(err, errUnsafeRestoreArchive) {
				t.Fatalf("err=%v; want errUnsafeRestoreArchive\n%s", err, out)
			}
			if !strings.Contains(out, "a symlink from this backup") {
				t.Fatalf("missing the symlink line in:\n%s", out)
			}
		})
	}
}

func TestAnalyzeRestoreArchive_InsideSymlinkLineText(t *testing.T) {
	_, out := analyzeForTest(t, []rpEntry{
		rpSym("./etc/ssh/link", "/etc/cron.d"),
		rpFile("./etc/ssh/link/marker", "x"),
	})
	want := "  ./etc/ssh/link/marker: inside ./etc/ssh/link, a symlink from this backup"
	if !strings.Contains(out, want) {
		t.Fatalf("missing %q in:\n%s", want, out)
	}
	info := infoLines(out)
	if len(info) < 2 || !strings.HasSuffix(info[0], "Analyzing backup contents...") {
		t.Fatalf("the entry lines must follow 'Analyzing backup contents...' directly: %q", info)
	}
	if !strings.HasSuffix(info[1], want) {
		t.Fatalf("second INFO line=%q; want it to end with %q", info[1], want)
	}
}

func TestAnalyzeRestoreArchive_NotReasonsToStop(t *testing.T) {
	err, out := analyzeForTest(t, []rpEntry{
		rpDir("./etc/ssh/"),
		rpFile("./etc/ssh/real", "x"),
		rpSym("./etc/ssh/up", "../../../etc/x"),
		rpSym("./etc/ssh/abs", "/usr/share/x"),
		rpSym("./etc/ssh/dd", "a/../b"),
		rpHard("./etc/ssh/hard", "etc/ssh/abs"),
		rpHard("./etc/ssh/hard2", "etc/ssh/real"),
	})
	if err != nil {
		t.Fatalf("err=%v\n%s", err, out)
	}
}

func TestAnalyzeRestoreArchive_FiveEntriesThenMore(t *testing.T) {
	entries := []rpEntry{rpSym("./etc/ssh/link", "/tmp")}
	for i := 0; i < 8; i++ {
		entries = append(entries, rpFile(fmt.Sprintf("./etc/ssh/link/f%d", i), "x"))
	}
	err, out := analyzeForTest(t, entries)
	if !errors.Is(err, errUnsafeRestoreArchive) {
		t.Fatalf("err=%v", err)
	}
	if got := strings.Count(out, "a symlink from this backup"); got != 5 {
		t.Fatalf("listed %d entries; want 5\n%s", got, out)
	}
	if !strings.Contains(out, "  3 more") {
		t.Fatalf("missing '  3 more' in:\n%s", out)
	}
}

func TestAnalyzeRestoreArchive_NonPrintableNameIsQuoted(t *testing.T) {
	_, out := analyzeForTest(t, []rpEntry{
		rpFile("./etc/x\x1b[2J/../../y", "x"),
	})
	if strings.Contains(out, "\x1b[2J") {
		t.Fatalf("a raw control sequence reached the log:\n%q", out)
	}
	if !strings.Contains(out, `"./etc/x\x1b[2J/../../y": ".." in the path`) {
		t.Fatalf("missing the quoted name in:\n%s", out)
	}
}

func TestAnalyzeRestoreArchive_DebugEvidenceComesFirst(t *testing.T) {
	_, out := analyzeForTest(t, []rpEntry{
		rpFile("./etc/ssh/../x", "x"),
	})
	lines := rpLines(out)
	firstInfoEntry, lastDebug := -1, -1
	for i, l := range lines {
		if strings.Contains(l, `".." in the path`) && firstInfoEntry < 0 {
			firstInfoEntry = i
		}
		if strings.Contains(l, "DEBUG") && strings.Contains(l, "Unsafe entry:") {
			lastDebug = i
		}
	}
	if firstInfoEntry < 0 || lastDebug < 0 || lastDebug > firstInfoEntry {
		t.Fatalf("DEBUG evidence must precede the INFO entry lines (debug=%d info=%d):\n%s", lastDebug, firstInfoEntry, out)
	}
}

func TestAnalyzeRestoreArchive_TruncatedArchiveKeepsUnsafeFindings(t *testing.T) {
	rpUseRealFS(t)
	raw := rpTarBytes(t, []rpEntry{
		rpFile("./etc/ssh/../x", "x"),
		rpFile("./etc/ssh/ok", strings.Repeat("a", 4096)),
	})
	path := filepath.Join(t.TempDir(), "cut.tar")
	// Cut inside the second entry's data: the header of the first is intact.
	if err := os.WriteFile(path, raw[:1024+512+700], 0o600); err != nil {
		t.Fatal(err)
	}
	logger, _ := rpLogger()
	_, _, err := AnalyzeRestoreArchive(path, logger)
	if !errors.Is(err, errUnsafeRestoreArchive) {
		t.Fatalf("err=%v; unsafe entries found so far must win over the read error", err)
	}
}

func TestAnalyzeRestoreArchive_TruncatedArchiveWithoutFindingKeepsFallbackError(t *testing.T) {
	rpUseRealFS(t)
	raw := rpTarBytes(t, []rpEntry{
		rpFile("./etc/ssh/ok", strings.Repeat("a", 4096)),
	})
	path := filepath.Join(t.TempDir(), "cut.tar")
	if err := os.WriteFile(path, raw[:512+700], 0o600); err != nil {
		t.Fatal(err)
	}
	logger, _ := rpLogger()
	_, _, err := AnalyzeRestoreArchive(path, logger)
	if err == nil || errors.Is(err, errUnsafeRestoreArchive) {
		t.Fatalf("err=%v; want an ordinary read error", err)
	}
}

func TestAnalyzeRestoreArchive_LegacyPrefixArchiveIsChecked(t *testing.T) {
	rpUseRealFS(t)
	logger, buf := rpLogger()
	archive := rpWriteTar(t, []rpEntry{
		rpFile("./var/lib/proxsave-info/backup_metadata.txt", "BACKUP_TYPE=pve\nHOSTNAME=h\n"),
		rpSym("./host/etc/pve/lnk", "/etc/cron.d"),
		rpFile("./host/etc/pve/lnk/marker", "x"),
	})
	_, _, err := AnalyzeRestoreArchive(archive, logger)
	if !errors.Is(err, errUnsafeRestoreArchive) {
		t.Fatalf("err=%v; want errUnsafeRestoreArchive\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "  ./host/etc/pve/lnk/marker: inside ./host/etc/pve/lnk, a symlink from this backup") {
		t.Fatalf("missing the entry line in:\n%s", buf.String())
	}
}

func TestAnalyzeArchiveStep_UnsafeStopsAndDoesNotFallBack(t *testing.T) {
	rpUseRealFS(t)
	logger, _ := rpLogger()
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/ssh/"),
		rpFile("./etc/ssh/../../x", "x"),
	})
	w := &restoreUIWorkflowRun{
		logger:    logger,
		prepared:  &preparedBundle{ArchivePath: archive},
		candidate: &backupCandidate{Manifest: &backup.Manifest{}},
	}
	fallback, err := w.analyzeArchive()
	if !errors.Is(err, errUnsafeRestoreArchive) {
		t.Fatalf("err=%v; want errUnsafeRestoreArchive", err)
	}
	if fallback {
		t.Fatal("an unsafe archive must never fall back to a full restore")
	}
}

func TestAnalyzeArchiveStep_OtherErrorsKeepTheFallback(t *testing.T) {
	rpUseRealFS(t)
	logger, _ := rpLogger()
	w := &restoreUIWorkflowRun{
		logger:    logger,
		prepared:  &preparedBundle{ArchivePath: filepath.Join(t.TempDir(), "missing.tar")},
		candidate: &backupCandidate{Manifest: &backup.Manifest{}},
	}
	fallback, err := w.analyzeArchive()
	if err != nil || !fallback {
		t.Fatalf("fallback=%v err=%v; want fallback to a full restore", fallback, err)
	}
}

func TestRunRestoreWorkflow_UnsafeArchiveStopsWithTheExactError(t *testing.T) {
	rpUseRealFS(t)
	origPrepare, origSystem := prepareRestoreBundleFunc, restoreSystem
	t.Cleanup(func() { prepareRestoreBundleFunc, restoreSystem = origPrepare, origSystem })
	restoreSystem = fakeSystemDetector{systemType: SystemTypePVE}

	archive := rpWriteTar(t, []rpEntry{
		rpSym("./etc/ssh/link", "/etc/cron.d"),
		rpFile("./etc/ssh/link/marker", "x"),
	})
	cleanups := 0
	prepareRestoreBundleFunc = func(ctx context.Context, cfg *config.Config, logger *logging.Logger, version string, ui RestoreWorkflowUI) (*backupCandidate, *preparedBundle, error) {
		return &backupCandidate{DisplayBase: "t", Manifest: &backup.Manifest{}},
			&preparedBundle{ArchivePath: archive, Manifest: backup.Manifest{ArchivePath: archive}, cleanup: func() { cleanups++ }}, nil
	}
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&buf)
	ui := &fakeRestoreWorkflowUI{}
	err := runRestoreWorkflowWithUI(context.Background(), &config.Config{BaseDir: "/base"}, logger, "vtest", ui, "")
	if !errors.Is(err, errUnsafeRestoreArchive) || err.Error() != unsafeStopText {
		t.Fatalf("err=%v; want exactly %q", err, unsafeStopText)
	}
	if cleanups != 1 {
		t.Fatalf("cleanups=%d; want 1", cleanups)
	}
}

func TestAnalyzeRestoreArchive_HonestArchiveFromTheRealArchiver(t *testing.T) {
	rpUseRealFS(t)
	src := rpHonestSource(t)
	archive := filepath.Join(t.TempDir(), "honest.tar")
	logger, buf := rpLogger()
	archiver := backup.NewArchiver(logger, &backup.ArchiverConfig{Compression: types.CompressionNone})
	if err := archiver.CreateArchive(context.Background(), src, archive); err != nil {
		t.Fatalf("CreateArchive: %v", err)
	}
	cats, _, err := AnalyzeRestoreArchive(archive, logger)
	if err != nil {
		t.Fatalf("honest archive refused: %v\n%s", err, buf.String())
	}
	if len(cats) == 0 {
		t.Fatal("no categories detected in an honest archive")
	}
}

func TestAnalyzeRestoreArchive_DotDotInHardlinkTargetOrPaddedNameStops(t *testing.T) {
	for name, entries := range map[string][]rpEntry{
		"hardlink target":     {rpDir("./etc/ssh/"), rpHard("./etc/ssh/h", "etc/ssh/../../etc/shadow")},
		"padded trailing dot": {rpDir("./etc/ssh/"), rpFile("./etc/ssh/.. ", "x")},
		"padded leading name": {rpDir("./etc/ssh/"), rpFile(" ../etc/x", "x")},
	} {
		t.Run(name, func(t *testing.T) {
			err, out := analyzeForTest(t, entries)
			if !errors.Is(err, errUnsafeRestoreArchive) {
				t.Fatalf("err=%v\n%s", err, out)
			}
			if !strings.Contains(out, `".." in the path`) {
				t.Fatalf("missing the .. line in:\n%s", out)
			}
		})
	}
}
