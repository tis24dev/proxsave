package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s blocked", what)
	}
}

func TestManifestFromBundleNeverBlocksOnAFIFOOrFollowsASymlink(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "h-backup-20260101-000000.tar.zst"+bundleSuffix)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	within(t, "manifestFromBundle on a FIFO", func() {
		if _, err := manifestFromBundle(fifo); err == nil {
			t.Error("a FIFO was read as a bundle")
		}
	})
	// The link target holds the entry the link name expects (the bundle written under
	// the same basename in a subdirectory), so only the symlink itself can refuse it.
	name := "g-backup-20260101-000000.tar.zst" + bundleSuffix
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeBundleWithManifest(t, filepath.Join(dir, "sub", name), `{"hostname":"h"}`)
	link := filepath.Join(dir, name)
	if err := os.Symlink(filepath.Join("sub", name), link); err != nil {
		t.Fatal(err)
	}
	if _, err := manifestFromBundle(link); !errors.Is(err, safefs.ErrNotRegular) {
		t.Fatalf("a symlinked bundle: err = %v, want safefs.ErrNotRegular", err)
	}
}

func plantNonRegularBackups(t *testing.T, dir string) {
	t.Helper()
	fifo := filepath.Join(dir, "h-backup-20260101-000001.tar.zst")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	// A real-looking sidecar beside it, so only the type of the archive can refuse it.
	if err := os.WriteFile(fifo+".metadata", []byte(`{"hostname":"h"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fifoBundle := filepath.Join(dir, "h-backup-20260101-000002.tar.zst"+bundleSuffix)
	if err := syscall.Mkfifo(fifoBundle, 0o600); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(fifo, filepath.Join(dir, "h-backup-20260101-000003.tar.zst")); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "h-backup-20260101-000005.tar.zst")
	if err := os.WriteFile(good, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLocalListSkipsNonRegularBackupNames(t *testing.T) {
	dir := t.TempDir()
	plantNonRegularBackups(t, dir)
	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 2}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	var backups []*types.BackupMetadata
	within(t, "LocalStorage.List", func() { backups, err = l.List(context.Background()) })
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 1 || filepath.Base(backups[0].BackupFile) != "h-backup-20260101-000005.tar.zst" {
		t.Fatalf("listed %d entries, want only the regular file: %v", len(backups), names(backups))
	}
}

func TestSecondaryListSkipsNonRegularBackupNames(t *testing.T) {
	dir := t.TempDir()
	plantNonRegularBackups(t, dir)
	s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 2}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	var backups []*types.BackupMetadata
	within(t, "SecondaryStorage.List", func() { backups, err = s.List(context.Background()) })
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 1 || filepath.Base(backups[0].BackupFile) != "h-backup-20260101-000005.tar.zst" {
		t.Fatalf("listed %d entries, want only the regular file: %v", len(backups), names(backups))
	}
}

func names(list []*types.BackupMetadata) []string {
	var out []string
	for _, b := range list {
		out = append(out, filepath.Base(b.BackupFile))
	}
	return out
}

// After one manifest read has been abandoned, a location is not read again in the run:
// every further read would park one more worker on the shared limiter.
func TestSecondaryAttributionStopsAfterTheFirstAbandonedRead(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"1", "2", "3", "4"} {
		a := filepath.Join(dir, "h-backup-2026010"+n+"-000000.tar.zst")
		if err := os.WriteFile(a, []byte("d"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a+".metadata", []byte(`{"hostname":"h"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	old := loadSidecarManifest
	loadSidecarManifest = func(string) (*backup.Manifest, error) {
		calls.Add(1)
		<-block
		return nil, nil
	}
	t.Cleanup(func() { loadSidecarManifest = old })

	s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	backups, err := s.List(ctx)
	if err != nil || len(backups) != 4 {
		t.Fatalf("list: %d %v", len(backups), err)
	}
	for range 3 { // the three attribution passes of a run
		s.resolveRetentionOwners(ctx, backups)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("the manifest reader ran %d times after the first one hung, want 1", got)
	}
}

func TestLocalAttributionStopsAfterTheFirstAbandonedRead(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"1", "2", "3"} {
		a := filepath.Join(dir, "h-backup-2026010"+n+"-000000.tar.zst")
		if err := os.WriteFile(a, []byte("d"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a+".metadata", []byte(`{"hostname":"h"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	old := loadSidecarManifest
	loadSidecarManifest = func(string) (*backup.Manifest, error) {
		calls.Add(1)
		<-block
		return nil, nil
	}
	t.Cleanup(func() { loadSidecarManifest = old })

	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	wantTimeoutThenStopped(t, func() error { _, err := l.List(context.Background()); return err })
	if got := calls.Load(); got != 1 {
		t.Fatalf("the manifest reader ran %d times after the first one hung, want 1", got)
	}
}
