package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/safefs"
)

// hangStatWhen makes the nth stat (1-based) of a path accepted by match hang until the
// test ends; every other stat goes through. The returned counter counts the hung stats.
func hangStatWhen(t *testing.T, match func(string) bool, nth int32) *atomic.Int32 {
	t.Helper()
	var seen, hung atomic.Int32
	release := make(chan struct{})
	restore := safefs.SetOsStatForTest(func(p string) (os.FileInfo, error) {
		if match(p) && seen.Add(1) == nth {
			hung.Add(1)
			<-release
		}
		return os.Stat(p)
	})
	t.Cleanup(func() { close(release); time.Sleep(50 * time.Millisecond); restore() })
	return &hung
}

// assertListingStopped checks the contract of an abandoned stat of the listing: the first
// List fails with the timeout, the next two return the same error at once, the hung stat
// ran once and the manifest gate is still open. wantNotUnusable also rejects a report of
// an unusable manifest.
func assertListingStopped(t *testing.T, list listFunc, open func() bool, hung *atomic.Int32, wantNotUnusable bool) {
	t.Helper()
	_, first := list(context.Background())
	if first == nil || !errors.Is(first, safefs.ErrTimeout) {
		t.Fatalf("first list err = %v, want the abandoned stat", first)
	}
	var unusable *manifestUnusableError
	if wantNotUnusable && errors.As(first, &unusable) {
		t.Fatalf("first list err = %v, reported as an unusable manifest", first)
	}
	for i := 2; i <= 3; i++ {
		start := time.Now()
		_, err := list(context.Background())
		if err == nil || err.Error() != first.Error() {
			t.Fatalf("list %d err = %v, want the first one: %v", i, err, first)
		}
		if took := time.Since(start); took > 500*time.Millisecond {
			t.Fatalf("list %d took %s, want an immediate return", i, took)
		}
	}
	if got := hung.Load(); got != 1 {
		t.Fatalf("%d stats hung, want 1", got)
	}
	if !open() {
		t.Fatal("the manifest gate closed on a stat of the listing")
	}
}

func newListingPair(t *testing.T, dir string, bundle bool) (*LocalStorage, *SecondaryStorage) {
	t.Helper()
	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1, BundleAssociatedFiles: bundle}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1, BundleAssociatedFiles: bundle}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	return l, s
}

// Stat 1: the archive stat of the "no .metadata, filename metadata" fallback of the local list.
func TestLocalListNoMetadataFallbackStatStopsTheListing(t *testing.T) {
	dir := t.TempDir()
	plantArchives(t, dir, 1, false)
	if err := os.Remove(filepath.Join(dir, "h-backup-20260101-000000.tar.zst.metadata")); err != nil {
		t.Fatal(err)
	}
	l, _ := newListingPair(t, dir, false)
	// Archive stat calls: 1 = List loop, 2 = the fallback.
	hung := hangStatWhen(t, func(p string) bool { return strings.HasSuffix(p, ".tar.zst") }, 2)
	assertListingStopped(t, l.List, l.reads.open, hung, false)
}

// Stat 2: the completion sidecar stats, on both locations.
func TestListCompletionSidecarStatStopsTheListing(t *testing.T) {
	for _, suffix := range []string{".manifest.json", ".sha256"} {
		for _, name := range []string{"local", "secondary"} {
			t.Run(name+suffix, func(t *testing.T) {
				dir := t.TempDir()
				plantArchives(t, dir, 2, false)
				l, s := newListingPair(t, dir, false)
				hung := hangStatWhen(t, func(p string) bool { return strings.HasSuffix(p, suffix) }, 1)
				if name == "local" {
					assertListingStopped(t, l.List, l.reads.open, hung, false)
				} else {
					assertListingStopped(t, s.List, s.reads.open, hung, false)
				}
			})
		}
	}
}

// Stat 3: the archive stat of loadMetadata for a manifest without created_at or size.
func TestLocalListManifestArchiveStatStopsTheListing(t *testing.T) {
	dir := t.TempDir()
	plantArchives(t, dir, 1, false) // manifest {"hostname":"h"}: no created_at, no size
	l, _ := newListingPair(t, dir, false)
	// Archive stat calls: 1 = List loop, 2 = loadMetadata.
	hung := hangStatWhen(t, func(p string) bool { return strings.HasSuffix(p, ".tar.zst") }, 2)
	assertListingStopped(t, l.List, l.reads.open, hung, true)
}

// Stat 4: the bundle stat of loadMetadataFromBundle for a manifest without created_at or size.
func TestLocalListBundleStatStopsTheListing(t *testing.T) {
	old := readBundleManifest
	readBundleManifest = func(string) (*backup.Manifest, error) { return &backup.Manifest{Hostname: "h"}, nil }
	t.Cleanup(func() { readBundleManifest = old })

	dir := t.TempDir()
	plantArchives(t, dir, 1, true)
	l, _ := newListingPair(t, dir, false)
	// Bundle stat calls: 1 = List loop, 2 = loadMetadataFromBundle.
	hung := hangStatWhen(t, func(p string) bool { return strings.HasSuffix(p, bundleSuffix) }, 2)
	assertListingStopped(t, l.List, l.reads.open, hung, true)
}

// Stat 5: the probe of the secondary base path when no archive could be read.
func TestSecondaryListProbeStatStopsTheListing(t *testing.T) {
	dir := t.TempDir()
	plantArchives(t, dir, 2, false)
	_, s := newListingPair(t, dir, false)
	var hung atomic.Int32
	release := make(chan struct{})
	restore := safefs.SetOsStatForTest(func(p string) (os.FileInfo, error) {
		if strings.HasSuffix(p, ".tar.zst") {
			return nil, &os.PathError{Op: "stat", Path: p, Err: syscall.EIO}
		}
		if p == dir {
			hung.Add(1)
			<-release
		}
		return os.Stat(p)
	})
	t.Cleanup(func() { close(release); time.Sleep(50 * time.Millisecond); restore() })
	assertListingStopped(t, s.List, s.reads.open, &hung, false)
}
