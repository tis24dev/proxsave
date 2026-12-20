package safefs

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fdIsOpen asks the kernel whether the number still names an open descriptor.
func fdIsOpen(fd int) bool {
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	return errno == 0
}

func fdOfProcPath(t *testing.T, p string) int {
	t.Helper()
	fd, err := strconv.Atoi(strings.TrimPrefix(p, "/proc/self/fd/"))
	if err != nil {
		t.Fatalf("not a /proc/self/fd path: %q", p)
	}
	return fd
}

// letFinalizersRun collects what is unreachable and gives the finalizer goroutine time.
func letFinalizersRun() {
	for i := 0; i < 5; i++ {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
}

// A descriptor number taken from f.Fd() is good only while f is reachable: the finalizer of
// an *os.File closes the descriptor, and the number could be reused. Each helper must keep f
// until its syscall is done. The seam looks at the descriptor while the call is in flight.
func TestHeldHelpersKeepTheFileOpenDuringTheSyscall(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "f")
	if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := func(t *testing.T) *os.File {
		f, err := OpenHeldRegular(mustHeld(t, dir), "f", name)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	check := func(t *testing.T, fd int, open *bool) {
		letFinalizersRun()
		*open = fdIsOpen(fd)
	}
	t.Run("chown", func(t *testing.T) {
		var stillOpen bool
		prev := heldChown
		heldChown = func(p string, uid, gid int) error { check(t, fdOfProcPath(t, p), &stillOpen); return nil }
		t.Cleanup(func() { heldChown = prev })
		_ = ChownHeld(open(t), name, os.Getuid(), os.Getgid())
		if !stillOpen {
			t.Fatal("the descriptor was closed while chown was running")
		}
	})
	t.Run("chmod", func(t *testing.T) {
		var stillOpen bool
		prev := heldChmod
		heldChmod = func(p string, m uint32) error { check(t, fdOfProcPath(t, p), &stillOpen); return nil }
		t.Cleanup(func() { heldChmod = prev })
		_ = ChmodHeld(open(t), name, 0o600)
		if !stillOpen {
			t.Fatal("the descriptor was closed while chmod was running")
		}
	})
	t.Run("chtimes", func(t *testing.T) {
		var stillOpen bool
		prev := heldChtimes
		heldChtimes = func(p string, a, m time.Time) error { check(t, fdOfProcPath(t, p), &stillOpen); return nil }
		t.Cleanup(func() { heldChtimes = prev })
		_ = ChtimesHeld(open(t), name, time.Now(), time.Now())
		if !stillOpen {
			t.Fatal("the descriptor was closed while chtimes was running")
		}
	})
	t.Run("openat on the held directory", func(t *testing.T) {
		var stillOpen bool
		prev := heldRegularOpenat
		heldRegularOpenat = func(dirfd int, p string, flags int, mode uint32) (int, error) {
			check(t, dirfd, &stillOpen)
			return prev(dirfd, p, flags, mode)
		}
		t.Cleanup(func() { heldRegularOpenat = prev })
		held, err := OpenHeldDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		f, err := OpenHeldRegular(held, "f", name)
		if err == nil {
			_ = f.Close()
		}
		if !stillOpen {
			t.Fatal("the held directory was closed while openat was running")
		}
	})
}

func mustHeld(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := OpenHeldDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return f
}
