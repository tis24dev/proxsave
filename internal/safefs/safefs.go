package safefs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var (
	osStat        = os.Stat
	osLstat       = os.Lstat
	osReadDir     = os.ReadDir
	osMkdirAll    = os.MkdirAll
	osChmod       = os.Chmod
	osLchmod      = lchmodNoFollow
	osLchown      = os.Lchown
	osOpen        = os.Open
	osRemove      = os.Remove
	osRename      = os.Rename
	osCreateTemp  = os.CreateTemp
	syscallStatfs = syscall.Statfs
	fsOpLimiter   = newOperationLimiter(32)
)

// SetOsStatForTest overrides the os.Stat seam used by Stat and returns a restore
// func. Test-only (cross-package): lets callers that bound their stat probes via
// safefs.Stat prove a dead/stale mount cannot wedge them, by simulating a stat
// syscall that never returns. Not safe for concurrent use; restore before the
// test ends.
func SetOsStatForTest(fn func(string) (os.FileInfo, error)) (restore func()) {
	prev := osStat
	osStat = fn
	return func() { osStat = prev }
}

// SetOsRenameForTest overrides the os.Rename seam used by Rename and returns a restore
// func. Test-only (cross-package), like SetOsStatForTest.
func SetOsRenameForTest(fn func(oldpath, newpath string) error) (restore func()) {
	prev := osRename
	osRename = fn
	return func() { osRename = prev }
}

// ErrTimeout is a sentinel error used to classify filesystem operations that did not
// complete within the configured timeout.
var ErrTimeout = errors.New("filesystem operation timed out")

// TimeoutError is returned when a filesystem operation exceeds its allowed duration.
// Note that this does not cancel the underlying kernel call; it only stops waiting.
type TimeoutError struct {
	Op      string
	Path    string
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	if e == nil {
		return "filesystem operation timed out"
	}
	if e.Timeout > 0 {
		return fmt.Sprintf("%s %s: timeout after %s", e.Op, e.Path, e.Timeout)
	}
	return fmt.Sprintf("%s %s: timeout", e.Op, e.Path)
}

func (e *TimeoutError) Unwrap() error { return ErrTimeout }

// CancelError is returned when a bounded filesystem operation is abandoned because its
// context was CANCELLED (as opposed to timed out). It names the operation and the path the
// caller asked for, and unwraps to context.Canceled.
//
// It exists because the cancelled shape was the only one that did not name the file. The
// other three all do - "remove /x: permission denied" from the syscall, "remove /x: timeout
// after 30s" and "remove /x: timeout" from TimeoutError - so a caller wanting the file in a
// log line had to repeat it from its own arguments, printing it twice on the three shapes
// that already carried it. Callers can now let the error speak.
//
// "remove /x: canceled" names the operation the caller REQUESTED and then abandoned, not a
// syscall that ran. That is deliberate and it is not a claim about the disk: runBounded's
// select picks uniformly among ready cases, so a cancelled Remove may have issued no syscall
// and left the file, or issued one whose abandoned worker deletes the file after the caller
// returned. Neither branch can predict its own disk state, so no wording can promise one.
// The timeout shape has always said the same thing under the same conditions, and the
// standard library does it too (net.Dial renders "dial tcp 10.0.0.1:80: operation was
// canceled" from the same kind of guard).
type CancelError struct {
	Op   string
	Path string
}

func (e *CancelError) Error() string {
	if e == nil {
		return "filesystem operation canceled"
	}
	return fmt.Sprintf("%s %s: canceled", e.Op, e.Path)
}

// Unwrap keeps the identity every consumer already reads: 19 production sites ask
// errors.Is(err, context.Canceled), and IsAbandoned answers from the same chain.
func (e *CancelError) Unwrap() error { return context.Canceled }

// cancelErrorFrom reuses the Op and Path the caller already supplied for the timeout shape,
// so the two abandonment errors name the operation identically. A nil bound (a caller that
// passed no descriptor) keeps the bare context error rather than inventing one.
func cancelErrorFrom(bound *TimeoutError) error {
	if bound == nil {
		return context.Canceled
	}
	return &CancelError{Op: bound.Op, Path: bound.Path}
}

func effectiveTimeout(ctx context.Context, timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 0
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0
		}
		if remaining < timeout {
			return remaining
		}
	}
	return timeout
}

func normalizeContextErr(ctx context.Context, deadlineErr error) error {
	err := ctx.Err()
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return deadlineErr
	}
	// Only a genuine cancellation is renamed. A context whose Err() is neither of the two
	// standard causes passes through untouched: turning it into a CancelError would make
	// IsAbandoned answer true, and that answer tells a caller to SKIP closing its file
	// handles (see copy.go and internal/backup/checksum.go).
	if errors.Is(err, context.Canceled) {
		if bound, ok := deadlineErr.(*TimeoutError); ok {
			return cancelErrorFrom(bound)
		}
	}
	return err
}

// operationLimiter bounds the number of in-flight filesystem goroutines whose
// callers may already have returned due to timeout/cancellation.
type operationLimiter struct {
	slots chan struct{}
}

func newOperationLimiter(capacity int) *operationLimiter {
	if capacity < 1 {
		capacity = 1
	}
	return &operationLimiter{
		slots: make(chan struct{}, capacity),
	}
}

func (l *operationLimiter) acquire(ctx context.Context, timer <-chan time.Time) error {
	select {
	case l.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return normalizeContextErr(ctx, ErrTimeout)
	case <-timer:
		return ErrTimeout
	}
}

func (l *operationLimiter) release() {
	select {
	case <-l.slots:
	default:
	}
}

func runLimited[T any](ctx context.Context, timeout time.Duration, timeoutErr *TimeoutError, run func() (T, error)) (T, error) {
	return runBounded(ctx, fsOpLimiter, timeout, timeoutErr, run)
}

// runBounded is runLimited with an explicit limiter. A nil limiter skips the
// shared-pool acquire/release entirely: it is safe only for callers that
// self-throttle their spawn rate (for example a sequential per-chunk copy that
// keeps at most one worker in flight at a time). Such a long-lived best-effort
// stream must not contend for, nor on a wedge permanently erode, the global slot
// budget the critical paths rely on, so it runs limiter-free. Do NOT pass nil
// from a caller that fans many concurrent workers out, or a wedge would leak
// abandoned goroutines without the 32-slot backstop.
func runBounded[T any](ctx context.Context, limiter *operationLimiter, timeout time.Duration, timeoutErr *TimeoutError, run func() (T, error)) (T, error) {
	var zero T
	if err := normalizeContextErr(ctx, timeoutErr); err != nil {
		return zero, err
	}
	timeout = effectiveTimeout(ctx, timeout)
	if timeout <= 0 {
		if err := normalizeContextErr(ctx, timeoutErr); err != nil {
			return zero, err
		}
		return run()
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	if limiter != nil {
		if err := limiter.acquire(ctx, timer.C); err != nil {
			if errors.Is(err, ErrTimeout) {
				return zero, timeoutErr
			}
			// acquire hands back the bare context error; name it the same way the
			// select below does, so waiting for a slot and waiting for the worker
			// are indistinguishable to the caller.
			if errors.Is(err, context.Canceled) {
				return zero, cancelErrorFrom(timeoutErr)
			}
			return zero, err
		}
	}

	type result struct {
		value T
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		if limiter != nil {
			defer limiter.release()
		}
		value, err := run()
		ch <- result{value: value, err: err}
	}()

	select {
	case r := <-ch:
		return r.value, r.err
	case <-ctx.Done():
		return zero, normalizeContextErr(ctx, timeoutErr)
	case <-timer.C:
		return zero, timeoutErr
	}
}

func Stat(ctx context.Context, path string, timeout time.Duration) (fs.FileInfo, error) {
	stat := osStat
	return runLimited(ctx, timeout, &TimeoutError{Op: "stat", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (fs.FileInfo, error) {
		return stat(path)
	})
}

func ReadDir(ctx context.Context, path string, timeout time.Duration) ([]os.DirEntry, error) {
	readDir := osReadDir
	return runLimited(ctx, timeout, &TimeoutError{Op: "readdir", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() ([]os.DirEntry, error) {
		return readDir(path)
	})
}

func Statfs(ctx context.Context, path string, timeout time.Duration) (syscall.Statfs_t, error) {
	statfs := syscallStatfs
	return runLimited(ctx, timeout, &TimeoutError{Op: "statfs", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (syscall.Statfs_t, error) {
		var stat syscall.Statfs_t
		err := statfs(path, &stat)
		return stat, err
	})
}

// Lstat is the bounded, non-symlink-following counterpart to Stat.
func Lstat(ctx context.Context, path string, timeout time.Duration) (fs.FileInfo, error) {
	lstat := osLstat
	return runLimited(ctx, timeout, &TimeoutError{Op: "lstat", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (fs.FileInfo, error) {
		return lstat(path)
	})
}

// MkdirAll is the bounded counterpart to os.MkdirAll.
func MkdirAll(ctx context.Context, path string, perm os.FileMode, timeout time.Duration) error {
	mkdirAll := osMkdirAll
	_, err := runLimited(ctx, timeout, &TimeoutError{Op: "mkdirall", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (struct{}, error) {
		return struct{}{}, mkdirAll(path, perm)
	})
	return err
}

// Chmod is the bounded counterpart to os.Chmod (for permission-only modes it is
// equivalent to syscall.Chmod).
func Chmod(ctx context.Context, path string, mode os.FileMode, timeout time.Duration) error {
	chmod := osChmod
	_, err := runLimited(ctx, timeout, &TimeoutError{Op: "chmod", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (struct{}, error) {
		return struct{}{}, chmod(path, mode)
	})
	return err
}

// Lchmod is the symlink-safe counterpart to Chmod: it refuses (rather than
// follows) a symlink at the final path component, closing the TOCTOU window
// between an earlier symlink check and the chmod. Bounded like Chmod.
func Lchmod(ctx context.Context, path string, mode os.FileMode, timeout time.Duration) error {
	lchmod := osLchmod
	_, err := runLimited(ctx, timeout, &TimeoutError{Op: "lchmod", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (struct{}, error) {
		return struct{}{}, lchmod(path, mode)
	})
	return err
}

// LchmodInRoot is Lchmod confined to root, for a path in a directory other hosts can write to:
// every directory component of path is resolved through an *os.Root on root, so a symlink that
// leaves root (or an absolute one) is refused there too, not only at the final component. The
// final component is opened with O_NOFOLLOW, as Lchmod does, and the mode is applied with fchmod
// on that descriptor. path is absolute under root, or relative to it. Bounded like Lchmod.
func LchmodInRoot(ctx context.Context, root, path string, mode os.FileMode, timeout time.Duration) error {
	_, err := runLimited(ctx, timeout, &TimeoutError{Op: "lchmod", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (struct{}, error) {
		return struct{}{}, lchmodInRoot(root, path, mode)
	})
	return err
}

// lchmodInRoot opens the parent directory of path through os.Root (os.Root.OpenFile follows a
// final-component symlink that stays inside root even with O_NOFOLLOW, so the file itself is
// opened with openat on that directory, O_NOFOLLOW honoured) and fchmods it.
func lchmodInRoot(root, path string, mode os.FileMode) error {
	rel := filepath.Clean(path)
	if filepath.IsAbs(rel) {
		r, err := filepath.Rel(filepath.Clean(root), rel)
		if err != nil {
			return &os.PathError{Op: "lchmod", Path: path, Err: err}
		}
		rel = r
	}
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return &os.PathError{Op: "lchmod", Path: path, Err: errors.New("path escapes from root")}
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	return fchmodNoFollowIn(r, rel, path, mode, false, false)
}

// ChmodNoFollowIn sets the mode of rel, a name inside the already open root r, on a
// descriptor opened without following a symlink at the final component: openat with
// O_NOFOLLOW|O_NONBLOCK on the directory that holds it (reached through r, so no
// symlink leaves the root), then fchmod. os.Root.Chmod would follow a symlink that stays
// inside the root; this never does. The descriptor must be of the type the caller saw (a
// directory when wantDir, else a regular file), so an entry swapped for another type is
// refused (ErrNotRegular) and not chmodded.
func ChmodNoFollowIn(r *os.Root, rel string, mode os.FileMode, wantDir bool) error {
	return fchmodNoFollowIn(r, rel, rel, mode, true, wantDir)
}

// fchmodNoFollowIn is the shared body of LchmodInRoot and ChmodNoFollowIn: checkType asks
// for the fstat type check against wantDir.
func fchmodNoFollowIn(r *os.Root, rel, path string, mode os.FileMode, checkType, wantDir bool) error {
	rel = filepath.Clean(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return &os.PathError{Op: "lchmod", Path: path, Err: errors.New("path escapes from root")}
	}
	var fd int
	if rel == "." {
		f, err := r.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		fd = int(f.Fd())
	} else {
		dir, base := filepath.Split(rel)
		if dir == "" {
			dir = "."
		}
		parent, err := r.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer func() { _ = parent.Close() }()
		fd, err = syscall.Openat(int(parent.Fd()), base, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			return &os.PathError{Op: "openat", Path: path, Err: err}
		}
		defer func() { _ = syscall.Close(fd) }() // fchmod already applied; a close error on the fd is not meaningful
	}
	if checkType {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			return &os.PathError{Op: "fstat", Path: path, Err: err}
		}
		isDir := st.Mode&syscall.S_IFMT == syscall.S_IFDIR
		isReg := st.Mode&syscall.S_IFMT == syscall.S_IFREG
		if (wantDir && !isDir) || (!wantDir && !isReg) {
			return &os.PathError{Op: "fchmod", Path: path, Err: ErrNotRegular}
		}
	}
	if err := syscall.Fchmod(fd, chmodSyscallMode(mode)); err != nil {
		return &os.PathError{Op: "fchmod", Path: path, Err: err}
	}
	return nil
}

// lchmodNoFollow opens path with O_NOFOLLOW (a symlink final component fails with
// ELOOP) and fchmods the resulting descriptor, so a symlink swapped in after an
// earlier stat cannot redirect the chmod to another target. O_RDONLY (0) opens
// regular files and directories for a root caller; O_NONBLOCK avoids blocking on
// an unexpected FIFO/device; O_PATH is not used because fchmod on an O_PATH fd
// returns EBADF.
func lchmodNoFollow(path string, mode os.FileMode) error {
	fd, err := syscall.Open(path, syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }() // fchmod already applied; a close error on the fd is not meaningful
	return syscall.Fchmod(fd, chmodSyscallMode(mode))
}

// chmodSyscallMode maps an os.FileMode to the uint32 the fchmod syscall expects,
// mirroring the standard library: permission bits plus setuid/setgid/sticky.
func chmodSyscallMode(mode os.FileMode) uint32 {
	m := uint32(mode.Perm())
	if mode&os.ModeSetuid != 0 {
		m |= syscall.S_ISUID
	}
	if mode&os.ModeSetgid != 0 {
		m |= syscall.S_ISGID
	}
	if mode&os.ModeSticky != 0 {
		m |= syscall.S_ISVTX
	}
	return m
}

// Lchown is the bounded counterpart to os.Lchown (equivalent to syscall.Lchown).
func Lchown(ctx context.Context, path string, uid, gid int, timeout time.Duration) error {
	lchown := osLchown
	_, err := runLimited(ctx, timeout, &TimeoutError{Op: "lchown", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (struct{}, error) {
		return struct{}{}, lchown(path, uid, gid)
	})
	return err
}

// Run bounds an arbitrary composite filesystem operation with the same
// goroutine+timer+limiter path used by the typed helpers above. Use it when a
// single logical probe performs several syscalls that must all be bounded as a
// unit (for example a create+chown+chmod+stat ownership probe). On timeout the
// worker goroutine is abandoned (the kernel call is not cancelled) and a
// *TimeoutError (wrapping ErrTimeout) is returned.
func Run[T any](ctx context.Context, op, path string, timeout time.Duration, fn func() (T, error)) (T, error) {
	return runLimited(ctx, timeout, &TimeoutError{Op: op, Path: path, Timeout: effectiveTimeout(ctx, timeout)}, fn)
}

// Open is the bounded counterpart to os.Open. On timeout the worker is abandoned;
// a late-completing *os.File is dropped and its fd reclaimed by the os.File finalizer.
func Open(ctx context.Context, path string, timeout time.Duration) (*os.File, error) {
	open := osOpen
	return runLimited(ctx, timeout, &TimeoutError{Op: "open", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (*os.File, error) {
		return open(path)
	})
}

// Remove is the bounded counterpart to os.Remove.
func Remove(ctx context.Context, path string, timeout time.Duration) error {
	remove := osRemove
	_, err := runLimited(ctx, timeout, &TimeoutError{Op: "remove", Path: path, Timeout: effectiveTimeout(ctx, timeout)}, func() (struct{}, error) {
		return struct{}{}, remove(path)
	})
	return err
}

// Rename is the bounded counterpart to os.Rename (oldpath is reported as Path).
func Rename(ctx context.Context, oldpath, newpath string, timeout time.Duration) error {
	rename := osRename
	_, err := runLimited(ctx, timeout, &TimeoutError{Op: "rename", Path: oldpath, Timeout: effectiveTimeout(ctx, timeout)}, func() (struct{}, error) {
		return struct{}{}, rename(oldpath, newpath)
	})
	return err
}

// CreateTemp is the bounded counterpart to os.CreateTemp. On timeout the worker is
// abandoned; a late-created temp file may be orphaned in dir (temp+rename callers
// clean it best-effort).
func CreateTemp(ctx context.Context, dir, pattern string, timeout time.Duration) (*os.File, error) {
	createTemp := osCreateTemp
	return runLimited(ctx, timeout, &TimeoutError{Op: "createtemp", Path: dir, Timeout: effectiveTimeout(ctx, timeout)}, func() (*os.File, error) {
		return createTemp(dir, pattern)
	})
}

// SpaceUsageFromStatfs converts statfs counters into total, user-available, and
// actually-used byte counts. "Available" tracks Bavail (space a non-root user can
// allocate), while "used" tracks Blocks-Bfree (space already consumed).
func SpaceUsageFromStatfs(stat syscall.Statfs_t) (totalBytes, availableBytes, usedBytes int64) {
	blockSize := int64(stat.Bsize)
	totalBytes = statfsBlocksToBytes(stat.Blocks, blockSize)
	availableBytes = statfsBlocksToBytes(stat.Bavail, blockSize)

	if stat.Blocks > stat.Bfree {
		usedBytes = statfsBlocksToBytes(stat.Blocks-stat.Bfree, blockSize)
	}
	if availableBytes > totalBytes {
		availableBytes = totalBytes
	}
	if usedBytes > totalBytes {
		usedBytes = totalBytes
	}

	return totalBytes, availableBytes, usedBytes
}

func statfsBlocksToBytes(blocks uint64, blockSize int64) int64 {
	if blocks == 0 || blockSize <= 0 {
		return 0
	}

	size := uint64(blockSize)
	// Guard the multiplication itself against wrapping uint64...
	if blocks > math.MaxUint64/size {
		return math.MaxInt64
	}
	// ...then clamp the product into the signed int64 return range.
	product := blocks * size
	if product > uint64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(product)
}
