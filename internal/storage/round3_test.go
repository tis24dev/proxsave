package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/safefs"
)

func plantArchives(t *testing.T, dir string, n int, bundles bool) {
	t.Helper()
	for i := 1; i <= n; i++ {
		a := filepath.Join(dir, "h-backup-2026010"+string(rune('0'+i))+"-000000.tar.zst")
		if bundles {
			a += bundleSuffix
		}
		if err := os.WriteFile(a, []byte("d"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !bundles {
			if err := os.WriteFile(a+".metadata", []byte(`{"hostname":"h"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// hangStat makes the stat of every path with the given suffix hang until the test ends.
func hangStat(t *testing.T, suffix string) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	release := make(chan struct{})
	restore := safefs.SetOsStatForTest(func(p string) (os.FileInfo, error) {
		if strings.HasSuffix(p, suffix) {
			calls.Add(1)
			<-release
		}
		return os.Stat(p)
	})
	t.Cleanup(func() { close(release); time.Sleep(50 * time.Millisecond); restore() })
	return &calls
}

// A sidecar stat that hangs closes the gate as a hung read does: one slot per location.
func TestSecondaryGateSeesAHungSidecarStat(t *testing.T) {
	dir := t.TempDir()
	plantArchives(t, dir, 4, false)
	s, _ := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	backups, err := s.List(context.Background())
	if err != nil || len(backups) != 4 {
		t.Fatalf("list: %d %v", len(backups), err)
	}
	calls := hangStat(t, ".metadata")
	for range 3 {
		s.resolveRetentionOwners(context.Background(), backups)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("%d sidecar stats hung, want 1", got)
	}
}

func TestLocalGateSeesAHungSidecarStat(t *testing.T) {
	dir := t.TempDir()
	plantArchives(t, dir, 4, false)
	l, _ := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	calls := hangStat(t, ".metadata")
	// The hung read is the listing's own failure, and every later listing finds the gate closed.
	wantTimeoutThenStopped(t, func() error { _, err := l.List(context.Background()); return err })
	if got := calls.Load(); got != 1 {
		t.Fatalf("%d sidecar stats hung, want 1", got)
	}
}

// A hung stat of a listed archive stops LocalStorage.List, as SecondaryStorage.List does.
func TestLocalListStopsOnAHungArchiveStat(t *testing.T) {
	dir := t.TempDir()
	plantArchives(t, dir, 4, false)
	l, _ := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	calls := hangStat(t, ".tar.zst")
	start := time.Now()
	if _, err := l.List(context.Background()); err == nil || !safefs.IsAbandoned(err) {
		t.Fatalf("err = %v, want the abandoned stat", err)
	}
	if got := calls.Load(); got != 1 || time.Since(start) > 3*time.Second {
		t.Fatalf("%d hung stats in %s, want 1", got, time.Since(start))
	}
}

// The bundle read closes the gate too, in both locations.
func TestGateSeesAHungBundleRead(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	old := readBundleManifest
	readBundleManifest = func(string) (*backup.Manifest, error) {
		calls.Add(1)
		<-release
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() { close(release); time.Sleep(50 * time.Millisecond); readBundleManifest = old })

	dir := t.TempDir()
	plantArchives(t, dir, 4, true)
	s, _ := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	backups, err := s.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The hung read is the first lookup's own timeout; every later one finds the gate closed.
	if err := s.resolveRetentionOwners(context.Background(), backups); !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("secondary: first owner lookup err = %v, want the timeout", err)
	}
	if err := s.resolveRetentionOwners(context.Background(), backups); !errors.Is(err, errReadsStopped) {
		t.Fatalf("secondary: second owner lookup err = %v, want errReadsStopped", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("secondary: %d bundle reads, want 1", got)
	}
	calls.Store(0)
	l, _ := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	wantTimeoutThenStopped(t, func() error { _, err := l.List(context.Background()); return err })
	if got := calls.Load(); got != 1 {
		t.Fatalf("local: %d bundle reads, want 1", got)
	}
}

// The stop line is said again by the next pass of the same storage.
func TestCloudRetentionStopLineIsPerPass(t *testing.T) {
	e := newBudgetEnv(t, &config.Config{RcloneTimeoutOperation: 1, CloudBatchSize: 100}, 6, 400*time.Millisecond)
	for range 2 {
		if _, err := e.cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if e.stopLines() != 2 {
		t.Fatalf("stop lines = %d, want 2", e.stopLines())
	}
}

// The budget ends during the last deletion: the approved line is there, the file in flight
// is only postponed (no "Not deleted" INFO), and it is not counted as deleted.
func TestCloudRetentionBudgetEndsDuringTheLastDeletion(t *testing.T) {
	e := newBudgetEnv(t, &config.Config{RcloneTimeoutOperation: 1, CloudBatchSize: 100}, 2, 5*time.Second)
	deleted, err := e.cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err != nil || deleted != 0 {
		t.Fatalf("deleted %d, err %v", deleted, err)
	}
	if e.stopLines() != 1 {
		t.Fatalf("stop lines = %d:\n%s", e.stopLines(), e.logs.String())
	}
	if infoLineWith(e.logs.String(), "Not deleted: ") {
		t.Fatalf("the postponed file was reported as a failure:\n%s", e.logs.String())
	}
	if sum := e.cs.LastRetentionSummary(); sum.NotDeleted != 1 || sum.BackupsDeleted != 0 {
		t.Fatalf("summary %+v", sum)
	}
	if os.Getenv("R3DUMP") != "" {
		t.Log(e.logs.String())
	}
}

// A real failure before the budget ends keeps its line.
func TestCloudRetentionRealFailureKeepsItsLine(t *testing.T) {
	e := newBudgetEnv(t, &config.Config{RcloneTimeoutOperation: 30, CloudBatchSize: 100}, 2, time.Millisecond)
	inner := e.cs.execCommand
	e.cs.execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if args[0] == "deletefile" {
			return []byte("ERROR : permission denied"), os.ErrPermission
		}
		return inner(ctx, name, args...)
	}
	_, _ = e.cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if !infoLineWith(e.logs.String(), "Not deleted: ") {
		t.Fatalf("the failure line is gone:\n%s", e.logs.String())
	}
}

func infoLineWith(logs, text string) bool {
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, " INFO ") && strings.Contains(line, text) {
			return true
		}
	}
	return false
}
