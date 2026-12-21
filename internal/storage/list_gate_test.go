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

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// listFunc is List of either location, so the same cases run on both.
type listFunc func(context.Context) ([]*types.BackupMetadata, error)

func listingGateCases(t *testing.T, dir string) map[string]listFunc {
	t.Helper()
	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]listFunc{"local": l.List, "secondary": s.List}
}

// After a listing abandoned a stat of an archive, the next listings of the same
// location return that error at once and do not stat the archive again: each repeat
// would park one more worker on the shared limiter.
func TestListDoesNotRepeatAnAbandonedArchiveStat(t *testing.T) {
	for name := range listingGateCases(t, t.TempDir()) {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			plantArchives(t, dir, 3, false)
			list := listingGateCases(t, dir)[name]
			calls := hangStat(t, ".tar.zst")

			_, first := list(context.Background())
			if first == nil || !errors.Is(first, safefs.ErrTimeout) {
				t.Fatalf("first list err = %v, want the abandoned stat", first)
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
			if got := calls.Load(); got != 1 {
				t.Fatalf("%d archive stats hung, want 1", got)
			}
		})
	}
}

// A hung sidecar closes the manifest gate and nothing else: it must not stop the listing.
func TestAHungSidecarDoesNotStopTheListing(t *testing.T) {
	var g readGate
	g.note(&safefs.TimeoutError{Op: "stat", Path: "x.metadata", Timeout: time.Second})
	if g.open() {
		t.Fatal("the manifest gate stayed open after an abandoned read")
	}
	if err := g.listingStopped(); err != nil {
		t.Fatalf("a hung sidecar stopped the listing: %v", err)
	}

	dir := t.TempDir()
	plantArchives(t, dir, 2, false)
	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	hangStat(t, ".metadata")
	// The archive whose sidecar hangs is not inspected, so the listing fails with the timeout;
	// the manifest gate (not the listing's) then fails every later listing.
	if _, err := l.List(context.Background()); !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("list with a hung sidecar and 2 archives: err = %v, want the timeout", err)
	}
	if _, err := l.List(context.Background()); !errors.Is(err, errReadsStopped) {
		t.Fatalf("second list: err = %v, want errReadsStopped", err)
	}
	if l.reads.open() {
		t.Fatal("the manifest gate stayed open after the hung sidecar")
	}
	if err := l.reads.listingStopped(); err != nil {
		t.Fatalf("a hung sidecar stopped the listing: %v", err)
	}
}

// A cancelled context is the run ending, not a path that stopped answering.
func TestACancelledListingDoesNotStopTheNextOne(t *testing.T) {
	var g readGate
	g.noteListing(context.Canceled)
	if err := g.listingStopped(); err != nil {
		t.Fatalf("a cancelled context stopped the listing: %v", err)
	}
}

// With bundling on, the probe for a bundle beside each archive is a stat of its own: once the
// listing stopped it must not run either, on either location.
func TestStoppedListingDoesNotProbeForBundles(t *testing.T) {
	for _, name := range []string{"local", "secondary"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			plantArchives(t, dir, 3, false)
			l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1, BundleAssociatedFiles: true}, newTestLogger(), "")
			if err != nil {
				t.Fatal(err)
			}
			s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1, BundleAssociatedFiles: true}, newTestLogger(), "")
			if err != nil {
				t.Fatal(err)
			}
			list := map[string]listFunc{"local": l.List, "secondary": s.List}[name]

			var hung, archives atomic.Int32
			release := make(chan struct{})
			restore := safefs.SetOsStatForTest(func(p string) (os.FileInfo, error) {
				switch {
				case strings.HasSuffix(p, ".tar.zst") && archives.Add(1) == 1,
					strings.HasSuffix(p, ".bundle.tar") && archives.Load() > 0:
					hung.Add(1)
					<-release
				}
				return os.Stat(p)
			})
			t.Cleanup(func() { close(release); time.Sleep(50 * time.Millisecond); restore() })

			for i := 1; i <= 3; i++ {
				if _, err := list(context.Background()); !errors.Is(err, safefs.ErrTimeout) {
					t.Fatalf("list %d err = %v, want the abandoned stat", i, err)
				}
			}
			if got := hung.Load(); got != 1 {
				t.Fatalf("%d stats hung over 3 listings, want 1", got)
			}
		})
	}
}

// The cause the operator reads in "List failed", "Read failed" and the startup statistics
// line, and the only way the gate it names gets closed.
func TestStoppedReadsCauseIsATimeout(t *testing.T) {
	if got := errReadsStopped.Error(); got != "an earlier read of this location timed out" {
		t.Fatalf("errReadsStopped = %q", got)
	}
	var g readGate
	g.note(os.ErrNotExist)
	g.note(context.Canceled)
	g.note(&os.PathError{Op: "open", Path: "x", Err: os.ErrPermission})
	if !g.open() {
		t.Fatal("a read that did not time out closed the gate")
	}
	g.note(&safefs.TimeoutError{Op: "stat", Path: "x", Timeout: time.Second})
	if g.open() {
		t.Fatal("a timed out read left the gate open")
	}
}

// After an abandoned archive stat nothing is read again, the directory included: with the
// archives gone a later List still returns the saved error.
func TestListingGateIsCheckedBeforeAnyDirectoryRead(t *testing.T) {
	for name := range listingGateCases(t, t.TempDir()) {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			plantArchives(t, dir, 3, false)
			list := listingGateCases(t, dir)[name]
			hangStat(t, ".tar.zst")
			_, first := list(context.Background())
			if first == nil {
				t.Fatal("the first listing did not fail")
			}
			ents, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range ents {
				if strings.HasSuffix(e.Name(), ".tar.zst") {
					if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
						t.Fatal(err)
					}
				}
			}
			got, err := list(context.Background())
			if err == nil || err.Error() != first.Error() || got != nil {
				t.Fatalf("later list = %d backups, %v; want nil and %v", len(got), err, first)
			}
		})
	}
}

// A hung stat of the bundle that may sit beside an archive is abandoned like the archive's
// own: the first listing returns that error, the next ones return it at once and do not
// stat the bundle again.
func TestListDoesNotRepeatAnAbandonedBundleStat(t *testing.T) {
	for _, name := range []string{"local", "secondary"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			plantArchives(t, dir, 3, false)
			l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1, BundleAssociatedFiles: true}, newTestLogger(), "")
			if err != nil {
				t.Fatal(err)
			}
			s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1, BundleAssociatedFiles: true}, newTestLogger(), "")
			if err != nil {
				t.Fatal(err)
			}
			list := map[string]listFunc{"local": l.List, "secondary": s.List}[name]

			var bundles atomic.Int32
			release := make(chan struct{})
			restore := safefs.SetOsStatForTest(func(p string) (os.FileInfo, error) {
				if strings.HasSuffix(p, ".bundle.tar") {
					bundles.Add(1)
					<-release
				}
				return os.Stat(p)
			})
			t.Cleanup(func() { close(release); time.Sleep(50 * time.Millisecond); restore() })

			_, first := list(context.Background())
			if first == nil || !errors.Is(first, safefs.ErrTimeout) {
				t.Fatalf("first list err = %v, want the abandoned bundle stat", first)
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
			if got := bundles.Load(); got != 1 {
				t.Fatalf("%d bundle stats hung, want 1", got)
			}
		})
	}
}

// A stat of the listing that its bound abandoned stops the listing and nothing else: the
// manifest gate, which governs the manifest reads, stays open, on both stats the local
// listing makes (the archive and the bundle beside it), as on the secondary listing.
func TestAnAbandonedListingStatLeavesTheManifestGateOpen(t *testing.T) {
	for _, suffix := range []string{".tar.zst", ".bundle.tar"} {
		t.Run(suffix, func(t *testing.T) {
			dir := t.TempDir()
			plantArchives(t, dir, 2, false)
			cfg := &config.Config{BackupPath: dir, SecondaryPath: dir, FsIoTimeoutSeconds: 1, BundleAssociatedFiles: true}
			l, err := NewLocalStorage(cfg, newTestLogger(), "")
			if err != nil {
				t.Fatal(err)
			}
			s, err := NewSecondaryStorage(cfg, newTestLogger(), "")
			if err != nil {
				t.Fatal(err)
			}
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

			if _, err := l.List(context.Background()); !errors.Is(err, safefs.ErrTimeout) {
				t.Fatalf("local List err = %v, want the abandoned stat", err)
			}
			if _, err := s.List(context.Background()); !errors.Is(err, safefs.ErrTimeout) {
				t.Fatalf("secondary List err = %v, want the abandoned stat", err)
			}
			if l.reads.listingStopped() == nil || s.reads.listingStopped() == nil {
				t.Fatal("the abandoned stat did not stop the listing")
			}
			if !l.reads.open() || !s.reads.open() {
				t.Fatalf("an abandoned stat of the listing closed the manifest gate (local open=%v, secondary open=%v)", l.reads.open(), s.reads.open())
			}
		})
	}
}
