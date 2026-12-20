package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// sharedFsMagic are the filesystems whose directory entries a remote writer controls.
var sharedFsMagic = map[int64]bool{
	0x6969:     true, // NFS
	0xFF534D42: true, // CIFS
	0xFE534D42: true, // SMB2
	0x00C36400: true, // Ceph
	0x65735546: true, // FUSE
	0x01021997: true, // 9p
}

// dirIsShared reports whether the directory held by fd is on a filesystem whose entries a
// remote writer controls, and dirDevice gives its st_dev. Package vars so a test can stand
// a local directory in for a share: no unprivileged test can mount one.
var (
	dirIsShared = func(fd int) (bool, error) {
		var st syscall.Statfs_t
		if err := syscall.Fstatfs(fd, &st); err != nil {
			return false, err
		}
		return sharedFsMagic[int64(st.Type)], nil
	}
	dirDevice = func(fd int) (uint64, error) {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return 0, err
		}
		return uint64(st.Dev), nil
	}
)

// resolveHeld is resolveHeldDir; a seam so a test can make the resolution finish late.
var resolveHeld = resolveHeldDir

// heldOpenat is a seam for the tests that record how each component is opened.
var heldOpenat = syscall.Openat

// errTooManyLinks is the cause the lookup by path gave for a link loop, text included.
var errTooManyLinks = errors.New("EvalSymlinks: too many links")

// errNotADirectory is a configured path that resolves to something that is not a directory.
var errNotADirectory = errors.New("not a directory")

// heldDir is a configured directory resolved through held descriptors.
type heldDir struct {
	// file holds the directory descriptor as an *os.File, so one that nobody closes (the
	// resolve finished after its timeout and the result was dropped) is closed by its
	// finalizer instead of leaking.
	file *os.File
	// real is the directory's own path as the kernel reports it.
	real string
	// leavesShare is true when the path went through a symlink that sits in a directory
	// on a network or FUSE filesystem and the directory it finally resolves to is on
	// another device than that directory: a link the share's writers can plant, leading
	// out of the share.
	leavesShare bool
}

func (h *heldDir) close() { _ = h.file.Close() }

// fd is the descriptor of the held directory.
func (h *heldDir) fd() int { return int(h.file.Fd()) }

// procFdPath is the path of a held descriptor: the held directory itself, not a name.
func procFdPath(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

const (
	oPath         = 0x200000 // O_PATH on Linux; the syscall package does not export it
	maxPathLinks  = 40
	heldDirFlags  = oPath | syscall.O_DIRECTORY | syscall.O_CLOEXEC
	heldNameFlags = oPath | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	heldReadFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
)

// resolveHeldDir resolves dir one component at a time from held directory descriptors
// (openat, never following a link by itself), so no component is looked up by path twice and a
// component swapped during the resolution cannot redirect it. A symlink found in a local
// directory is the operator's own: its target is spliced in and checked the same way (40
// links at most). A symlink found in a directory on a network or FUSE filesystem is a
// link the share's writers can plant: it is followed, and the resolution is flagged
// (leavesShare) when the final directory is on another device than the one that held the
// link. ".." is opened physically from the held directory, never cleaned away from the
// text of a target.
func resolveHeldDir(dir string) (*heldDir, error) {
	start, trail := "/", "/"
	if !strings.HasPrefix(dir, "/") {
		start, trail = ".", ""
	}
	cur, err := syscall.Open(start, heldDirFlags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	// fail closes cur and returns the cause the lookup by path gave before the held
	// resolution: the operation and the path walked so far, never a descriptor path.
	fail := func(op, name string, err error) (*heldDir, error) {
		_ = syscall.Close(cur)
		switch {
		case errors.Is(err, syscall.ENOTDIR):
			return nil, syscall.ENOTDIR
		case errors.Is(err, syscall.ELOOP):
			return nil, errTooManyLinks
		}
		return nil, &os.PathError{Op: op, Path: filepath.Join(trail, name), Err: err}
	}
	pending := splitPathComponents(dir)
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
			target, err := os.Readlink(procFdPath(cur) + "/" + name)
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
			return nil, errNotADirectory
		}
	}
	real, err := os.Readlink(procFdPath(cur))
	if err != nil {
		return fail("readlink", "", err)
	}
	// Every check that can fail runs before the descriptor is wrapped, so it has one owner
	// at each point: the raw number until here, the *os.File after.
	leavesShare := false
	if len(sharedDevs) > 0 {
		dev, err := dirDevice(cur)
		if err != nil {
			return fail("fstat", "", err)
		}
		for _, d := range sharedDevs {
			if d != dev {
				leavesShare = true
			}
		}
	}
	return &heldDir{file: os.NewFile(uintptr(cur), real), real: real, leavesShare: leavesShare}, nil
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
	for _, c := range strings.Split(p, "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}
