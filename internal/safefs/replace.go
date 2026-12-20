package safefs

import (
	"io"
	"os"
	"path/filepath"
)

// replaceTempPattern is the temp name WriteReplacing creates. It starts with ".tmp-",
// which isBackupTempArtifact in internal/storage already treats as an in-flight temp,
// and it carries no part of the destination name, so a leftover matches neither the
// backup-set globs nor the backup-<host>-<ts>.log pattern the log rotation reads.
const replaceTempPattern = ".tmp-*"

// Replacer is the part of a filesystem WriteReplacing needs. The orchestrator FS seam
// satisfies it; a nil Replacer means the os package.
type Replacer interface {
	CreateTemp(dir, pattern string) (*os.File, error)
	Rename(oldpath, newpath string) error
	Remove(path string) error
}

type osReplacer struct{}

func (osReplacer) CreateTemp(dir, pattern string) (*os.File, error) {
	return os.CreateTemp(dir, pattern)
}
func (osReplacer) Rename(oldpath, newpath string) error { return os.Rename(oldpath, newpath) }
func (osReplacer) Remove(path string) error             { return os.Remove(path) }

// WriteReplacing writes dest through a temp file created exclusively (O_EXCL, random
// name) in dest's directory and renamed over dest. Another host that writes the share
// dest lives on can plant a symlink at the predictable final name: the rename replaces
// that name, it never follows it, so the file the link points at is left alone. The
// mode is set with fchmod on the descriptor, not on the name. The temp is removed on
// every failure. fill writes the content.
func WriteReplacing(fsys Replacer, dest string, perm os.FileMode, fill func(w io.Writer) error) (err error) {
	if fsys == nil {
		fsys = osReplacer{}
	}
	tmp, err := fsys.CreateTemp(filepath.Dir(dest), replaceTempPattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	committed := false
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !committed {
			_ = fsys.Remove(tmpName)
		}
	}()

	if err = fill(tmp); err != nil {
		return err
	}
	if err = tmp.Chmod(perm); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	closed = true
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = fsys.Rename(tmpName, dest); err != nil {
		return err
	}
	committed = true
	return nil
}

// WriteFileReplacing is WriteReplacing for content already in memory.
func WriteFileReplacing(fsys Replacer, dest string, data []byte, perm os.FileMode) error {
	return WriteReplacing(fsys, dest, perm, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// CopyReplacing is WriteReplacing for content read from src.
func CopyReplacing(fsys Replacer, dest string, src io.Reader, perm os.FileMode) error {
	return WriteReplacing(fsys, dest, perm, func(w io.Writer) error {
		_, err := io.Copy(w, src)
		return err
	})
}
