package safefs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// sharedFsMagic are the statfs magic numbers of the filesystems whose directory entries a
// remote writer controls.
var sharedFsMagic = map[int64]bool{
	0x6969:     true, // NFS
	0xFF534D42: true, // CIFS
	0xFE534D42: true, // SMB2
	0x00C36400: true, // Ceph
	0x65735546: true, // FUSE
	0x01021997: true, // 9p
}

// IsSharedFsMagic is the decision on a statfs filesystem type: true for a network or FUSE
// filesystem, whose directory entries a remote writer controls.
func IsSharedFsMagic(magic int64) bool { return sharedFsMagic[magic] }

// leavesShare is the decision on the devices: sharedDevs holds the st_dev of each directory
// that held a symlink on a shared filesystem, final the st_dev of the directory the path
// resolved to. The path leaves the share when any of those links sits on another device
// than the one it resolved to.
func leavesShare(sharedDevs []uint64, final uint64) bool {
	for _, d := range sharedDevs {
		if d != final {
			return true
		}
	}
	return false
}

// dirIsShared reports whether the directory held by fd is on a filesystem whose entries a
// remote writer controls, and dirDevice gives its st_dev. Package vars so a test can stand
// a local directory in for a share: no unprivileged test can mount one.
var (
	dirIsShared = func(fd int) (bool, error) {
		var st syscall.Statfs_t
		if err := heldFstatfs(fd, &st); err != nil {
			return false, err
		}
		return IsSharedFsMagic(int64(st.Type)), nil
	}
	dirDevice = func(fd int) (uint64, error) {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return 0, err
		}
		return uint64(st.Dev), nil
	}
)

// heldFstatfs is the fstatfs behind dirIsShared; a seam so a test can answer with the magic
// number of a network filesystem.
var heldFstatfs = syscall.Fstatfs

// heldOpenat is a seam for the tests that record how each component is opened.
var heldOpenat = syscall.Openat

// errTooManyLinks is the cause the lookup by path gave for a link loop, text included.
var errTooManyLinks = errors.New("EvalSymlinks: too many links")

// ErrNotADirectory is a configured path that resolves to something that is not a directory.
var ErrNotADirectory = errors.New("not a directory")

// HeldDir is a configured directory resolved through held descriptors.
type HeldDir struct {
	// File holds the directory descriptor as an *os.File, so one that nobody closes (the
	// resolve finished after its timeout and the result was dropped) is closed by its
	// finalizer instead of leaking.
	File *os.File
	// Real is the directory's own path as the kernel reports it.
	Real string
	// LeavesShare is true when the path went through a symlink that sits in a directory
	// on a network or FUSE filesystem and the directory it finally resolves to is on
	// another device than that directory: a link the share's writers can plant, leading
	// out of the share.
	LeavesShare bool
}

// Close closes the held directory.
func (h *HeldDir) Close() { _ = h.File.Close() }

// Fd is the descriptor of the held directory: a bare number, good only while h is reachable
// and open. A caller that makes a syscall with it keeps h alive (runtime.KeepAlive) until
// that syscall returns.
func (h *HeldDir) Fd() int { return int(h.File.Fd()) }

const (
	maxPathLinks  = 40
	heldDirFlags  = oPath | syscall.O_DIRECTORY | syscall.O_CLOEXEC
	heldNameFlags = oPath | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	heldReadFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
)

// ResolveHeldDir resolves dir one component at a time from held directory descriptors
// (openat, never following a link by itself), so no component is looked up by path twice and a
// component swapped during the resolution cannot redirect it. A symlink found in a local
// directory is the operator's own: its target is spliced in and checked the same way (40
// links at most). A symlink found in a directory on a network or FUSE filesystem is a
// link the share's writers can plant: it is followed, and the resolution is flagged
// (LeavesShare) when the final directory is on another device than the one that held the
// link. ".." is opened physically from the held directory, never cleaned away from the
// text of a target.
func ResolveHeldDir(dir string) (*HeldDir, error) {
	start, trail := "/", "/"
	if !strings.HasPrefix(dir, "/") {
		start, trail = ".", ""
	}
	cur, err := syscall.Open(start, heldDirFlags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	return resolveHeldFrom(cur, trail, splitPathComponents(dir))
}

// ResolveHeldChild resolves name, one component below the directory parentPath, with the
// rule of ResolveHeldDir, and creates it (perm) when it is not there. Only name is judged:
// parentPath is the operator's configuration, resolved as it always was, and a link in it
// never makes the result leave the share. A name that is a file reads as
// "mkdir <parentPath>/<name>: not a directory" and a link that cannot be resolved (dangling,
// a loop, below a folder without access) as "mkdir <parentPath>/<name>: file exists": the
// causes MkdirAll gave.
func ResolveHeldChild(parentPath, name string, perm os.FileMode) (*HeldDir, error) {
	full := filepath.Join(parentPath, name)
	parent, err := ResolveHeldDir(parentPath)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	err = syscall.Mkdirat(parent.Fd(), name, uint32(perm.Perm()))
	runtime.KeepAlive(parent) // Fd() is a bare number: parent must stay open until the syscall is done
	if err != nil && !errors.Is(err, syscall.EEXIST) {
		return nil, &os.PathError{Op: "mkdir", Path: full, Err: err}
	}
	cur, err := syscall.Openat(parent.Fd(), ".", heldDirFlags, 0)
	runtime.KeepAlive(parent)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: parentPath, Err: err}
	}
	held, err := resolveHeldFrom(cur, parent.Real, []string{name})
	if errors.Is(err, ErrNotADirectory) {
		return nil, &os.PathError{Op: "mkdir", Path: full, Err: syscall.ENOTDIR}
	}
	if err != nil && isSymlinkAt(parent, name) {
		// MkdirAll found a link it could not use and answered that the name exists.
		return nil, &os.PathError{Op: "mkdir", Path: full, Err: syscall.EEXIST}
	}
	return held, err
}

// isSymlinkAt reports whether name, a component of the held directory dir, is a symlink.
func isSymlinkAt(dir *HeldDir, name string) bool {
	fd, err := heldOpenat(dir.Fd(), name, heldNameFlags, 0)
	runtime.KeepAlive(dir)
	if err != nil {
		return false
	}
	defer func() { _ = syscall.Close(fd) }()
	var st syscall.Stat_t
	return syscall.Fstat(fd, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFLNK
}

// resolveHeldFrom walks pending from the held directory cur, which it owns: closed on every
// failure, wrapped in the result on success. trail is the logical path of cur, for causes.
func resolveHeldFrom(cur int, trail string, pending []string) (*HeldDir, error) {
	// fail closes cur and returns the cause the lookup by path gave before the held
	// resolution: the operation and the path walked so far, never a descriptor path.
	fail := func(op, name string, err error) (*HeldDir, error) {
		_ = syscall.Close(cur)
		switch {
		case errors.Is(err, syscall.ENOTDIR):
			return nil, syscall.ENOTDIR
		case errors.Is(err, syscall.ELOOP):
			return nil, errTooManyLinks
		}
		return nil, &os.PathError{Op: op, Path: filepath.Join(trail, name), Err: err}
	}
	links := 0
	var sharedDevs []uint64
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		next, err := openHeldComponent(cur, name)
		if err != nil {
			return fail("lstat", name, err)
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(next, &st); err != nil {
			_ = syscall.Close(next)
			return fail("lstat", name, err)
		}
		switch st.Mode & syscall.S_IFMT {
		case syscall.S_IFDIR:
			_ = syscall.Close(cur)
			cur = next
			trail = filepath.Join(trail, name)
		case syscall.S_IFLNK:
			_ = syscall.Close(next)
			target, err := os.Readlink(ProcFdPath(uintptr(cur)) + "/" + name)
			if err != nil {
				return fail("readlink", name, err)
			}
			shared, err := dirIsShared(cur)
			if err != nil {
				return fail("fstatfs", name, err)
			}
			if shared {
				dev, err := dirDevice(cur)
				if err != nil {
					return fail("fstat", name, err)
				}
				sharedDevs = append(sharedDevs, dev)
			}
			if links++; links > maxPathLinks {
				return fail("lstat", name, syscall.ELOOP)
			}
			if strings.HasPrefix(target, "/") {
				root, err := syscall.Open("/", heldDirFlags, 0)
				if err != nil {
					return fail("open", "/", err)
				}
				_ = syscall.Close(cur)
				cur = root
				trail = "/"
			}
			pending = append(splitPathComponents(target), pending...)
		default:
			_ = syscall.Close(next)
			if len(pending) > 0 {
				return fail("lstat", name, syscall.ENOTDIR)
			}
			_ = syscall.Close(cur)
			return nil, ErrNotADirectory
		}
	}
	real, err := os.Readlink(ProcFdPath(uintptr(cur)))
	if err != nil {
		return fail("readlink", "", err)
	}
	// Every check that can fail runs before the descriptor is wrapped, so it has one owner
	// at each point: the raw number until here, the *os.File after.
	out := false
	if len(sharedDevs) > 0 {
		dev, err := dirDevice(cur)
		if err != nil {
			return fail("fstat", "", err)
		}
		out = leavesShare(sharedDevs, dev)
	}
	return &HeldDir{File: os.NewFile(uintptr(cur), real), Real: real, LeavesShare: out}, nil
}

// openHeldComponent opens name under the held directory cur. A real open for reading goes
// first because only a lookup that is not O_PATH triggers an automount that has not been
// mounted yet. A symlink or a file fails that open (ELOOP, ENOTDIR) and a directory the
// caller may search but not read fails it with EACCES: all three are then opened with
// O_PATH, which needs no read permission and does not follow a link.
func openHeldComponent(cur int, name string) (int, error) {
	fd, err := heldOpenat(cur, name, heldReadFlags, 0)
	if err == nil {
		return fd, nil
	}
	if !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) && !errors.Is(err, syscall.EACCES) {
		return -1, err
	}
	return heldOpenat(cur, name, heldNameFlags, 0)
}

// splitPathComponents splits a path on "/" without cleaning it: ".." stays where it is,
// to be opened physically; empty and "." components are dropped.
func splitPathComponents(p string) []string {
	var out []string
	for c := range strings.SplitSeq(p, "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}

// SetHeldProbesForTest replaces the filesystem-type and device checks, so a test can stand
// a local directory in for a share (no unprivileged test can mount one). It returns the
// restore func. Test-only, not safe for concurrent use.
func SetHeldProbesForTest(isShared func(fd int) (bool, error), device func(fd int) (uint64, error)) (restore func()) {
	prevShared, prevDev := dirIsShared, dirDevice
	dirIsShared, dirDevice = isShared, device
	return func() { dirIsShared, dirDevice = prevShared, prevDev }
}
