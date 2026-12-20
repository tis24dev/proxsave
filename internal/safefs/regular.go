package safefs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

// ErrNotRegular is the cause an open reports for an entry that is not a regular file: a
// symlink, a FIFO, a device, a directory, a socket. Its text is the operator-visible
// cause, so it stays a bare phrase.
var ErrNotRegular = errors.New("not a regular file")

// Opener is os.OpenFile or a seam standing in for it.
type Opener func(path string, flag int, perm os.FileMode) (*os.File, error)

// OpenRegular opens path, on a directory another host can write to (a network share), and
// refuses anything that is not a regular file: a refusal is a *os.PathError wrapping
// ErrNotRegular. The final component is opened with O_NOFOLLOW|O_NONBLOCK, so a symlink is
// never followed and a planted FIFO cannot block the open; the descriptor is checked with
// fstat and O_NONBLOCK is cleared again. flag is the caller's (O_CREATE and O_EXCL are
// honoured; O_NOFOLLOW and O_NONBLOCK are added here). The directory part of path is the
// caller's configuration and is resolved normally.
func OpenRegular(path string, flag int, perm os.FileMode) (*os.File, error) {
	return OpenRegularVia(os.OpenFile, path, flag, perm)
}

// OpenRegularVia is OpenRegular through open, the seam a caller already has for os.OpenFile.
func OpenRegularVia(open Opener, path string, flag int, perm os.FileMode) (*os.File, error) {
	f, err := open(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, perm)
	if errors.Is(err, syscall.EAGAIN) {
		f, err = openWaitingForLease(open, path, flag, perm)
	}
	if err != nil {
		return nil, refusalCause(err, path, path)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
	}
	// Back to blocking mode: the O_NONBLOCK was only there to keep the open from hanging.
	rc, err := f.SyscallConn()
	if err == nil {
		var serr error
		if cerr := rc.Control(func(fd uintptr) { serr = syscall.SetNonblock(int(fd), false) }); cerr != nil {
			serr = cerr
		}
		err = serr
	}
	if err != nil {
		_ = f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return f, nil
}

// openWaitingForLease is for a regular file that a non-blocking open refuses because
// another process holds a conflicting lease (EAGAIN): the open has to wait for the lease
// to break. The entry is held with O_PATH|O_NOFOLLOW and checked to be a regular file,
// then that same inode is opened through /proc/self/fd without O_NONBLOCK. Anything else
// (a FIFO) never gets a blocking open.
func openWaitingForLease(open Opener, path string, flag int, perm os.FileMode) (*os.File, error) {
	held, err := open(path, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = held.Close() }()
	fi, err := held.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
	}
	f, err := open(ProcFdPath(held.Fd()), flag&^syscall.O_NOFOLLOW, perm)
	runtime.KeepAlive(held) // held.Fd() is a bare number: held must stay open until the open is done
	if err != nil {
		if pe, ok := errors.AsType[*os.PathError](err); ok {
			err = pe.Err
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer func() { _ = f.Close() }()
	return dupNamed(f, path)
}

// dupNamed returns f's descriptor, duplicated, in a file named path: callers show and
// store Name(), and f is named after /proc/self/fd.
func dupNamed(f *os.File, path string) (*os.File, error) {
	fd, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_DUPFD_CLOEXEC, 0)
	runtime.KeepAlive(f)
	if errno != 0 {
		return nil, &os.PathError{Op: "dup", Path: path, Err: errno}
	}
	return os.NewFile(fd, path), nil
}

// refusalCause turns the errno of an open that failed because of what the entry is (a
// symlink: ELOOP, a FIFO nobody reads: ENXIO, a directory: EISDIR) into ErrNotRegular, once
// lstat of statPath confirms it; any other failure is returned as it came.
func refusalCause(err error, path, statPath string) error {
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EISDIR) {
		if fi, lerr := os.Lstat(statPath); lerr == nil && !fi.Mode().IsRegular() {
			return &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
		}
	}
	return err
}

// OpenRegularAt is OpenRegular by openat on a directory the caller already holds open: name
// is a single component of dir, so nothing but the held directory is resolved. path only
// names the file in errors.
func OpenRegularAt(dir *os.File, name, path string, flag int, perm os.FileMode) (*os.File, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EINVAL}
	}
	fd, err := syscall.Openat(int(dir.Fd()), name, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, uint32(perm.Perm()))
	runtime.KeepAlive(dir) // dir's number is only good while dir is reachable
	if err != nil {
		err = refusalCause(&os.PathError{Op: "open", Path: path, Err: err}, path, filepath.Join(dir.Name(), name))
		return nil, err
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		_ = syscall.Close(fd)
		return nil, &os.PathError{Op: "fstat", Path: path, Err: err}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		_ = syscall.Close(fd)
		return nil, &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		_ = syscall.Close(fd)
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}
