package safefs

import (
	"context"
	"io/fs"
	"os"
	"path"
	"sort"
	"sync/atomic"
	"time"
)

// WalkRootBounded is WalkBounded over an *os.Root: the tree below the directory root holds
// is walked with root-relative names (the walked directory itself is "."), and every read
// goes through the root, so an entry swapped for a symlink that leaves the tree during the
// walk is refused by the kernel-backed confinement instead of followed. Like WalkBounded:
// each Lstat and ReadDir is bounded by timeout, a symlink is a leaf and never descended,
// a directory that cannot be read is reported to fn a second time with the error, and
// fs.SkipDir and fs.SkipAll are honoured. It never mutates anything. display names the
// root in timeout errors only.
func WalkRootBounded(ctx context.Context, root *os.Root, display string, timeout time.Duration, fn fs.WalkDirFunc) error {
	info, err := Run(ctx, "lstat", display, timeout, func() (fs.FileInfo, error) { return root.Lstat(".") })
	if err != nil {
		err = fn(".", nil, err)
		if err == fs.SkipDir || err == fs.SkipAll {
			return nil
		}
		return err
	}
	err = walkRootBounded(ctx, root, display, ".", fs.FileInfoToDirEntry(info), timeout, fn)
	if err == fs.SkipDir || err == fs.SkipAll {
		return nil
	}
	return err
}

func walkRootBounded(ctx context.Context, root *os.Root, display, rel string, d fs.DirEntry, timeout time.Duration, fn fs.WalkDirFunc) error {
	if err := fn(rel, d, nil); err != nil {
		if err == fs.SkipDir && d.IsDir() {
			return nil
		}
		return err
	}
	if !d.IsDir() {
		return nil
	}

	entries, err := Run(ctx, "readdir", path.Join(display, rel), timeout, func() ([]fs.DirEntry, error) {
		return (*rootReadDir.Load())(root, rel)
	})
	if err != nil {
		if cbErr := fn(rel, d, err); cbErr != nil && cbErr != fs.SkipDir {
			return cbErr
		}
		return nil
	}

	for _, entry := range entries {
		if ctx.Err() != nil {
			return normalizeContextErr(ctx, &TimeoutError{Op: "walk", Path: path.Join(display, rel), Timeout: effectiveTimeout(ctx, timeout)})
		}
		if err := walkRootBounded(ctx, root, display, path.Join(rel, entry.Name()), entry, timeout, fn); err != nil {
			if err == fs.SkipDir {
				break // SkipDir bubbling up from a file: skip the rest of THIS dir
			}
			return err // SkipAll or a real error aborts the whole walk
		}
	}
	return nil
}

// readRootDir lists rel inside root sorted by name. It goes through Root.Open and ReadDir
// because the fs.FS view of a Root refuses a name that is not valid UTF-8, which is a valid
// name on Linux.
func readRootDir(root *os.Root, rel string) ([]fs.DirEntry, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	entries, err := f.ReadDir(-1)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

// rootReadDir is readRootDir; a seam so a test can make a directory read hang like a dead
// mount. Atomic, because an abandoned worker may read it after the test restored it.
var rootReadDir atomic.Pointer[func(*os.Root, string) ([]fs.DirEntry, error)]

func init() { rootReadDir.Store(&readRootDirFn) }

var readRootDirFn = readRootDir

// SetRootReadDirForTest replaces the directory read of WalkRootBounded and returns the restore
// func. Test-only.
func SetRootReadDirForTest(fn func(root *os.Root, rel string) ([]fs.DirEntry, error)) (restore func()) {
	prev := rootReadDir.Swap(&fn)
	return func() { rootReadDir.Store(prev) }
}
