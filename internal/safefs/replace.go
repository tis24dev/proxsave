package safefs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// replaceTempPrefix starts every temp name WriteReplacing creates. isBackupTempArtifact in
// internal/storage treats it as an in-flight temp, and the name carries no part of the
// destination, so a leftover matches neither the backup-set globs nor the log rotation.
const replaceTempPrefix = ".tmp-"

// replaceTempAttempts bounds the retries when a random name already exists.
const replaceTempAttempts = 100

// Replacer is the part of a filesystem WriteReplacing needs. The orchestrator FS seam
// satisfies it; a nil Replacer means the os package.
type Replacer interface {
	OpenFile(path string, flag int, perm os.FileMode) (*os.File, error)
	Rename(oldpath, newpath string) error
	Remove(path string) error
}

type osReplacer struct{}

func (osReplacer) OpenFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag, perm)
}
func (osReplacer) Rename(oldpath, newpath string) error { return os.Rename(oldpath, newpath) }
func (osReplacer) Remove(path string) error             { return os.Remove(path) }

// createExclusiveTemp opens a new file under a random name in dir with O_EXCL, so a name a
// share writer planted is never opened. The mode is perm masked by the umask, as for any
// plain create; nothing is chmodded, so a share that refuses chmod changes nothing.
func createExclusiveTemp(fsys Replacer, dir string, perm os.FileMode) (*os.File, error) {
	var lastErr error
	for i := 0; i < replaceTempAttempts; i++ {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, err
		}
		name := filepath.Join(dir, replaceTempPrefix+hex.EncodeToString(rnd[:]))
		f, err := fsys.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

// WriteReplacing writes dest through a temp file created exclusively (O_EXCL, random
// name) in dest's directory and renamed over dest. Another host that writes the share
// dest lives on can plant a symlink at the predictable final name: the rename replaces
// that name, it never follows it, so the file the link points at is left alone. The
// temp is removed on every failure. fill writes the content.
func WriteReplacing(fsys Replacer, dest string, perm os.FileMode, fill func(w io.Writer) error) (err error) {
	if fsys == nil {
		fsys = osReplacer{}
	}
	tmp, err := createExclusiveTemp(fsys, filepath.Dir(dest), perm)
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
