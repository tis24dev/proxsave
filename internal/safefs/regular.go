package safefs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ErrNotRegular is the cause an open reports for an entry that is not a regular file: a
// symlink, a FIFO, a device, a directory, a socket. Its text is the operator-visible
// cause, so it stays a bare phrase.
var ErrNotRegular = errors.New("not a regular file")

// Opener is os.OpenFile or a seam standing in for it.
type Opener func(path string, flag int, perm os.FileMode) (*os.File, error)

// OpenRegular opens path for a directory another host can write to (a network share), and
// refuses anything that is not a regular file. The final component is opened with
// O_NOFOLLOW|O_NONBLOCK, so it is never resolved through a symlink (even one that stays
// inside the directory) and a planted FIFO cannot block the open; the descriptor is then
// checked with fstat and O_NONBLOCK is cleared again, so reads and writes behave as on an
// ordinary open. flag is the caller's (O_CREATE and O_EXCL are honoured by the kernel;
// O_NOFOLLOW and O_NONBLOCK are added here). A refusal is a *os.PathError wrapping
// ErrNotRegular.
//
// The directory part of path is the caller's configuration and is resolved normally; only
// the final component is the share writer's.
func OpenRegular(path string, flag int, perm os.FileMode) (*os.File, error) {
	return OpenRegularVia(os.OpenFile, path, flag, perm)
}

// OpenRegularVia is OpenRegular through open, the seam a caller already has for os.OpenFile.
func OpenRegularVia(open Opener, path string, flag int, perm os.FileMode) (*os.File, error) {
	f, err := open(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, perm)
	if err != nil {
		// A symlink (ELOOP), a FIFO nobody reads (ENXIO) and a directory (EISDIR) fail the
		// open itself: say what the entry is, not the errno that tells it apart.
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EISDIR) {
			if fi, lerr := os.Lstat(path); lerr == nil && !fi.Mode().IsRegular() {
				return nil, &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
			}
		}
		return nil, err
	}
	if f == nil {
		return nil, nil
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

// OpenRegularAt is OpenRegular by openat on a directory the caller already holds open:
// name is a single component of dir, so nothing but the held directory is resolved. path
// is only used to name the file in errors.
func OpenRegularAt(dir *os.File, name, path string, flag int, perm os.FileMode) (*os.File, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EINVAL}
	}
	return openRegularAt(dir, name, path, flag, perm)
}

func openRegularAt(dir *os.File, base, path string, flag int, perm os.FileMode) (*os.File, error) {
	fd, err := syscall.Openat(int(dir.Fd()), base, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, uint32(perm.Perm()))
	if err != nil {
		// A symlink (ELOOP), a FIFO nobody reads (ENXIO) and a directory (EISDIR) fail the
		// open itself: say what the entry is, not the errno that tells it apart.
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EISDIR) {
			if fi, lerr := os.Lstat(filepath.Join(dir.Name(), base)); lerr == nil && !fi.Mode().IsRegular() {
				return nil, &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
			}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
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

// dirChecked is a test hook called once the folder has been checked, before it is returned.
var dirChecked = func() {}

// OpenDirUnderRoot creates the directory name directly under root (an existing directory)
// when it is not there, and returns it held open. A name that leaves root (an entry another
// host replaced by a symlink to a directory elsewhere) is refused. It goes through an
// *os.Root on root, bounded by timeout like every call here. The caller opens files
// relative to the returned directory (OpenRegularAt) so that the directory that was
// checked is the directory that is written to, whatever happens to the name afterwards,
// and closes it.
func OpenDirUnderRoot(ctx context.Context, root, name string, perm os.FileMode, timeout time.Duration) (*os.File, error) {
	return Run(ctx, "opendir", filepath.Join(root, name), timeout, func() (*os.File, error) {
		r, err := os.OpenRoot(root)
		if err != nil {
			return nil, err
		}
		defer func() { _ = r.Close() }()
		full := filepath.Join(root, name)
		if err := r.Mkdir(name, perm); err != nil && !errors.Is(err, os.ErrExist) {
			cause := err
			var pe *os.PathError
			if errors.As(err, &pe) {
				cause = pe.Err
			}
			return nil, &os.PathError{Op: "mkdir", Path: full, Err: cause}
		}
		sub, err := r.OpenRoot(name) // refuses a symlink that leaves root
		if err != nil {
			// os.Root words the cause itself, without the errno: match its text.
			if pe := (*os.PathError)(nil); errors.As(err, &pe) && pe.Err.Error() == syscall.ENOTDIR.Error() {
				// A file where the folder belongs: the cause MkdirAll gave.
				return nil, &os.PathError{Op: "mkdir", Path: full, Err: syscall.ENOTDIR}
			}
			return nil, err
		}
		defer func() { _ = sub.Close() }()
		dirChecked()
		return sub.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	})
}
