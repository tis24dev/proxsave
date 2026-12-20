package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/safefs"
)

func expiredStorageCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
	t.Cleanup(cancel)
	return ctx
}

// LocalStorage.DetectFilesystem bounds its MkdirAll; on timeout it returns a
// CRITICAL StorageError wrapping safefs.ErrTimeout (primary is critical).
func TestLocalDetectFilesystemTimeoutIsCritical(t *testing.T) {
	cfg := &config.Config{BackupPath: t.TempDir(), FsIoTimeoutSeconds: 30}
	l, err := NewLocalStorage(cfg, newTestLogger(), "")
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	_, err = l.DetectFilesystem(expiredStorageCtx(t))
	if !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("want safefs.ErrTimeout, got %v", err)
	}
	var se *StorageError
	if !errors.As(err, &se) || !se.IsCritical {
		t.Fatalf("want a critical StorageError, got %v", err)
	}
}

// SecondaryStorage.DetectFilesystem bounds its MkdirAll; on timeout it returns a
// NON-critical StorageError (secondary is best-effort).
func TestSecondaryDetectFilesystemTimeoutNonCritical(t *testing.T) {
	cfg := &config.Config{SecondaryEnabled: true, SecondaryPath: t.TempDir(), FsIoTimeoutSeconds: 30}
	s, err := NewSecondaryStorage(cfg, newTestLogger(), "")
	if err != nil {
		t.Fatalf("NewSecondaryStorage: %v", err)
	}
	_, err = s.DetectFilesystem(expiredStorageCtx(t))
	if !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("want safefs.ErrTimeout, got %v", err)
	}
	var se *StorageError
	if !errors.As(err, &se) || se.IsCritical {
		t.Fatalf("want a non-critical StorageError, got %v", err)
	}
}

// copyFile bounds its leaf ops: a source on a wedged mount (an open that never returns)
// makes the bounded open time out instead of hanging.
func TestSecondaryCopyFileLeafOpenTimeout(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	park := make(chan struct{})
	finished := make(chan struct{})
	prev := secondaryOpenSource
	// Release the abandoned worker and wait for it before restoring the seam, so its
	// read of the seam happens before the restore.
	t.Cleanup(func() {
		close(park)
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("timed out waiting for the abandoned open worker")
		}
		secondaryOpenSource = prev
	})
	secondaryOpenSource = func(string, int, os.FileMode) (*os.File, error) {
		<-park
		close(finished)
		return nil, errors.New("released")
	}

	cfg := &config.Config{SecondaryEnabled: true, SecondaryPath: dir, FsIoTimeoutSeconds: 1}
	s, err := NewSecondaryStorage(cfg, newTestLogger(), "")
	if err != nil {
		t.Fatalf("NewSecondaryStorage: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- s.copyFile(t.Context(), src, filepath.Join(dir, "dst"), nil) }()
	select {
	case err := <-done:
		if !errors.Is(err, safefs.ErrTimeout) {
			t.Fatalf("want safefs.ErrTimeout, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("copyFile hung on a wedged source mount")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "dst")); !os.IsNotExist(statErr) {
		t.Fatalf("dst must not exist after a timed-out copy; stat err = %v", statErr)
	}
}

// The fstat of the opened source is bounded like the stat it replaced: a worker that never
// returns makes the copy time out instead of hanging.
func TestSecondaryCopyFileSourceStatTimeout(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	park := make(chan struct{})
	finished := make(chan struct{})
	prev := secondaryStatSource
	t.Cleanup(func() {
		close(park)
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("timed out waiting for the abandoned stat worker")
		}
		secondaryStatSource = prev
	})
	secondaryStatSource = func(*os.File) (os.FileInfo, error) {
		<-park
		close(finished)
		return nil, errors.New("released")
	}
	cfg := &config.Config{SecondaryEnabled: true, SecondaryPath: dir, FsIoTimeoutSeconds: 1}
	s, err := NewSecondaryStorage(cfg, newTestLogger(), "")
	if err != nil {
		t.Fatalf("NewSecondaryStorage: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.copyFile(t.Context(), src, filepath.Join(dir, "dst"), nil) }()
	select {
	case err := <-done:
		if !errors.Is(err, safefs.ErrTimeout) {
			t.Fatalf("want safefs.ErrTimeout, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("copyFile hung on the fstat of the source")
	}
}

// A FIFO source no longer hangs the open: it is refused as not a regular file.
func TestSecondaryCopyFileFifoSourceIsRefused(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "src.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	cfg := &config.Config{SecondaryEnabled: true, SecondaryPath: dir, FsIoTimeoutSeconds: 1}
	s, err := NewSecondaryStorage(cfg, newTestLogger(), "")
	if err != nil {
		t.Fatalf("NewSecondaryStorage: %v", err)
	}
	if err := s.copyFile(t.Context(), fifo, filepath.Join(dir, "dst"), nil); !errors.Is(err, safefs.ErrNotRegular) {
		t.Fatalf("want safefs.ErrNotRegular, got %v", err)
	}
}

// A healthy copy still works with the bounded leaf ops in place.
func TestSecondaryCopyFileHealthy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("payload"), 0o640); err != nil {
		t.Fatalf("write src: %v", err)
	}
	cfg := &config.Config{SecondaryEnabled: true, SecondaryPath: dir, FsIoTimeoutSeconds: 30}
	s, err := NewSecondaryStorage(cfg, newTestLogger(), "")
	if err != nil {
		t.Fatalf("NewSecondaryStorage: %v", err)
	}
	dst := filepath.Join(dir, "dst")
	if err := s.copyFile(context.Background(), src, dst, nil); err != nil {
		t.Fatalf("copyFile: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "payload" {
		t.Fatalf("dst content = %q, err = %v; want \"payload\"", data, err)
	}
}
