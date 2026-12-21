package safefs

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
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
	for range 5 {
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
	for i := range n {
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

// fakeStatfs answers fstatfs for the directories under base as the filesystem with the given
// magic number, and for every other directory as ext4. The devices stay the real ones.
func fakeStatfs(t *testing.T, base string, magic int64, fail error) {
	t.Helper()
	prev := heldFstatfs
	heldFstatfs = func(fd int, st *syscall.Statfs_t) error {
		p, err := os.Readlink(ProcFdPath(uintptr(fd)))
		if err == nil && (p == base || strings.HasPrefix(p, base+"/")) {
			if fail != nil {
				return fail
			}
			reflect.ValueOf(st).Elem().FieldByName("Type").SetInt(magic)
			return nil
		}
		reflect.ValueOf(st).Elem().FieldByName("Type").SetInt(0xEF53)
		return nil
	}
	t.Cleanup(func() { heldFstatfs = prev })
}

// The share decision end to end with the real device numbers and the magic number of each
// network filesystem: a link on the share that leads to another device (/proc) leaves it,
// one that stays on the device does not, and a local filesystem is never a share.
func TestResolveHeldDirShareDecisionWithRealMagicAndDevices(t *testing.T) {
	for _, tc := range []struct {
		name  string
		magic int64
		out   bool
	}{
		{"NFS", 0x6969, true},
		{"CIFS", 0xFF534D42, true},
		{"SMB2", 0xFE534D42, true},
		{"Ceph", 0x00C36400, true},
		{"FUSE", 0x65735546, true},
		{"9p", 0x01021997, true},
		{"ext4", 0xEF53, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			fakeStatfs(t, base, tc.magic, nil)
			if err := os.Symlink("/proc", filepath.Join(base, "away")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(base, "real"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "stay")); err != nil {
				t.Fatal(err)
			}
			h, err := ResolveHeldDir(filepath.Join(base, "away"))
			if err != nil {
				t.Fatal(err)
			}
			if h.LeavesShare != tc.out {
				t.Errorf("link to /proc: LeavesShare = %v, want %v", h.LeavesShare, tc.out)
			}
			h.Close()
			h, err = ResolveHeldDir(filepath.Join(base, "stay"))
			if err != nil {
				t.Fatal(err)
			}
			if h.LeavesShare {
				t.Error("a link that stays on the device was flagged")
			}
			h.Close()
		})
	}
}

// An fstatfs that fails is a failed resolution, never "not a share".
func TestResolveHeldDirFailedFstatfsFailsTheResolution(t *testing.T) {
	base := t.TempDir()
	fakeStatfs(t, base, 0, syscall.EIO)
	if err := os.Symlink("/proc", filepath.Join(base, "away")); err != nil {
		t.Fatal(err)
	}
	h, err := ResolveHeldDir(filepath.Join(base, "away"))
	if err == nil {
		h.Close()
		t.Fatal("the resolution went on after a failed fstatfs")
	}
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("err = %v, want the fstatfs cause", err)
	}
}

// openFdPairs lists the descriptors of the process as "number -> target" pairs, read from
// /proc/self/fd. The descriptor of the directory read itself is left out. A pair is what
// identifies a descriptor: another test closing its own in the middle changes the count,
// never a pair that was there before.
func openFdPairs(t *testing.T) map[string]string {
	t.Helper()
	dir, err := os.Open("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	own := strconv.Itoa(int(dir.Fd()))
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		t.Fatal(err)
	}
	pairs := make(map[string]string, len(names))
	for _, n := range names {
		if n == own {
			continue
		}
		target, err := os.Readlink("/proc/self/fd/" + n)
		if err != nil {
			continue // closed by someone else since the listing
		}
		pairs[n] = target
	}
	return pairs
}

// newFdPairs returns the pairs of after that were not in before.
func newFdPairs(before, after map[string]string) []string {
	var added []string
	for n, target := range after {
		if before[n] != target {
			added = append(added, n+" -> "+target)
		}
	}
	return added
}

// Closing descriptors that were open before is not a leak; a new one is.
func TestNewFdPairsIgnoresClosuresAndSeesNewDescriptors(t *testing.T) {
	a, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	before := openFdPairs(t)
	if before[strconv.Itoa(int(a.Fd()))] == "" {
		t.Fatalf("the open descriptor is not listed: %v", before)
	}
	_ = a.Close()
	if got := newFdPairs(before, openFdPairs(t)); len(got) != 0 {
		t.Fatalf("a closure showed up as new pairs: %v", got)
	}
	// Another target: the number of the closed descriptor is reused, and a pair with the
	// same number and the same target would be the one that was there before.
	b, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if got := newFdPairs(before, openFdPairs(t)); len(got) != 1 {
		t.Fatalf("a new descriptor is not seen: %v", got)
	}
}

// A resolution closes every descriptor it opened on the way, links and descents included:
// after the result is closed the process holds as many as before.
func TestResolveHeldDirLeavesNoDescriptorBehind(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "a"), filepath.Join(base, "l1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("l1/b", filepath.Join(base, "l2")); err != nil {
		t.Fatal(err)
	}
	before := openFdPairs(t)
	for _, p := range []string{filepath.Join(base, "a", "b"), filepath.Join(base, "l2")} {
		for range 5 {
			h, err := ResolveHeldDir(p)
			if err != nil {
				t.Fatal(err)
			}
			h.Close()
		}
	}
	if added := newFdPairs(before, openFdPairs(t)); len(added) != 0 {
		t.Fatalf("descriptors left open by the resolutions: %v", added)
	}
}
