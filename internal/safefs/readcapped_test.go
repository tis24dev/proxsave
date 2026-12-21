package safefs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadAllCappedStopsAtLimit(t *testing.T) {
	if _, err := ReadAllCapped(strings.NewReader(strings.Repeat("a", 10)), 10); err != nil {
		t.Fatalf("exactly the limit must pass: %v", err)
	}
	r := &endless{}
	if _, err := ReadAllCapped(r, 10); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
	if r.read > 4096 {
		t.Fatalf("read %d bytes of an endless source for a limit of 10", r.read)
	}
}

type endless struct{ read int }

func (e *endless) Read(p []byte) (int, error) {
	n := min(len(p), 64)
	for i := range n {
		p[i] = 'x'
	}
	e.read += n
	return n, nil
}

func TestReadRegularCappedRefusals(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := ReadRegularCapped(good, 5); err != nil || string(data) != "hello" {
		t.Fatalf("good file: %q %v", data, err)
	}
	if _, err := ReadRegularCapped(good, 4); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("one byte over: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRegularCapped(link, 100); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("symlink: %v", err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan error, 1)
	go func() { _, err := ReadRegularCapped(fifo, 100); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRegular) {
			t.Fatalf("fifo: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked on a FIFO")
	}
}

func TestOpenRegularUnderRootRefusals(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := OpenRegularUnderRoot(good, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if f.Name() != good {
		t.Fatalf("name = %q", f.Name())
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("good", link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRegularUnderRoot(link, os.O_RDONLY, 0); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("a relative symlink in the same directory: %v", err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan error, 1)
	go func() { _, err := OpenRegularUnderRoot(fifo, os.O_RDONLY, 0); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRegular) {
			t.Fatalf("fifo: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked on a FIFO")
	}
	if _, err := OpenRegularUnderRoot(filepath.Join(dir, "missing"), os.O_RDONLY, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}
