package orchestrator

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
)

// stuckTempFS blocks MkdirTemp or RemoveAll until park is closed, like a call on a dead mount.
type stuckTempFS struct {
	osFS
	blockMkdirTemp, blockRemoveAll bool
	park                           chan struct{}
}

func (f *stuckTempFS) MkdirTemp(dir, pattern string) (string, error) {
	if f.blockMkdirTemp {
		<-f.park
		return "", errBlockReleased
	}
	return f.osFS.MkdirTemp(dir, pattern)
}

func (f *stuckTempFS) RemoveAll(path string) error {
	if f.blockRemoveAll {
		<-f.park
		return errBlockReleased
	}
	return f.osFS.RemoveAll(path)
}

func openedLogSource(t *testing.T, fs FS, timeout time.Duration) *dispatchSource {
	t.Helper()
	src := filepath.Join(t.TempDir(), "backup.log")
	if err := os.WriteFile(src, []byte("logdata"), 0o640); err != nil {
		t.Fatal(err)
	}
	s := newDispatchSource(fs, src, timeout)
	if err := s.open(); err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(s.close)
	return s
}

func runWithWatchdog(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s hung on a dead mount", what)
	}
}

func TestPrivateCopyMkdirTempIsBoundedByTheTimeout(t *testing.T) {
	park := make(chan struct{})
	t.Cleanup(func() { close(park) })
	s := openedLogSource(t, &stuckTempFS{blockMkdirTemp: true, park: park}, 200*time.Millisecond)

	var err error
	runWithWatchdog(t, "privateCopy", func() { _, _, err = s.privateCopy() })
	if !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("err = %v, want a timeout", err)
	}
	// The timeout names the folder the directory is made in, not the log's own share.
	if !strings.Contains(err.Error(), os.TempDir()) || strings.Contains(err.Error(), s.path) {
		t.Fatalf("err = %v, want it to name %s and not the log %s", err, os.TempDir(), s.path)
	}
}

func TestPrivateCopyCleanupIsBoundedByTheTimeout(t *testing.T) {
	park := make(chan struct{})
	t.Cleanup(func() { close(park) })
	fs := &stuckTempFS{park: park}
	s := openedLogSource(t, fs, 200*time.Millisecond)

	path, cleanup, err := s.privateCopy()
	if err != nil {
		t.Fatalf("privateCopy: %v", err)
	}
	fs.blockRemoveAll = true
	runWithWatchdog(t, "cleanup", cleanup)
	// The removal was abandoned, so the directory is still there; remove it here.
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateCopyZeroTimeoutStillWorks(t *testing.T) {
	s := openedLogSource(t, osFS{}, 0)
	path, cleanup, err := s.privateCopy()
	if err != nil {
		t.Fatalf("privateCopy: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "logdata" {
		t.Fatalf("copy holds %q", b)
	}
	cleanup()
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("directory not removed: %v", err)
	}
}
