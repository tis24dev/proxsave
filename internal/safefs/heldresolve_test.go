package safefs

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

type openatCall struct {
	name  string
	flags int
}

func recordOpenat(t *testing.T) *[]openatCall {
	t.Helper()
	var calls []openatCall
	prev := heldOpenat
	t.Cleanup(func() { heldOpenat = prev })
	heldOpenat = func(fd int, name string, flags int, mode uint32) (int, error) {
		calls = append(calls, openatCall{name, flags})
		return prev(fd, name, flags, mode)
	}
	return &calls
}

// An automount point that has not been triggered yet is only mounted by a lookup that is
// not O_PATH: every directory component must be tried with a real O_RDONLY|O_DIRECTORY
// open first. The automount itself is proven live, not here.
func TestResolveHeldDirOpensDirectoriesForReading(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "a", "b")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	calls := recordOpenat(t)
	h, err := ResolveHeldDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if len(*calls) == 0 {
		t.Fatal("no openat recorded")
	}
	first := map[string]int{}
	for _, c := range *calls {
		if _, ok := first[c.name]; !ok {
			first[c.name] = c.flags
		}
	}
	for _, name := range []string{"a", "b"} {
		f := first[name]
		if f&syscall.O_DIRECTORY == 0 || f&syscall.O_NOFOLLOW == 0 || f&oPath != 0 {
			t.Errorf("first open of %q used flags %#x, want O_RDONLY|O_DIRECTORY|O_NOFOLLOW without O_PATH", name, f)
		}
	}
}

// A symlink component fails the directory open (ELOOP/ENOTDIR) and is read through the
// O_PATH branch, then spliced.
func TestResolveHeldDirFollowsASymlinkComponent(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	h, err := ResolveHeldDir(link)
	if err != nil {
		t.Fatalf("ResolveHeldDir: %v", err)
	}
	defer h.Close()
	want, _ := filepath.EvalSymlinks(real)
	if h.Real != want {
		t.Fatalf("real = %q, want %q", h.Real, want)
	}
}

// A directory the caller may search but not read cannot be opened for reading: the
// resolution falls back to O_PATH instead of reporting it missing.
func TestResolveHeldDirFallsBackToOPathWithoutReadPermission(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	base := t.TempDir()
	parent := filepath.Join(base, "noread")
	if err := os.MkdirAll(filepath.Join(parent, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	h, err := ResolveHeldDir(filepath.Join(parent, "inner"))
	if err != nil {
		t.Fatalf("ResolveHeldDir: %v", err)
	}
	h.Close()
	h, err = ResolveHeldDir(parent)
	if err != nil {
		t.Fatalf("ResolveHeldDir on the unreadable directory: %v", err)
	}
	h.Close()
}

func TestResolveHeldDirReportsAFileInTheMiddleAsNotADirectory(t *testing.T) {
	base := t.TempDir()
	f := filepath.Join(base, "file")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveHeldDir(filepath.Join(f, "x")); err == nil {
		t.Fatal("expected an error below a file")
	}
	if _, err := ResolveHeldDir(f); err != ErrNotADirectory {
		t.Fatalf("err = %v, want ErrNotADirectory", err)
	}
}

// When the final device check fails, the descriptor has exactly one owner and is closed
// once: a second close from a finalizer would hit whatever reopened that number.
func TestResolveHeldDirClosesTheDescriptorOnceWhenTheDeviceCheckFails(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	prevShared, prevDev := dirIsShared, dirDevice
	t.Cleanup(func() { dirIsShared, dirDevice = prevShared, prevDev })
	dirIsShared = func(int) (bool, error) { return true, nil }
	var lastDevFd int
	calls := 0
	dirDevice = func(fd int) (uint64, error) {
		calls++
		if calls == 2 { // the call after the walk, on the final directory
			lastDevFd = fd
			return 0, syscall.EIO
		}
		return 1, nil
	}
	if _, err := ResolveHeldDir(link); err == nil {
		t.Fatal("expected the device check failure")
	}
	if lastDevFd == 0 {
		t.Fatal("the final device check was not reached")
	}
	// Reopen the freed number, run the finalizers, and check it is still ours.
	var keep *os.File
	for i := 0; i < 64 && keep == nil; i++ {
		f, err := os.Open(base)
		if err != nil {
			t.Fatal(err)
		}
		if int(f.Fd()) == lastDevFd {
			keep = f
		} else {
			defer func() { _ = f.Close() }()
		}
	}
	if keep == nil {
		t.Skip("could not get the freed descriptor number back")
	}
	defer func() { _ = keep.Close() }()
	for i := 0; i < 5; i++ {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(int(keep.Fd()), &st); err != nil {
		t.Fatalf("the reopened descriptor %d was closed behind its back: %v", lastDevFd, err)
	}
}
