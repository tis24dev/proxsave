package safefs

import (
	"context"
	"io/fs"
	"os"
	"path"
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
		return fs.ReadDir(root.FS(), rel)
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
