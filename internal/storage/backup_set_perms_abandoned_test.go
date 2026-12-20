package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
)

// A chown that timed out may still run against /proc/self/fd/<n> in its worker: the
// descriptor is not closed then (closing would free the number for another open), and the
// caller is told the operation was abandoned.
func TestSetPermissionsAtKeepsTheDescriptorOfAnAbandonedChown(t *testing.T) {
	dest := t.TempDir()
	file := filepath.Join(dest, "pve1-backup-20261002-101010.tar.xz")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, err := safefs.OpenHeldDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()

	park := make(chan struct{})
	finished := make(chan struct{})
	var held atomic.Pointer[os.File]
	prev := heldChown
	t.Cleanup(func() {
		close(park)
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("timed out waiting for the abandoned chown worker")
		}
		heldChown = prev
	})
	heldChown = func(f *os.File, path string, uid, gid int) error {
		held.Store(f)
		<-park
		close(finished)
		return errors.New("released")
	}

	d := NewFilesystemDetector(newTestLogger(), WithIOTimeout(200*time.Millisecond))
	info := &FilesystemInfo{Type: FilesystemExt4, SupportsOwnership: true}
	err = d.SetPermissionsAt(context.Background(), dir, filepath.Base(file), file, os.Getuid(), os.Getgid(), 0o600, info)
	if !safefs.IsAbandoned(err) {
		t.Fatalf("err = %v, want an abandoned operation", err)
	}
	if f := held.Load(); f == nil || f.Fd() == ^uintptr(0) {
		t.Fatal("the descriptor an abandoned chown still uses was closed")
	}
}
