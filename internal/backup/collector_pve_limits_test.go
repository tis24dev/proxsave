package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

type limitsRun struct {
	l    sampleLayout
	c    *Collector
	logs *bytes.Buffer
	meta string
}

func newLimitsRun(t *testing.T, small bool) limitsRun {
	t.Helper()
	l := newSampleLayout(t)
	cfg := GetDefaultCollectorConfig()
	cfg.BackupSmallPVEBackups = small
	cfg.MaxPVEBackupSizeBytes = 100 << 20
	logs := &bytes.Buffer{}
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(logs)
	c := NewCollector(logger, cfg, l.staging, "pve", false)
	fakeFree(t, 1<<50)
	meta := filepath.Join(l.staging, "meta")
	if err := os.MkdirAll(meta, 0o755); err != nil {
		t.Fatal(err)
	}
	return limitsRun{l: l, c: c, logs: logs, meta: meta}
}

func (r limitsRun) walk() error {
	st := pveStorageEntry{Name: "local", Path: r.l.storage, Type: "btrfs"}
	return r.c.collectDetailedPVEBackups(context.Background(), st, r.meta, 0)
}

func (r limitsRun) summary(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.meta, "backup_analysis", "local_backup_summary.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func lowerLimit(t *testing.T, n int) {
	old := pveStorageListLimit
	pveStorageListLimit = n
	t.Cleanup(func() { pveStorageListLimit = old })
}

func countFiles(t *testing.T, root string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			n++
		}
		return nil
	})
	return n
}

// More than the limit of files in a storage: the list and the walk stop there, and both
// approved lines say so. Files that two patterns match count once.
func TestPVEBackupListStopsAtTheLimit(t *testing.T) {
	lowerLimit(t, 5)
	r := newLimitsRun(t, true)
	for i := range 4 {
		sampleWrite(t, filepath.Join(r.l.storage, "dump", fmt.Sprintf("a%d.log", i)), "x", 0o644)
		sampleWrite(t, filepath.Join(r.l.storage, "dump", fmt.Sprintf("b%d.notes", i)), "x", 0o644)
	}
	if err := r.walk(); err != nil {
		t.Fatal(err)
	}
	sum := r.summary(t)
	if !strings.Contains(sum, "# List stopped at 5 files\n") {
		t.Fatalf("summary lacks the marker:\n%s", sum)
	}
	if !strings.Contains(sum, "Total backup files: 5\n") {
		t.Fatalf("the summary must count what was listed:\n%s", sum)
	}
	if !strings.Contains(r.logs.String(), "INFO") || !strings.Contains(r.logs.String(), "PVE storage local: more than 5 backup files, list stopped\n") {
		t.Fatalf("log lacks the line:\n%s", r.logs.String())
	}
	if got := countFiles(t, filepath.Join(r.l.staging, "var/lib/pve-cluster/small_backups")); got != 5 {
		t.Fatalf("%d samples copied after the list stopped, want 5", got)
	}
}

func TestPVEBackupListAtTheLimitIsNotStopped(t *testing.T) {
	lowerLimit(t, 5)
	r := newLimitsRun(t, false)
	for i := range 5 {
		sampleWrite(t, filepath.Join(r.l.storage, "dump", fmt.Sprintf("a%d.log", i)), "x", 0o644)
	}
	if err := r.walk(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.summary(t), "List stopped") || strings.Contains(r.logs.String(), "list stopped") {
		t.Fatalf("a storage of exactly the limit is complete:\n%s", r.logs.String())
	}
}

func fakeFree(t *testing.T, free int64) {
	old := stagingFreeBytes
	stagingFreeBytes = func(context.Context, string, time.Duration) (int64, error) { return free, nil }
	t.Cleanup(func() { stagingFreeBytes = old })
}

// A copy that would leave less than the floor free is not made, and once per storage the
// WARNING says so; the list itself is complete.
func TestPVESampleCopiesStopBelowTheFreeSpaceFloor(t *testing.T) {
	for _, mode := range []string{"small", "selected"} {
		t.Run(mode, func(t *testing.T) {
			r := newLimitsRun(t, mode == "small")
			if mode == "selected" {
				r.c.config.PVEBackupIncludePattern = "storage"
			}
			fakeFree(t, pveSampleMinFreeBytes+100)
			sampleWrite(t, filepath.Join(r.l.storage, "dump", "a1.log"), strings.Repeat("a", 50), 0o644)
			sampleWrite(t, filepath.Join(r.l.storage, "dump", "a2.log"), strings.Repeat("b", 200), 0o644)
			sampleWrite(t, filepath.Join(r.l.storage, "dump", "a3.log"), "c", 0o644)
			if err := r.walk(); err != nil {
				t.Fatal(err)
			}
			kind := map[string]string{"small": "small_backups", "selected": "selected_backups"}[mode]
			root := filepath.Join(r.l.staging, "var/lib/pve-cluster", kind)
			if got := countFiles(t, root); got != 1 {
				t.Fatalf("%d samples copied, want 1 (the second would leave less than the floor, the third is after the stop)", got)
			}
			want := "PVE storage local: backup files not copied, less than 1 GB free in " + r.l.staging + "\n"
			if n := strings.Count(r.logs.String(), want); n != 1 {
				t.Fatalf("the WARNING appeared %d times, want once:\n%s", n, r.logs.String())
			}
			if !strings.Contains(r.logs.String(), "WARNING") {
				t.Fatal("not a WARNING")
			}
			if !strings.Contains(r.summary(t), "Total backup files: 3\n") {
				t.Fatalf("the list must stay complete:\n%s", r.summary(t))
			}
		})
	}
}

func TestPVESampleCopiesWithPlentyOfSpaceAreUnchanged(t *testing.T) {
	r := newLimitsRun(t, true)
	fakeFree(t, 1<<50)
	sampleWrite(t, filepath.Join(r.l.storage, "dump", "a1.log"), "aa", 0o644)
	if err := r.walk(); err != nil {
		t.Fatal(err)
	}
	if got := countFiles(t, filepath.Join(r.l.staging, "var/lib/pve-cluster/small_backups")); got != 1 {
		t.Fatalf("%d samples copied, want 1", got)
	}
	if strings.Contains(r.logs.String(), "not copied") {
		t.Fatalf("unexpected line:\n%s", r.logs.String())
	}
}

// A copy reads no more than the size it was admitted at.
func TestCopyBackupSampleReadsNoMoreThanAdmitted(t *testing.T) {
	l := newSampleLayout(t)
	src := filepath.Join(l.storage, "x.log")
	sampleWrite(t, src, strings.Repeat("z", 100), 0o644)
	c := NewCollector(newTestLogger(), GetDefaultCollectorConfig(), l.staging, "pve", false)
	dest := filepath.Join(l.staging, "samples")
	if err := c.copyBackupSampleUpTo(context.Background(), src, l.storage, dest, "sample", 100); err != nil {
		t.Fatalf("a file of the admitted size must copy: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(dest, "x.log")); err != nil || fi.Size() != 100 {
		t.Fatalf("copy: %v %v", fi, err)
	}
	err := c.copyBackupSampleUpTo(context.Background(), src, l.storage, filepath.Join(l.staging, "other"), "sample", 40)
	if err == nil {
		t.Fatal("a file that grew past its admitted size was copied")
	}
	if _, serr := os.Lstat(filepath.Join(l.staging, "other", "x.log")); serr == nil {
		t.Fatal("a truncated sample was left in the staging tree")
	}
}

type enospcWriter struct{}

func (enospcWriter) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

func failOutputs(t *testing.T) {
	old := backupOutputWrap
	backupOutputWrap = func(io.Writer) io.Writer { return enospcWriter{} }
	t.Cleanup(func() { backupOutputWrap = old })
}

// A list writer that runs out of space is a staging write error: the walk stops at once.
func TestPVEBackupListWriteErrorStopsTheWalk(t *testing.T) {
	failOutputs(t)
	r := newLimitsRun(t, true)
	for i := range 200 {
		sampleWrite(t, filepath.Join(r.l.storage, "dump", fmt.Sprintf("a%03d.log", i)), "x", 0o644)
	}
	err := r.walk()
	if err == nil || !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("walk err = %v, want ENOSPC", err)
	}
	if r.c.StagingNoSpaceErr() == nil {
		t.Fatal("the write error did not reach NoteStagingWriteError")
	}
	if got := countFiles(t, filepath.Join(r.l.staging, "var/lib/pve-cluster/small_backups")); got >= 150 {
		t.Fatalf("%d samples copied: the walk did not stop", got)
	}
}

// failOutputsContaining fails the files of the analysis whose text holds marker.
type markerWriter struct{ marker string }

func (m markerWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), m.marker) {
		return 0, syscall.ENOSPC
	}
	return len(p), nil
}

func failOutputsContaining(t *testing.T, marker string) {
	old := backupOutputWrap
	backupOutputWrap = func(io.Writer) io.Writer { return markerWriter{marker: marker} }
	t.Cleanup(func() { backupOutputWrap = old })
}

// A list that fails at its final flush (small enough to fit one buffer) is still a staging
// write error, and so is a summary that fails alone.
func TestPVEBackupListFlushAndSummaryErrorsAreStagingWriteErrors(t *testing.T) {
	for _, marker := range []string{"# PVE backup files matching pattern", "# PVE Backup Files Summary"} {
		t.Run(marker, func(t *testing.T) {
			failOutputsContaining(t, marker)
			r := newLimitsRun(t, false)
			sampleWrite(t, filepath.Join(r.l.storage, "dump", "a.log"), "x", 0o644)
			_ = r.walk()
			if r.c.StagingNoSpaceErr() == nil {
				t.Fatal("a flush or summary failure for lack of space did not reach NoteStagingWriteError")
			}
		})
	}
}

// A sample copy that runs out of space stops the walk at that file.
func TestPVESampleCopyNoSpaceStopsTheWalk(t *testing.T) {
	r := newLimitsRun(t, true)
	for i := range 5 {
		sampleWrite(t, filepath.Join(r.l.storage, "dump", fmt.Sprintf("a%d.log", i)), "x", 0o644)
	}
	opens := 0
	old := osOpenFile
	osOpenFile = func(string, int, os.FileMode) (io.WriteCloser, error) {
		opens++
		return nil, syscall.ENOSPC
	}
	t.Cleanup(func() { osOpenFile = old })
	err := r.walk()
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("walk err = %v, want ENOSPC", err)
	}
	if opens != 1 {
		t.Fatalf("%d copies tried after the first one ran out of space", opens)
	}
}

// A matching name whose stat fails counts toward the limit; directories and names that
// match no pattern do not.
func TestPVEBackupListCountsMatchingNamesWhoseStatFails(t *testing.T) {
	lowerLimit(t, 5)
	r := newLimitsRun(t, false)
	for i := range 50 {
		sampleSymlink(t, "/nonexistent/target", filepath.Join(r.l.storage, "dump", fmt.Sprintf("v%02d.log", i)))
	}
	if err := r.walk(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.logs.String(), "PVE storage local: more than 5 backup files, list stopped\n") {
		t.Fatalf("50 matching names with a failing stat did not stop the list:\n%s", r.logs.String()[:min(len(r.logs.String()), 600)])
	}
	if n := strings.Count(r.logs.String(), "Failed to stat"); n > 6 {
		t.Fatalf("%d stats were tried after the limit", n)
	}
}

func TestPVEBackupListDoesNotCountDirectoriesOrOtherNames(t *testing.T) {
	lowerLimit(t, 3)
	r := newLimitsRun(t, false)
	for i := range 20 {
		if err := os.MkdirAll(filepath.Join(r.l.storage, fmt.Sprintf("ct%02d.log", i)), 0o755); err != nil {
			t.Fatal(err)
		}
		sampleWrite(t, filepath.Join(r.l.storage, "dump", fmt.Sprintf("other%02d.dat", i)), "x", 0o644)
	}
	sampleWrite(t, filepath.Join(r.l.storage, "dump", "a.log"), "x", 0o644)
	if err := r.walk(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.logs.String(), "list stopped") {
		t.Fatal("directories and non-matching names must not count")
	}
}

// A dry run copies nothing and says nothing about space.
func TestPVESampleWarningIsNotShownInADryRun(t *testing.T) {
	r := newLimitsRun(t, true)
	r.c.dryRun = true
	fakeFree(t, 0)
	sampleWrite(t, filepath.Join(r.l.storage, "dump", "a.log"), "x", 0o644)
	if err := r.walk(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.logs.String(), "not copied") {
		t.Fatalf("dry run warned:\n%s", r.logs.String())
	}
}
