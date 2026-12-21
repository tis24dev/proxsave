package orchestrator

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
)

// replacedSourceFact is the fact line printed before the outcome of a destination when
// the run log is no longer a regular file by the time it is dispatched.
const replacedSourceFact = "  Source log: replaced during the run"

// dispatchSource is the run log as the dispatch reads it. LOG_PATH may be on a share
// another host writes, so the name can be swapped for a symlink (to any local file) after
// the logger closed it. The log is opened once, with O_NOFOLLOW|O_NONBLOCK and an fstat
// regular check, bounded by FS_IO_TIMEOUT; every destination then reads that descriptor
// (the secondary copy directly, rclone and the PBS client through a private local copy)
// and never the name again. Inode identity is deliberately not compared: some CIFS mounts
// change inode numbers between opens, and a regular file swapped in holds only what the
// share writer already had.
type dispatchSource struct {
	fs      FS
	path    string
	timeout time.Duration

	opened bool
	file   *os.File
	err    error
}

func newDispatchSource(fs FS, path string, timeout time.Duration) *dispatchSource {
	return &dispatchSource{fs: fs, path: path, timeout: timeout}
}

// open opens the log on the first call and returns the same answer afterwards.
func (s *dispatchSource) open() error {
	if s.opened {
		return s.err
	}
	s.opened = true
	s.file, s.err = safefs.Run(context.Background(), "logopen", s.path, s.timeout, func() (*os.File, error) {
		return safefs.OpenRegularVia(s.fs.OpenFile, s.path, os.O_RDONLY, 0)
	})
	if s.err != nil {
		s.file = nil
	}
	return s.err
}

// reader returns an independent reader over the whole log (pread, so a read that was
// abandoned on a timeout cannot move the offset of the next one).
func (s *dispatchSource) reader() io.Reader {
	return io.NewSectionReader(s.file, 0, math.MaxInt64)
}

// replaced reports whether err says the log is not a regular file any more.
func replaced(err error) bool { return errors.Is(err, safefs.ErrNotRegular) }

// privateCopy writes the log to a new file in a private directory (0700, the log's base
// name) for a consumer that takes a path, and returns that path with the function that
// removes the directory. The open must have succeeded. A MkdirTemp that times out and
// completes later leaves its empty directory behind, which nothing removes.
func (s *dispatchSource) privateCopy() (string, func(), error) {
	// The directory is made under os.TempDir(), so a timeout names that folder, not the log.
	dir, err := safefs.Run(context.Background(), "logmkdir", os.TempDir(), s.timeout, func() (string, error) {
		return s.fs.MkdirTemp("", "proxsave-log-*")
	})
	if err != nil {
		return "", func() {}, err
	}
	// Best effort, bounded like every other call: a removal that never returns is abandoned.
	cleanup := func() {
		_, _ = safefs.Run(context.Background(), "logcleanup", dir, s.timeout, func() (struct{}, error) {
			return struct{}{}, s.fs.RemoveAll(dir)
		})
	}
	// path is read by the worker, which can outlive a timeout: it is never reassigned.
	path := filepath.Join(dir, filepath.Base(s.path))
	body := s.reader()
	_, err = safefs.Run(context.Background(), "logprivate", s.path, s.timeout, func() (struct{}, error) {
		out, err := s.fs.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return struct{}{}, err
		}
		_, err = io.Copy(out, body)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		return struct{}{}, err
	})
	if err != nil {
		cleanup()
		return "", func() {}, err
	}
	return path, cleanup, nil
}

// close releases the descriptor, bounded like every other call on the share.
func (s *dispatchSource) close() {
	if s.file == nil {
		return
	}
	f := s.file
	s.file = nil
	_, _ = safefs.Run(context.Background(), "logclose", s.path, s.timeout, func() (struct{}, error) {
		return struct{}{}, f.Close()
	})
}
