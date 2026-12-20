package safefs

import (
	"errors"
	"os"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

// The syscalls on a number taken from an *os.File. Seams, so a test can look at the
// descriptor while the call is in flight.
var (
	heldRegularOpenat = syscall.Openat
	heldReopen        = syscall.Open
	heldChown         = syscall.Chown
	heldChmod         = syscall.Chmod
	heldChtimes       = os.Chtimes
)

// oPath is O_PATH on Linux; the syscall package does not export it. A descriptor opened
// with it names an inode without reading it, so it needs no read permission and a
// symlink opened with O_NOFOLLOW is held as the link itself.
const oPath = 0x200000

// ProcFdPath is the path of an open descriptor in /proc: it names the inode the descriptor
// holds, not a name that can be swapped. It is for syscalls only, never for a message.
func ProcFdPath(fd uintptr) string { return "/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10) }

// OpenHeldDir holds the directory path (a configured folder, resolved normally) with
// O_PATH. The descriptor is an *os.File, so one nobody closed is reclaimed by its finalizer.
func OpenHeldDir(path string) (*os.File, error) {
	fd, err := syscall.Open(path, oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// OpenHeldRegular holds name, a single component of the held directory dir, with
// O_PATH|O_NOFOLLOW and refuses anything that is not a regular file: a symlink, a FIFO, a
// device and a directory come back as a *os.PathError wrapping ErrNotRegular. The type is
// read with fstat on the descriptor, which keeps naming that inode whatever happens to the
// name afterwards. path only names the file in errors.
func OpenHeldRegular(dir *os.File, name, path string) (*os.File, error) {
	fd, err := heldRegularOpenat(int(dir.Fd()), name, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	runtime.KeepAlive(dir) // dir's number is only good while dir is reachable
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		_ = f.Close()
		return nil, &os.PathError{Op: "fstat", Path: path, Err: err}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		_ = f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
	}
	return f, nil
}

// reopenHeld opens the inode held, an O_PATH descriptor, again with flag (O_NOFOLLOW is
// dropped, O_CLOEXEC added), through /proc/self/fd: no name is resolved, so what opens is
// the inode held, whatever happens to its name. A blocking flag waits as an open does, for
// a lease to break among others. The file is named path, which callers show and store.
func reopenHeld(held *os.File, path string, flag int) (*os.File, error) {
	var fd int
	var err error
	for {
		fd, err = heldReopen(ProcFdPath(held.Fd()), (flag&^syscall.O_NOFOLLOW)|syscall.O_CLOEXEC, 0)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	runtime.KeepAlive(held) // held.Fd() is a bare number: held must stay open until the open is done
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// ChownHeld changes the owner of the inode f holds, through /proc/self/fd (fchown refuses an
// O_PATH descriptor). path only names the file in the error.
func ChownHeld(f *os.File, path string, uid, gid int) error {
	err := heldChown(ProcFdPath(f.Fd()), uid, gid)
	runtime.KeepAlive(f) // f.Fd() is a bare number: f must stay open until the syscall is done
	if err != nil {
		return &os.PathError{Op: "chown", Path: path, Err: err}
	}
	return nil
}

// ChmodHeld changes the mode of the inode f holds, through /proc/self/fd. path only names
// the file in the error.
func ChmodHeld(f *os.File, path string, mode os.FileMode) error {
	err := heldChmod(ProcFdPath(f.Fd()), chmodSyscallMode(mode))
	runtime.KeepAlive(f) // f.Fd() is a bare number: f must stay open until the syscall is done
	if err != nil {
		return &os.PathError{Op: "chmod", Path: path, Err: err}
	}
	return nil
}

// ChtimesHeld sets the access and modification time of the inode f holds, through
// /proc/self/fd. path only names the file in the error.
func ChtimesHeld(f *os.File, path string, atime, mtime time.Time) error {
	err := heldChtimes(ProcFdPath(f.Fd()), atime, mtime)
	runtime.KeepAlive(f) // f.Fd() is a bare number: f must stay open until the syscall is done
	if err != nil {
		if pe, ok := errors.AsType[*os.PathError](err); ok {
			err = pe.Err
		}
		return &os.PathError{Op: "chtimes", Path: path, Err: err}
	}
	return nil
}
