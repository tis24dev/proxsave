package safefs

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// heldFile holds a fresh regular file with O_PATH, as the lease wait does.
func heldFile(t *testing.T, data string) (*os.File, string) {
	t.Helper()
	dir := t.TempDir()
	name := filepath.Join(dir, "f")
	if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := OpenHeldRegular(mustHeld(t, dir), "f", name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, name
}

// The reopened file reads the inode held, carries the name it was given and closes on exec.
func TestReopenHeldOpensTheHeldInodeUnderItsName(t *testing.T) {
	held, name := heldFile(t, "data")
	// The name is swapped after the hold: the reopen must still reach the inode held.
	if err := os.Rename(name, name+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := reopenHeld(held, name, os.O_RDONLY|syscall.O_NOFOLLOW)
	if err != nil {
		t.Fatalf("reopenHeld: %v", err)
	}
	defer func() { _ = f.Close() }()
	if f.Name() != name {
		t.Fatalf("the file is named %q, want %q", f.Name(), name)
	}
	b := make([]byte, 8)
	if n, _ := f.Read(b); string(b[:n]) != "data" {
		t.Fatalf("read %q, want the held inode's %q", b[:n], "data")
	}
	fl, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFD, 0)
	if errno != 0 || fl&syscall.FD_CLOEXEC == 0 {
		t.Fatalf("the reopened descriptor has no FD_CLOEXEC (flags %d, errno %v)", fl, errno)
	}
}

// The flag reaches the open without O_NOFOLLOW (the /proc entry is a link to follow) and
// with O_CLOEXEC; the path is the /proc/self/fd entry of the held descriptor.
func TestReopenHeldFlags(t *testing.T) {
	held, name := heldFile(t, "x")
	var gotPath string
	var gotFlag int
	prev := heldReopen
	heldReopen = func(p string, flag int, perm uint32) (int, error) {
		gotPath, gotFlag = p, flag
		return syscall.Open(p, flag, perm)
	}
	t.Cleanup(func() { heldReopen = prev })
	f, err := reopenHeld(held, name, os.O_RDONLY|syscall.O_NOFOLLOW)
	if err != nil {
		t.Fatalf("reopenHeld: %v", err)
	}
	_ = f.Close()
	if gotPath != ProcFdPath(held.Fd()) {
		t.Fatalf("opened %q, want %q", gotPath, ProcFdPath(held.Fd()))
	}
	if gotFlag&syscall.O_NOFOLLOW != 0 {
		t.Fatal("O_NOFOLLOW reached the open of the /proc entry")
	}
	if gotFlag&syscall.O_CLOEXEC == 0 {
		t.Fatal("O_CLOEXEC is missing from the open")
	}
}

// An open interrupted by a signal is tried again, as os.OpenFile does.
func TestReopenHeldRetriesEINTR(t *testing.T) {
	held, name := heldFile(t, "x")
	calls := 0
	prev := heldReopen
	heldReopen = func(p string, flag int, perm uint32) (int, error) {
		calls++
		if calls < 3 {
			return -1, syscall.EINTR
		}
		return syscall.Open(p, flag, perm)
	}
	t.Cleanup(func() { heldReopen = prev })
	f, err := reopenHeld(held, name, os.O_RDONLY)
	if err != nil {
		t.Fatalf("reopenHeld: %v", err)
	}
	_ = f.Close()
	if calls != 3 {
		t.Fatalf("the open ran %d times, want 3", calls)
	}
}

// A failed open is a *os.PathError on the caller's name with the errno as it came.
func TestReopenHeldError(t *testing.T) {
	held, name := heldFile(t, "x")
	prev := heldReopen
	heldReopen = func(string, int, uint32) (int, error) { return -1, syscall.EACCES }
	t.Cleanup(func() { heldReopen = prev })
	f, err := reopenHeld(held, name, os.O_RDONLY)
	if f != nil {
		t.Fatal("a file came back with the error")
	}
	pe, ok := errors.AsType[*os.PathError](err)
	if !ok || pe.Op != "open" || pe.Path != name || !errors.Is(err, syscall.EACCES) {
		t.Fatalf("err = %#v, want open %s: EACCES", err, name)
	}
}

// The held descriptor stays open while the open runs: its number is only good while held is
// reachable.
func TestReopenHeldKeepsTheHeldFileOpenDuringTheOpen(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "f")
	if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not kept anywhere else (no cleanup holds it): only reopenHeld keeps it reachable.
	held, err := OpenHeldRegular(mustHeld(t, dir), "f", name)
	if err != nil {
		t.Fatal(err)
	}
	var stillOpen bool
	prev := heldReopen
	heldReopen = func(p string, flag int, perm uint32) (int, error) {
		letFinalizersRun()
		stillOpen = fdIsOpen(fdOfProcPath(t, p))
		return -1, syscall.EACCES
	}
	t.Cleanup(func() { heldReopen = prev })
	_, _ = reopenHeld(held, name, os.O_RDONLY)
	if !stillOpen {
		t.Fatal("the held descriptor was closed while the open was running")
	}
}

// The lease wait asks the caller's opener only for the entry itself: the reopen of the held
// inode is safefs's own and never hands the opener a /proc/self/fd path.
func TestLeaseWaitNeverPassesTheReopenToTheOpener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leased")
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	var names []string
	open := func(name string, flag int, perm os.FileMode) (*os.File, error) {
		names = append(names, name)
		if len(names) == 1 {
			return nil, &os.PathError{Op: "open", Path: name, Err: syscall.EAGAIN}
		}
		return os.OpenFile(name, flag, perm)
	}
	f, err := OpenRegularVia(open, path, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("OpenRegularVia after EAGAIN: %v", err)
	}
	defer func() { _ = f.Close() }()
	if len(names) != 2 || names[0] != path || names[1] != path {
		t.Fatalf("the opener was asked for %q, want the entry twice (open, then hold)", names)
	}
	b := make([]byte, 4)
	if n, _ := f.Read(b); string(b[:n]) != "data" {
		t.Fatalf("read %q", b[:n])
	}
}

// OpenRegularUnderRoot waits for a real lease like OpenRegular does.
func TestOpenRegularUnderRootWaitsForALease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leased")
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestOpenRegularLeaseHelper$")
	cmd.Env = append(os.Environ(), "SAFEFS_LEASE_FILE="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, _ := bufio.NewReader(out).ReadString('\n')
	if !strings.HasPrefix(line, "ready") {
		t.Skipf("a lease cannot be taken here: %q", line)
	}
	type result struct {
		f   *os.File
		err error
	}
	done := make(chan result, 1)
	go func() {
		f, err := OpenRegularUnderRoot(path, os.O_RDONLY, 0)
		done <- result{f, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("OpenRegularUnderRoot under a lease: %v", r.err)
		}
		defer func() { _ = r.f.Close() }()
		if r.f.Name() != path {
			t.Fatalf("the file is named %q, want %q", r.f.Name(), path)
		}
		b := make([]byte, 4)
		if n, _ := r.f.Read(b); string(b[:n]) != "data" {
			t.Fatalf("read %q", b[:n])
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the open never returned")
	}
}
