package storage

import (
	"bytes"
	"context"
	"errors"
	"github.com/tis24dev/proxsave/internal/logging"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// BACKUP_PATH may be on a share another host writes: a sidecar replaced there by a symlink
// to a local file must not be copied or uploaded as if it were the sidecar.
func plantSidecarLink(t *testing.T, archive string) string {
	t.Helper()
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := archive + ".metadata.sha256"
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func TestSecondaryStoreDoesNotCopyASymlinkedSidecar(t *testing.T) {
	srcDir := t.TempDir()
	destDir := t.TempDir()
	archive, _ := writeBackupSet(t, srcDir, false)
	link := plantSidecarLink(t, archive)

	cfg := &config.Config{SecondaryEnabled: true, SecondaryPath: destDir}
	s, err := NewSecondaryStorage(cfg, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	s.fsInfo = &FilesystemInfo{Path: destDir, Type: FilesystemExt4}
	if err := s.Store(context.Background(), archive, &types.BackupMetadata{}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(destDir, filepath.Base(link))); !os.IsNotExist(err) {
		t.Fatalf("the symlinked sidecar was copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, filepath.Base(archive))); err != nil {
		t.Fatalf("the archive must still be stored: %v", err)
	}
}

func TestSecondaryCopyFileRefusesASymlinkSource(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "src")
	if err := os.Symlink(secret, src); err != nil {
		t.Fatal(err)
	}
	s, err := NewSecondaryStorage(&config.Config{SecondaryEnabled: true, SecondaryPath: t.TempDir()}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "out")
	if err := s.copyFile(context.Background(), src, dest, nil); err == nil {
		t.Fatal("copyFile followed a symlink source")
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("dest exists: %v", err)
	}
}

func TestCloudStoreDoesNotUploadASymlinkedSidecar(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	link := plantSidecarLink(t, archive)
	if err := cs.Store(context.Background(), archive, nil); err != nil {
		t.Fatalf("Store: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, filepath.Base(link))); !os.IsNotExist(err) {
		t.Fatalf("the symlinked sidecar was uploaded: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.Base(archive))); err != nil {
		t.Fatalf("the archive must still be uploaded: %v", err)
	}
}

// A sidecar that is not a regular file is left out before the copy is tried: it is not a
// failed sidecar, so the run reports no sidecar problem for it.
func TestSecondaryStoreSkipsASymlinkedSidecarWithoutReportingAFailure(t *testing.T) {
	srcDir := t.TempDir()
	destDir := t.TempDir()
	archive, _ := writeBackupSet(t, srcDir, false)
	plantSidecarLink(t, archive)

	var out bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&out)
	cfg := &config.Config{SecondaryEnabled: true, SecondaryPath: destDir}
	s, err := NewSecondaryStorage(cfg, logger, "")
	if err != nil {
		t.Fatal(err)
	}
	s.fsInfo = &FilesystemInfo{Path: destDir, Type: FilesystemExt4}
	if err := s.Store(context.Background(), archive, &types.BackupMetadata{}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	if strings.Contains(out.String(), "Sidecar failed") {
		t.Fatalf("a skipped sidecar was reported as failed:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "skipping sidecar "+filepath.Base(archive)+".metadata.sha256: not a regular file") {
		t.Fatalf("the skip is not in the DEBUG evidence:\n%s", out.String())
	}
}

// The mode and the times of the copy are set on the temp file's descriptor: a share writer
// that renames a symlink over the temp name during the copy must not get the file it names
// chmodded or touched.
func TestSecondaryCopyFileMirrorsModeAndTimeOnTheTempDescriptor(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(victim, old, old); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("payload"), 0o640); err != nil {
		t.Fatal(err)
	}
	srcTime := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := os.Chtimes(src, srcTime, srcTime); err != nil {
		t.Fatal(err)
	}
	restore := swapTempForSymlinkBeforeModeStep(t, dir, victim)
	t.Cleanup(restore)

	s, err := NewSecondaryStorage(&config.Config{SecondaryEnabled: true, SecondaryPath: dir}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	s.fsInfo = &FilesystemInfo{Path: dir, Type: FilesystemExt4}
	dest := filepath.Join(dir, "out")
	// The swap rides the rename into place: the copy is either refused for it, or what
	// sits at the destination is the regular file with the payload, never the link.
	if err := s.copyFile(context.Background(), src, dest, nil); err != nil {
		if !errors.Is(err, errDestinationReplaced) {
			t.Fatalf("copyFile: %v", err)
		}
	} else {
		if fi, err := os.Lstat(dest); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("the copy was reported as done but the destination is not a regular file: %v (%v)", fi, err)
		}
		if b, _ := os.ReadFile(dest); string(b) != "payload" {
			t.Fatalf("the destination holds %q, want the payload", b)
		}
	}
	if fi, err := os.Stat(victim); err != nil || fi.Mode().Perm() != 0o644 || !fi.ModTime().Equal(old) {
		t.Fatalf("the file behind the planted link was touched: mode %v mtime %v (%v)", fi.Mode().Perm(), fi.ModTime(), err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("victim content %q", b)
	}
}

// Without a swap the copy gets the source's mode and modification time, as before.
func TestSecondaryCopyFileMirrorsModeAndTime(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("payload"), 0o640); err != nil {
		t.Fatal(err)
	}
	srcTime := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := os.Chtimes(src, srcTime, srcTime); err != nil {
		t.Fatal(err)
	}
	s, err := NewSecondaryStorage(&config.Config{SecondaryEnabled: true, SecondaryPath: dir}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	s.fsInfo = &FilesystemInfo{Path: dir, Type: FilesystemExt4}
	dest := filepath.Join(dir, "out")
	if err := s.copyFile(context.Background(), src, dest, nil); err != nil {
		t.Fatalf("copyFile: %v", err)
	}
	if fi, err := os.Stat(dest); err != nil || fi.Mode().Perm() != 0o640 || !fi.ModTime().Equal(srcTime) {
		t.Fatalf("the copy has mode %v mtime %v (%v), want 0640 and the source time", fi.Mode().Perm(), fi.ModTime(), err)
	}
}

// swapTempForSymlinkBeforeModeStep makes the chmod seam first replace the temp file in dir by a
// symlink to victim (the rename a share writer does), then run the real chmod by name.
func swapTempForSymlinkBeforeModeStep(t *testing.T, dir, victim string) (restore func()) {
	t.Helper()
	prev := secondaryFchmod
	secondaryFchmod = func(f *os.File, mode os.FileMode) error {
		path := f.Name()
		if filepath.Dir(path) == dir && strings.HasPrefix(filepath.Base(path), ".tmp-") {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(victim, path); err != nil {
				t.Error(err)
			}
		}
		return prev(f, mode)
	}
	return func() { secondaryFchmod = prev }
}

// The planted symlink that rode the rename is what the copy reports, with the exact cause.
func TestSecondaryCopyFileRefusesADestinationThatWasReplaced(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("payload"), 0o640); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(swapTempForSymlinkBeforeModeStep(t, dir, victim))

	s, err := NewSecondaryStorage(&config.Config{SecondaryEnabled: true, SecondaryPath: dir}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	s.fsInfo = &FilesystemInfo{Path: dir, Type: FilesystemExt4}
	err = s.copyFile(context.Background(), src, filepath.Join(dir, "out"), nil)
	if err == nil || err.Error() != "destination was replaced during the copy" {
		t.Fatalf("copyFile err = %v, want the destination replaced cause", err)
	}
}

// A regular file put under the temp name is not a symlink, and only its identity tells it
// from the file this copy wrote.
func TestSecondaryCopyFileRefusesADifferentRegularFileAtTheDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("payload"), 0o640); err != nil {
		t.Fatal(err)
	}
	prev := secondaryFchmod
	secondaryFchmod = func(f *os.File, mode os.FileMode) error {
		path := f.Name()
		if filepath.Dir(path) == dir && strings.HasPrefix(filepath.Base(path), ".tmp-") {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
			if err := os.WriteFile(path, []byte("forged"), 0o600); err != nil {
				t.Error(err)
			}
		}
		return prev(f, mode)
	}
	t.Cleanup(func() { secondaryFchmod = prev })

	s, err := NewSecondaryStorage(&config.Config{SecondaryEnabled: true, SecondaryPath: dir}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	s.fsInfo = &FilesystemInfo{Path: dir, Type: FilesystemExt4}
	err = s.copyFile(context.Background(), src, filepath.Join(dir, "out"), nil)
	if !errors.Is(err, errDestinationReplaced) {
		t.Fatalf("copyFile err = %v, want the destination replaced cause", err)
	}
}

func newCopyFixture(t *testing.T) (s *SecondaryStorage, src, dest string) {
	t.Helper()
	dir := t.TempDir()
	src = filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("payload"), 0o640); err != nil {
		t.Fatal(err)
	}
	s, err := NewSecondaryStorage(&config.Config{SecondaryEnabled: true, SecondaryPath: dir, FsIoTimeoutSeconds: 1}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	s.fsInfo = &FilesystemInfo{Path: dir, Type: FilesystemExt4}
	return s, src, filepath.Join(dir, "out")
}

// A destination that is gone after the rename was replaced; any other failure of the check
// leaves the copy unconfirmed and is the cause of its failure.
func TestSecondaryCopyFileLstatFailureAfterTheRename(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		replaced bool
	}{
		{"gone", &os.PathError{Op: "lstat", Path: "out", Err: syscall.ENOENT}, true},
		{"timeout", &safefs.TimeoutError{Op: "lstat", Path: "out", Timeout: time.Second}, false},
		{"io", &os.PathError{Op: "lstat", Path: "out", Err: syscall.EIO}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, src, dest := newCopyFixture(t)
			prev := secondaryLstatDest
			secondaryLstatDest = func(context.Context, string, time.Duration) (os.FileInfo, error) { return nil, tc.err }
			t.Cleanup(func() { secondaryLstatDest = prev })
			err := s.copyFile(context.Background(), src, dest, nil)
			if tc.replaced {
				if !errors.Is(err, errDestinationReplaced) {
					t.Fatalf("err = %v, want the destination replaced cause", err)
				}
				return
			}
			if err == nil || errors.Is(err, errDestinationReplaced) || !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want the lstat error itself as cause", err)
			}
		})
	}
}

// The temp stat that fails while a chmod/chtimes worker was abandoned must not close the
// descriptor that worker still holds.
func TestSecondaryCopyFileStatFailureDoesNotCloseADescriptorAnAbandonedWorkerHolds(t *testing.T) {
	s, src, dest := newCopyFixture(t)
	release, exited := make(chan struct{}), make(chan struct{})
	var parked, closedWhileParked atomic.Bool
	prevHook := secondaryWorkerHook
	secondaryWorkerHook = func(op string, f *os.File) {
		switch op {
		case "chtimes":
			parked.Store(true)
			<-release
			parked.Store(false)
			close(exited)
		case "close":
			if parked.Load() {
				closedWhileParked.Store(true)
			}
		}
	}
	prevStat := secondaryStatTemp
	secondaryStatTemp = func(*os.File) (os.FileInfo, error) { return nil, syscall.EIO }
	t.Cleanup(func() {
		close(release)
		<-exited // the abandoned worker has returned: nothing reads the seams any more
		secondaryWorkerHook, secondaryStatTemp = prevHook, prevStat
	})

	err := s.copyFile(context.Background(), src, dest, nil)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("err = %v, want the stat error", err)
	}
	if closedWhileParked.Load() {
		t.Fatal("the descriptor was closed while the abandoned chtimes worker still held it")
	}
}

// A temp stat that is itself abandoned leaves a worker on the descriptor: it is not closed under it.
func TestSecondaryCopyFileAbandonedTempStatDoesNotCloseTheDescriptor(t *testing.T) {
	s, src, dest := newCopyFixture(t)
	release, exited := make(chan struct{}), make(chan struct{})
	var parked, closedWhileParked atomic.Bool
	prevHook, prevStat := secondaryWorkerHook, secondaryStatTemp
	secondaryWorkerHook = func(op string, _ *os.File) {
		if op == "close" && parked.Load() {
			closedWhileParked.Store(true)
		}
	}
	secondaryStatTemp = func(f *os.File) (os.FileInfo, error) {
		parked.Store(true)
		<-release
		parked.Store(false)
		close(exited)
		return f.Stat()
	}
	t.Cleanup(func() {
		close(release)
		<-exited
		secondaryWorkerHook, secondaryStatTemp = prevHook, prevStat
	})

	err := s.copyFile(context.Background(), src, dest, nil)
	if !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("err = %v, want the timeout of the stat", err)
	}
	if closedWhileParked.Load() {
		t.Fatal("the descriptor was closed while the abandoned stat worker still held it")
	}
}
