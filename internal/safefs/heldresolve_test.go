package safefs

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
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

// The decision on a filesystem type, with the real statfs magic numbers.
func TestIsSharedFsMagic(t *testing.T) {
	for name, magic := range map[string]int64{
		"nfs": 0x6969, "cifs": 0xFF534D42, "smb2": 0xFE534D42, "ceph": 0x00C36400, "fuse": 0x65735546, "9p": 0x01021997,
	} {
		if !IsSharedFsMagic(magic) {
			t.Errorf("%s (%#x) is a network or FUSE filesystem", name, magic)
		}
	}
	for name, magic := range map[string]int64{
		"ext4": 0xEF53, "tmpfs": 0x01021994, "xfs": 0x58465342, "btrfs": 0x9123683E, "overlayfs": 0x794c7630, "procfs": 0x9fa0, "zfs": 0x2fc12fc1,
	} {
		if IsSharedFsMagic(magic) {
			t.Errorf("%s (%#x) is a local filesystem", name, magic)
		}
	}
}

// The decision on the devices: any link on a shared filesystem that sits on another device
// than the final directory makes the path leave the share.
func TestLeavesShare(t *testing.T) {
	cases := []struct {
		name  string
		devs  []uint64
		final uint64
		want  bool
	}{
		{"no link on a share", nil, 7, false},
		{"one link, same device", []uint64{7}, 7, false},
		{"one link, other device", []uint64{7}, 8, true},
		{"two links, all the same", []uint64{7, 7}, 7, false},
		{"two links, the first differs", []uint64{3, 7}, 7, true},
		{"two links, the last differs", []uint64{7, 3}, 7, true},
	}
	for _, c := range cases {
		if got := leavesShare(c.devs, c.final); got != c.want {
			t.Errorf("%s: leavesShare(%v, %d) = %v, want %v", c.name, c.devs, c.final, got, c.want)
		}
	}
}

// The real syscalls behind the two decisions, on directories every host has.
func TestRealShareProbes(t *testing.T) {
	open := func(p string) int {
		fd, err := syscall.Open(p, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = syscall.Close(fd) })
		return fd
	}
	root, proc, tmp := open("/"), open("/proc"), open(t.TempDir())
	devRoot, err := dirDevice(root)
	if err != nil {
		t.Fatal(err)
	}
	devProc, err := dirDevice(proc)
	if err != nil {
		t.Fatal(err)
	}
	devRootAgain, _ := dirDevice(open("/"))
	if devRoot == devProc {
		t.Errorf("/ and /proc report the same device %d", devRoot)
	}
	if devRoot != devRootAgain {
		t.Errorf("/ reported %d then %d", devRoot, devRootAgain)
	}
	for name, fd := range map[string]int{"/proc": proc, "temp dir": tmp} {
		if shared, err := dirIsShared(fd); err != nil || shared {
			t.Errorf("%s: shared=%v err=%v, want a local filesystem", name, shared, err)
		}
	}
}

func linkChain(t *testing.T, n int) (first, final string) {
	t.Helper()
	base := t.TempDir()
	final = filepath.Join(base, "final")
	if err := os.Mkdir(final, 0o755); err != nil {
		t.Fatal(err)
	}
	prev := final
	for i := 0; i < n; i++ {
		link := filepath.Join(base, "l"+strconv.Itoa(i))
		if err := os.Symlink(prev, link); err != nil {
			t.Fatal(err)
		}
		prev = link
	}
	return prev, final
}

// The 40-link limit of the kernel: 40 links resolve, 41 are a loop.
func TestResolveHeldDirLinkLimit(t *testing.T) {
	first, final := linkChain(t, 40)
	h, err := ResolveHeldDir(first)
	if err != nil {
		t.Fatalf("40 links: %v", err)
	}
	want, _ := filepath.EvalSymlinks(final)
	if h.Real != want {
		t.Errorf("real = %q, want %q", h.Real, want)
	}
	h.Close()
	first, _ = linkChain(t, 41)
	if _, err := ResolveHeldDir(first); err == nil || err.Error() != "EvalSymlinks: too many links" {
		t.Fatalf("41 links: err = %v, want the link loop cause", err)
	}
}
