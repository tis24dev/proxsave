package storage

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// plantRetentionArchives writes n archives of host "h" with a sidecar and a checksum
// (retention only judges verified entries), oldest first, a day apart.
func plantRetentionArchives(t *testing.T, dir string, n int) []string {
	t.Helper()
	plantArchives(t, dir, n, false)
	var paths []string
	for i := 1; i <= n; i++ {
		a := filepath.Join(dir, "h-backup-2026010"+string(rune('0'+i))+"-000000.tar.zst")
		if err := os.WriteFile(a+".sha256", []byte("h  archive\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		when := time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC)
		if err := os.Chtimes(a, when, when); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, a)
	}
	return paths
}

// hangSidecarRead makes every manifest read hang until the test ends and counts them.
func hangSidecarRead(t *testing.T) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	exited := make(chan struct{}, 16)
	release := make(chan struct{})
	old := loadSidecarManifest
	loadSidecarManifest = func(string) (*backup.Manifest, error) {
		calls.Add(1)
		defer func() { exited <- struct{}{} }()
		<-release
		return nil, os.ErrNotExist
	}
	// The hung workers are abandoned: wait for them to return before the seam is restored.
	t.Cleanup(func() {
		close(release)
		for range int(calls.Load()) {
			<-exited
		}
		loadSidecarManifest = old
	})
	return &calls
}

func requireAllPresent(t *testing.T, paths []string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("retention deleted %s although its manifest was never inspected: %v", filepath.Base(p), err)
		}
	}
}

// A manifest read the bound abandoned closes the gate, and the archives after it were
// not inspected: retention must not judge them on a name and an mtime.
func TestLocalRetentionDeletesNothingItDidNotInspect(t *testing.T) {
	dir := t.TempDir()
	paths := plantRetentionArchives(t, dir, 4)
	calls := hangSidecarRead(t)
	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
	if err != nil {
		t.Fatal(err)
	}

	deleted, err := l.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err == nil || !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("ApplyRetention err = %v, want the timeout of the manifest read", err)
	}
	if deleted != 0 {
		t.Errorf("deleted = %d, want 0", deleted)
	}
	requireAllPresent(t, paths)
	if got := calls.Load(); got != 1 {
		t.Errorf("%d manifest reads hung, want 1", got)
	}
}

func TestLocalListReturnsTheStoppedGateInsteadOfFilenameMetadata(t *testing.T) {
	dir := t.TempDir()
	plantRetentionArchives(t, dir, 3)
	hangSidecarRead(t)
	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
	if err != nil {
		t.Fatal(err)
	}
	backups, err := l.List(context.Background())
	if !errors.Is(err, safefs.ErrTimeout) || backups != nil {
		t.Fatalf("List = %d backups, %v; want nil and the timeout", len(backups), err)
	}
	if stats, err := l.GetStats(context.Background()); !errors.Is(err, errReadsStopped) || stats != nil {
		t.Fatalf("GetStats = %v, %v; want errReadsStopped", stats, err)
	}
}

// The same on the secondary location, whose owners are read at retention time.
func TestSecondaryRetentionDeletesNothingItDidNotInspect(t *testing.T) {
	dir := t.TempDir()
	paths := plantRetentionArchives(t, dir, 4)
	calls := hangSidecarRead(t)
	s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
	if err != nil {
		t.Fatal(err)
	}

	deleted, err := s.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err == nil || !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("ApplyRetention err = %v, want the timeout of the manifest read", err)
	}
	if deleted != 0 {
		t.Errorf("deleted = %d, want 0", deleted)
	}
	requireAllPresent(t, paths)
	if got := calls.Load(); got != 1 {
		t.Errorf("%d manifest reads hung, want 1", got)
	}
}

func TestSecondaryStatsAndOwnedCountDoNotGuessAfterAStoppedRead(t *testing.T) {
	dir := t.TempDir()
	plantRetentionArchives(t, dir, 3)
	hangSidecarRead(t)
	s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
	if err != nil {
		t.Fatal(err)
	}
	if stats, err := s.GetStats(context.Background()); !errors.Is(err, safefs.ErrTimeout) || stats != nil {
		t.Fatalf("GetStats = %v, %v; want the timeout of the manifest read", stats, err)
	}
	if stats, err := s.GetStats(context.Background()); !errors.Is(err, errReadsStopped) || stats != nil {
		t.Fatalf("second GetStats = %v, %v; want errReadsStopped", stats, err)
	}
	listing, err := s.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := CountOwnedBackups(context.Background(), s, listing); ok {
		t.Error("CountOwnedBackups attributed archives that were not inspected")
	}
}

// A manifest that is simply not there is the one case the name stands in for.
func TestMissingManifestStillFallsBackToTheName(t *testing.T) {
	dir := t.TempDir()
	paths := plantRetentionArchives(t, dir, 3)
	for _, p := range paths {
		if err := os.Remove(p + ".metadata"); err != nil {
			t.Fatal(err)
		}
	}
	s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := s.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err != nil || deleted != 2 {
		t.Fatalf("ApplyRetention = %d, %v; want the two surplus archives of this host deleted by name", deleted, err)
	}
}

// plantForeignOldest makes the oldest of n archives name another host in its manifest.
func plantForeignOldest(t *testing.T, dir string, n int) []string {
	t.Helper()
	paths := plantRetentionArchives(t, dir, n)
	if err := os.WriteFile(paths[0]+".metadata", []byte(`{"hostname":"other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return paths
}

// Only a manifest that is truly missing lets the file name stand in for it. The oldest
// archive names another host: whatever stops its manifest from being read, retention must
// not claim it by its name and delete it.
func TestSecondaryRetentionDoesNotClaimByNameWhenTheManifestCannotBeRead(t *testing.T) {
	oldest := func(p string) bool { return strings.HasSuffix(p, "h-backup-20260101-000000.tar.zst.metadata") }
	cases := []struct {
		name  string
		setup func(t *testing.T, paths []string)
	}{
		{"timeout", func(t *testing.T, _ []string) {
			release := make(chan struct{})
			exited := make(chan struct{}, 1)
			old := loadSidecarManifest
			loadSidecarManifest = func(p string) (*backup.Manifest, error) {
				if oldest(p) {
					defer func() { exited <- struct{}{} }()
					<-release
				}
				return old(p)
			}
			t.Cleanup(func() { close(release); <-exited; loadSidecarManifest = old })
		}},
		{"eacces", func(t *testing.T, _ []string) {
			old := loadSidecarManifest
			loadSidecarManifest = func(p string) (*backup.Manifest, error) {
				if oldest(p) {
					return nil, &os.PathError{Op: "open", Path: p, Err: syscall.EACCES}
				}
				return old(p)
			}
			t.Cleanup(func() { loadSidecarManifest = old })
		}},
		{"parse", func(t *testing.T, paths []string) {
			// Truncated JSON that names another host: not a legacy manifest that names nobody.
			if err := os.WriteFile(paths[0]+".metadata", []byte(`{"hostname":"other"`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			paths := plantForeignOldest(t, dir, 3)
			tc.setup(t, paths)
			s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
			if err != nil {
				t.Fatal(err)
			}
			deleted, err := s.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
			if err == nil || deleted != 0 {
				t.Fatalf("ApplyRetention = %d, %v; want nothing deleted and the failure", deleted, err)
			}
			requireAllPresent(t, paths)
		})
	}

	// Control: a readable manifest of another host is left alone, this host's surplus goes.
	dir := t.TempDir()
	paths := plantForeignOldest(t, dir, 3)
	s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
	if err != nil {
		t.Fatal(err)
	}
	if deleted, err := s.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1}); err != nil || deleted != 1 {
		t.Fatalf("control ApplyRetention = %d, %v; want 1 and no error", deleted, err)
	}
	if _, err := os.Stat(paths[0]); err != nil {
		t.Fatalf("the other host's archive was deleted: %v", err)
	}
}

// manifestOwnerFromLocalArchive answers "no manifest" only for a manifest that is not there.
func TestManifestOwnerFallsBackOnlyForAMissingManifest(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "h-backup-20260101-000000.tar.zst")
	if err := os.WriteFile(archive, []byte("d"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// No sidecar at all: missing.
	if host, _, err := manifestOwnerFromLocalArchive(ctx, archive, time.Second, nil); host != "" || err != nil {
		t.Fatalf("missing sidecar = %q, %v; want empty and no error", host, err)
	}

	// The sidecar's stat fails for another reason.
	if err := os.WriteFile(archive+".metadata", []byte(`{"hostname":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := safefs.SetOsStatForTest(func(p string) (os.FileInfo, error) {
		if strings.HasSuffix(p, ".metadata") {
			return nil, &os.PathError{Op: "stat", Path: p, Err: syscall.EACCES}
		}
		return os.Stat(p)
	})
	_, _, err := manifestOwnerFromLocalArchive(ctx, archive, time.Second, nil)
	restore()
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("sidecar stat EACCES: err = %v, want it returned", err)
	}

	// A bundle whose manifest read fails, and one whose manifest is missing.
	bundle := archive + bundleSuffix
	old := readBundleManifest
	t.Cleanup(func() { readBundleManifest = old })
	readBundleManifest = func(string) (*backup.Manifest, error) { return nil, syscall.EACCES }
	if _, _, err := manifestOwnerFromLocalArchive(ctx, bundle, time.Second, nil); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("bundle EACCES: err = %v, want it returned", err)
	}
	readBundleManifest = func(string) (*backup.Manifest, error) { return nil, os.ErrNotExist }
	if host, _, err := manifestOwnerFromLocalArchive(ctx, bundle, time.Second, nil); host != "" || err != nil {
		t.Fatalf("bundle not found = %q, %v; want empty and no error", host, err)
	}
}

// The same truncated manifest, and an unreadable one, on the primary location.
func TestLocalRetentionDoesNotClaimByNameWhenTheSidecarCannotBeUsed(t *testing.T) {
	cases := map[string]func(t *testing.T, paths []string){
		"parse": func(t *testing.T, paths []string) {
			if err := os.WriteFile(paths[0]+".metadata", []byte(`{"hostname":"other"`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"eacces": func(t *testing.T, paths []string) {
			old := loadSidecarManifest
			loadSidecarManifest = func(p string) (*backup.Manifest, error) {
				if strings.HasSuffix(p, "h-backup-20260101-000000.tar.zst.metadata") {
					return nil, &os.PathError{Op: "open", Path: p, Err: syscall.EACCES}
				}
				return old(p)
			}
			t.Cleanup(func() { loadSidecarManifest = old })
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			paths := plantForeignOldest(t, dir, 3)
			setup(t, paths)
			l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
			if err != nil {
				t.Fatal(err)
			}
			deleted, err := l.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
			if err == nil || deleted != 0 {
				t.Fatalf("ApplyRetention = %d, %v; want nothing deleted and the failure", deleted, err)
			}
			requireAllPresent(t, paths)
		})
	}
}

// A bundle with no manifest entry has no manifest: the name stands in, as for a missing sidecar.
func TestBundleWithoutAManifestEntryIsAMissingManifest(t *testing.T) {
	dir := t.TempDir()
	bundle := filepath.Join(dir, "h-backup-20260101-000000.tar.zst"+bundleSuffix)
	writeBundleWithManifest(t, bundle, `{"hostname":"other"}`)
	other := filepath.Join(dir, "x-backup-20260101-000000.tar.zst"+bundleSuffix)
	if err := os.Rename(bundle, other); err != nil { // the entry inside is named after the old bundle
		t.Fatal(err)
	}
	if _, err := manifestFromBundle(other); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifestFromBundle err = %v, want it to wrap os.ErrNotExist", err)
	}
	if host, id, err := manifestOwnerFromLocalArchive(context.Background(), other, time.Second, nil); host != "" || id != "" || err != nil {
		t.Fatalf("owner = %q %q, %v; want the name to decide", host, id, err)
	}
}

// The causes the operator reads, in the lines they appear in.
func TestUnusableManifestCausesAreNamedInTheExistingLines(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, paths []string)
		want  string
	}{
		{"read", func(t *testing.T, _ []string) {
			old := loadSidecarManifest
			loadSidecarManifest = func(p string) (*backup.Manifest, error) {
				return nil, fmt.Errorf("failed to read manifest file: %w", &os.PathError{Op: "open", Path: p, Err: syscall.EACCES})
			}
			t.Cleanup(func() { loadSidecarManifest = old })
		}, "manifest h-backup-20260101-000000.tar.zst.metadata could not be read: permission denied"},
		{"parse", func(t *testing.T, paths []string) {
			if err := os.WriteFile(paths[0]+".metadata", []byte(`{"hostname":"other"`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "manifest h-backup-20260101-000000.tar.zst.metadata could not be parsed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			paths := plantForeignOldest(t, dir, 3)
			tc.setup(t, paths)
			var out bytes.Buffer
			logger := logging.New(types.LogLevelDebug, false)
			logger.SetOutput(&out)
			s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, logger, "h")
			if err != nil {
				t.Fatal(err)
			}
			// The newest archive is read first; only the oldest names the failure.
			if tc.name == "read" {
				// every sidecar fails the same way: the first one read is the newest
				tc.want = strings.Replace(tc.want, "20260101", "20260103", 1)
			}
			_, err = s.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
			if err == nil {
				t.Fatal("ApplyRetention succeeded")
			}
			if got := ErrorCause(err); got != tc.want {
				t.Fatalf("cause = %q, want %q", got, tc.want)
			}
			if !strings.Contains(out.String(), "  List failed: "+tc.want) {
				t.Fatalf("the List failed line is missing:\n%s", out.String())
			}
			if tc.name == "parse" {
				detail := strings.Index(out.String(), "failed to parse manifest as JSON")
				line := strings.Index(out.String(), "  List failed: ")
				if detail < 0 || detail > line {
					t.Fatalf("the parser detail must be a DEBUG line before the visible one:\n%s", out.String())
				}
			}
			t.Logf("captured:\n%s", out.String())
			if stats, err := s.GetStats(context.Background()); stats != nil || ErrorCause(err) != tc.want {
				t.Fatalf("GetStats cause = %q (%v), want %q", ErrorCause(err), err, tc.want)
			}
		})
	}
}

// A bundle is held to the rule a sidecar is: present and unusable fails the listing with the
// manifest named, and only an absent manifest (no entry in the bundle) lets the name stand in.
func TestLocalListIsStrictAboutBundleManifests(t *testing.T) {
	name := "h-backup-20260101-000000.tar.zst" + bundleSuffix
	plant := func(t *testing.T, body string) *LocalStorage {
		dir := t.TempDir()
		writeBundleWithManifest(t, filepath.Join(dir, name), body)
		l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	t.Run("broken JSON", func(t *testing.T) {
		_, err := plant(t, `{"hostname":"other"`).List(context.Background())
		if want := "manifest " + name + " could not be parsed"; err == nil || ErrorCause(err) != want {
			t.Fatalf("List err = %v, want %q", err, want)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		l := plant(t, `{"hostname":"h"}`)
		old := readBundleManifest
		readBundleManifest = func(p string) (*backup.Manifest, error) {
			return nil, &os.PathError{Op: "open", Path: p, Err: syscall.EACCES}
		}
		t.Cleanup(func() { readBundleManifest = old })
		_, err := l.List(context.Background())
		if want := "manifest " + name + " could not be read: permission denied"; err == nil || ErrorCause(err) != want {
			t.Fatalf("List err = %v, want %q", err, want)
		}
	})
	t.Run("valid", func(t *testing.T) {
		if got, err := plant(t, `{"hostname":"h"}`).List(context.Background()); err != nil || len(got) != 1 {
			t.Fatalf("List = %d, %v", len(got), err)
		}
	})
	t.Run("no manifest entry", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, name)
		writeBundleWithManifest(t, filepath.Join(dir, "x"+bundleSuffix), `{}`) // entry named after another bundle
		if err := os.Rename(filepath.Join(dir, "x"+bundleSuffix), path); err != nil {
			t.Fatal(err)
		}
		l, _ := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
		if got, err := l.List(context.Background()); err != nil || len(got) != 1 {
			t.Fatalf("List = %d, %v; want the bundle listed by its name", len(got), err)
		}
	})
}

// The secondary location reads the same bundle through the owner lookup, with the same causes.
func TestSecondaryOwnerLookupIsStrictAboutBundleManifests(t *testing.T) {
	name := "h-backup-20260101-000000.tar.zst" + bundleSuffix
	dir := t.TempDir()
	writeBundleWithManifest(t, filepath.Join(dir, name), `{"hostname":"other"`)
	_, _, err := manifestOwnerFromLocalArchive(context.Background(), filepath.Join(dir, name), time.Second, nil)
	if want := "manifest " + name + " could not be parsed"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

// wantTimeoutThenStopped runs a listing twice after a manifest read hung: the first one fails
// with the timeout of that read, the next with the closed gate.
func wantTimeoutThenStopped(t *testing.T, list func() error) {
	t.Helper()
	if err := list(); !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("first listing err = %v, want the timeout", err)
	}
	if err := list(); !errors.Is(err, errReadsStopped) {
		t.Fatalf("second listing err = %v, want errReadsStopped", err)
	}
}

// The candidate's own hung sidecar fails the listing too: the archive was not inspected, and
// its file name and mtime must not stand in for what the manifest would say. The archive that
// hangs is the last in glob order and, by its mtime, the oldest, so retention would take it first.
func TestLocalRetentionDeletesNothingWhenTheLastSidecarHangs(t *testing.T) {
	dir := t.TempDir()
	paths := plantRetentionArchives(t, dir, 3)
	if err := os.WriteFile(paths[2]+".metadata", []byte(`{"hostname":"other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	oldest := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(paths[2], oldest, oldest); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	exited := make(chan struct{}, 4)
	old := loadSidecarManifest
	loadSidecarManifest = func(p string) (*backup.Manifest, error) {
		if strings.HasSuffix(p, "h-backup-20260103-000000.tar.zst.metadata") {
			defer func() { exited <- struct{}{} }()
			<-release
		}
		return old(p)
	}
	hung := 0
	t.Cleanup(func() {
		close(release)
		for range hung {
			<-exited
		}
		loadSidecarManifest = old
	})
	hung = 1

	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := l.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err == nil || deleted != 0 || !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("ApplyRetention = %d, %v; want nothing deleted and the timeout", deleted, err)
	}
	requireAllPresent(t, paths)
}

func TestLocalListFailsWhenTheOnlySidecarHangs(t *testing.T) {
	dir := t.TempDir()
	plantRetentionArchives(t, dir, 1)
	hangSidecarRead(t)
	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := l.List(context.Background()); !errors.Is(err, safefs.ErrTimeout) || got != nil {
		t.Fatalf("List = %d backups, %v; want nil and the timeout", len(got), err)
	}
}

// The DEBUG line with the parser's own words precedes the visible cause on the primary location.
func TestLocalListLogsTheParserDetailBeforeTheCause(t *testing.T) {
	dir := t.TempDir()
	paths := plantRetentionArchives(t, dir, 1)
	if err := os.WriteFile(paths[0]+".metadata", []byte(`{"hostname":"other"`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&out)
	l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, logger, "h")
	if err != nil {
		t.Fatal(err)
	}
	_, err = l.List(context.Background())
	want := "manifest h-backup-20260101-000000.tar.zst.metadata could not be parsed"
	if ErrorCause(err) != want {
		t.Fatalf("cause = %q, want %q", ErrorCause(err), want)
	}
	detail := strings.Index(out.String(), "listing - h-backup-20260101-000000.tar.zst: failed to parse manifest as JSON")
	cause := strings.Index(out.String(), "not inspected: "+want)
	if detail < 0 || cause < 0 || detail > cause {
		t.Fatalf("the parser detail must be a DEBUG line before the cause:\n%s", out.String())
	}
}

// An empty manifest, one of NUL bytes and one naming no host are manifests that say nothing:
// the name decides, on the primary and on the secondary location, as it always has.
func TestAManifestThatNamesNobodyLeavesTheNameToDecide(t *testing.T) {
	contents := map[string]string{
		"empty":   "",
		"nul":     strings.Repeat("\x00", 64),
		"no host": `{}`,
	}
	for name, body := range contents {
		for _, loc := range []string{"local", "secondary"} {
			t.Run(name+"/"+loc, func(t *testing.T) {
				dir := t.TempDir()
				paths := plantRetentionArchives(t, dir, 3)
				if err := os.WriteFile(paths[0]+".metadata", []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				var deleted int
				var err error
				if loc == "local" {
					var l *LocalStorage
					if l, err = NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h"); err == nil {
						deleted, err = l.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
					}
				} else {
					var s *SecondaryStorage
					if s, err = NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h"); err == nil {
						deleted, err = s.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
					}
				}
				if err != nil || deleted != 2 {
					t.Fatalf("ApplyRetention = %d, %v; want the two surplus archives of this host deleted by name", deleted, err)
				}
			})
		}
	}
}

// A bundle that does not read, or whose manifest entry is too big, names the cause alone.
func TestBundleCausesAreBareOnBothLocations(t *testing.T) {
	name := "h-backup-20260101-000000.tar.zst" + bundleSuffix
	cases := []struct {
		name  string
		write func(t *testing.T, path string)
		want  string
	}{
		{"invalid tar", func(t *testing.T, path string) {
			if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 1024), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "manifest " + name + " could not be read: invalid tar header"},
		{"too large", func(t *testing.T, path string) {
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			tw := tar.NewWriter(f)
			size := int64(backup.MaxManifestBytes + 1)
			if err := tw.WriteHeader(&tar.Header{Name: strings.TrimSuffix(name, bundleSuffix) + ".metadata", Mode: 0o600, Size: size, Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(make([]byte, size)); err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
		}, "manifest " + name + " could not be read: larger than the allowed size (1048576 bytes)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.write(t, filepath.Join(dir, name))
			l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
			if err != nil {
				t.Fatal(err)
			}
			_, listErr := l.List(context.Background())
			_, _, ownerErr := manifestOwnerFromLocalArchive(context.Background(), filepath.Join(dir, name), time.Second, nil)
			for where, got := range map[string]error{"local List": listErr, "secondary owner lookup": ownerErr} {
				if got == nil || ErrorCause(got) != tc.want {
					t.Errorf("%s cause = %q (%v), want %q", where, ErrorCause(got), got, tc.want)
				}
			}
			t.Logf("local: %s", ErrorCause(listErr))
			t.Logf("secondary: %s", ErrorCause(ownerErr))
		})
	}
}

// A manifest entry inside a bundle that names nobody (empty, blanks, NUL bytes, no host, a legacy
// file) is read as a sidecar's is: the name decides, on the primary and the secondary location.
func TestBundleEntryThatNamesNobodyLeavesTheNameToDecide(t *testing.T) {
	for name, body := range map[string]string{
		"empty":  "",
		"nul":    string(make([]byte, 64)),
		"nohost": `{}`,
		"blanks": "   \n",
		"legacy": "HOSTNAME=h\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for i := 1; i <= 3; i++ {
				b := filepath.Join(dir, "h-backup-2026010"+string(rune('0'+i))+"-000000.tar.zst"+bundleSuffix)
				writeBundleWithManifest(t, b, `{"hostname":"h"}`)
				when := time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC)
				if err := os.Chtimes(b, when, when); err != nil {
					t.Fatal(err)
				}
			}
			odd := filepath.Join(dir, "h-backup-20251201-000000.tar.zst"+bundleSuffix)
			writeBundleWithManifest(t, odd, body)

			cfg := &config.Config{BackupPath: dir, SecondaryPath: dir, FsIoTimeoutSeconds: 2, BundleAssociatedFiles: true}
			l, err := NewLocalStorage(cfg, newTestLogger(), "h")
			if err != nil {
				t.Fatal(err)
			}
			if got, err := l.List(context.Background()); err != nil || len(got) != 4 {
				t.Fatalf("local List = %d, %v; want the four bundles", len(got), err)
			}
			s, err := NewSecondaryStorage(cfg, newTestLogger(), "h")
			if err != nil {
				t.Fatal(err)
			}
			listing, err := s.List(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if err := s.resolveRetentionOwners(context.Background(), listing); err != nil {
				t.Fatalf("secondary attribution: %v", err)
			}
		})
	}
}

// When the candidate's own manifest read times out, the line names the manifest; the pass after
// it finds the gate closed and says so.
func TestOwnTimeoutNamesTheManifest(t *testing.T) {
	check := func(t *testing.T, cause string) {
		t.Helper()
		if !strings.HasPrefix(cause, "manifest h-backup-") || !strings.HasSuffix(cause, ".tar.zst.metadata could not be read: timed out after 1s") {
			t.Fatalf("cause = %q", cause)
		}
	}
	for _, loc := range []string{"local", "secondary"} {
		t.Run(loc, func(t *testing.T) {
			dir := t.TempDir()
			plantRetentionArchives(t, dir, 2)
			hangSidecarRead(t)
			var out bytes.Buffer
			logger := logging.New(types.LogLevelDebug, false)
			logger.SetOutput(&out)
			var retention func() error
			if loc == "local" {
				l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, logger, "h")
				if err != nil {
					t.Fatal(err)
				}
				retention = func() error {
					_, err := l.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
					return err
				}
			} else {
				s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, logger, "h")
				if err != nil {
					t.Fatal(err)
				}
				retention = func() error {
					_, err := s.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
					return err
				}
			}
			err1 := retention()
			check(t, ErrorCause(err1))
			if !strings.Contains(out.String(), "  List failed: "+ErrorCause(err1)) {
				t.Fatalf("the List failed line is missing:\n%s", out.String())
			}
			if got := ErrorCause(retention()); got != "an earlier read of this location timed out" {
				t.Fatalf("second pass cause = %q", got)
			}
			t.Logf("first pass: %s", ErrorCause(err1))
		})
	}
}

// Retention checks the manifest gate itself, not only through what List and the owner
// lookup return: a gate an earlier pass of the run closed stops the pass even when
// nothing in this listing reached a manifest read.
func TestRetentionStopsOnAGateClosedEarlierInTheRun(t *testing.T) {
	timedOut := fmt.Errorf("manifest read: %w", safefs.ErrTimeout)
	for _, location := range []string{"local", "secondary"} {
		t.Run(location, func(t *testing.T) {
			dir := t.TempDir()
			var apply func() (int, error)
			var summary func() RetentionSummary
			if location == "local" {
				l, err := NewLocalStorage(&config.Config{BackupPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
				if err != nil {
					t.Fatal(err)
				}
				l.reads.note(timedOut)
				apply = func() (int, error) {
					return l.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
				}
				summary = l.LastRetentionSummary
			} else {
				s, err := NewSecondaryStorage(&config.Config{SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "h")
				if err != nil {
					t.Fatal(err)
				}
				s.reads.note(timedOut)
				apply = func() (int, error) {
					return s.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
				}
				summary = s.LastRetentionSummary
			}
			deleted, err := apply()
			if !errors.Is(err, errReadsStopped) || deleted != 0 {
				t.Fatalf("ApplyRetention = %d, %v; want 0 and errReadsStopped", deleted, err)
			}
			if summary().PassCompleted {
				t.Fatal("a pass stopped by the closed gate reported itself completed")
			}
		})
	}
}
