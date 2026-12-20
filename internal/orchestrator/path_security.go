package orchestrator

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const maxPathSecuritySymlinkHops = 40

type pathResolutionErrorKind string

const (
	pathResolutionErrorSecurity    pathResolutionErrorKind = "security"
	pathResolutionErrorOperational pathResolutionErrorKind = "operational"
)

type pathResolutionError struct {
	kind  pathResolutionErrorKind
	msg   string
	cause error
}

func (e *pathResolutionError) Error() string {
	if e == nil {
		return ""
	}
	if e.cause != nil {
		return fmt.Sprintf("%s: %v", e.msg, e.cause)
	}
	return e.msg
}

func (e *pathResolutionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func newPathResolutionError(kind pathResolutionErrorKind, cause error, format string, args ...any) error {
	return &pathResolutionError{
		kind:  kind,
		msg:   fmt.Sprintf(format, args...),
		cause: cause,
	}
}

func newPathSecurityError(format string, args ...any) error {
	return newPathResolutionError(pathResolutionErrorSecurity, nil, format, args...)
}

func wrapPathOperationalError(cause error, format string, args ...any) error {
	return newPathResolutionError(pathResolutionErrorOperational, cause, format, args...)
}

func isPathSecurityError(err error) bool {
	var target *pathResolutionError
	return errors.As(err, &target) && target.kind == pathResolutionErrorSecurity
}

func isPathOperationalError(err error) bool {
	var target *pathResolutionError
	return errors.As(err, &target) && target.kind == pathResolutionErrorOperational
}

func resolvePathWithinRootFS(fsys FS, destRoot, candidate string) (string, error) {
	lexicalRoot, canonicalRoot, err := prepareRootPathsFS(fsys, destRoot)
	if err != nil {
		return "", err
	}

	candidateAbs, err := normalizeCandidateWithinRoot(lexicalRoot, canonicalRoot, candidate)
	if err != nil {
		return "", err
	}

	return resolvePathWithinPreparedRootFS(fsys, lexicalRoot, canonicalRoot, candidateAbs, true, maxPathSecuritySymlinkHops)
}

func resolvePathRelativeToBaseWithinRootFS(fsys FS, destRoot, baseDir, candidate string) (string, error) {
	lexicalRoot, canonicalRoot, err := prepareRootPathsFS(fsys, destRoot)
	if err != nil {
		return "", err
	}

	baseAbs, err := filepath.Abs(filepath.Clean(baseDir))
	if err != nil {
		return "", fmt.Errorf("resolve base directory: %w", err)
	}
	normalizedBaseDir, err := normalizeAbsolutePathWithinRoot(lexicalRoot, canonicalRoot, baseAbs)
	if err != nil {
		return "", err
	}

	// Resolve symlinks already present in the base directory before validating
	// a relative target against it. The kernel creates the new symlink under the
	// resolved parent directory, not the lexical parent path.
	canonicalBaseDir, err := resolvePathWithinPreparedRootFS(
		fsys,
		lexicalRoot,
		canonicalRoot,
		normalizedBaseDir,
		true,
		maxPathSecuritySymlinkHops,
	)
	if err != nil {
		return "", err
	}

	// The candidate is a symlink target: its ".." is applied where the path really
	// is after following the links before it, never textually across one.
	if filepath.IsAbs(candidate) {
		parts, err := absoluteTargetPartsWithinRoot(lexicalRoot, canonicalRoot, candidate)
		if err != nil {
			return "", err
		}
		return walkPathWithinRootFS(fsys, lexicalRoot, canonicalRoot, canonicalRoot, parts, true, maxPathSecuritySymlinkHops, candidate, nil)
	}
	return walkPathWithinRootFS(fsys, lexicalRoot, canonicalRoot, canonicalBaseDir, splitTargetPath(candidate), true, maxPathSecuritySymlinkHops, candidate, nil)
}

func prepareRootPathsFS(fsys FS, destRoot string) (string, string, error) {
	fsys = pathSecurityFS(fsys)

	cleanRoot := filepath.Clean(destRoot)
	absRoot, err := filepath.Abs(cleanRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolve destination root: %w", err)
	}

	canonicalRoot, err := resolvePathFromFilesystemRootFS(fsys, absRoot, true, maxPathSecuritySymlinkHops)
	if err != nil {
		return "", "", fmt.Errorf("resolve destination root: %w", err)
	}

	return absRoot, canonicalRoot, nil
}

func normalizeCandidateWithinRoot(lexicalRoot, canonicalRoot, candidate string) (string, error) {
	if filepath.IsAbs(candidate) {
		return normalizeAbsolutePathWithinRoot(lexicalRoot, canonicalRoot, filepath.Clean(candidate))
	}

	return filepath.Clean(filepath.Join(canonicalRoot, candidate)), nil
}

func normalizeAbsolutePathWithinRoot(lexicalRoot, canonicalRoot, candidateAbs string) (string, error) {
	rel, ok, err := relativePathWithinRoot(lexicalRoot, candidateAbs)
	if err != nil {
		return "", fmt.Errorf("cannot compute relative path: %w", err)
	}
	if ok {
		return filepath.Clean(filepath.Join(canonicalRoot, rel)), nil
	}

	rel, ok, err = relativePathWithinRoot(canonicalRoot, candidateAbs)
	if err != nil {
		return "", fmt.Errorf("cannot compute relative path: %w", err)
	}
	if ok {
		return filepath.Clean(filepath.Join(canonicalRoot, rel)), nil
	}

	return "", newPathSecurityError("resolved path escapes destination: %s", candidateAbs)
}

func resolvePathFromFilesystemRootFS(fsys FS, candidateAbs string, allowMissingTail bool, hopsRemaining int) (string, error) {
	root := string(os.PathSeparator)
	return resolvePathWithinPreparedRootFS(fsys, root, root, candidateAbs, allowMissingTail, hopsRemaining)
}

func resolvePathWithinPreparedRootFS(fsys FS, lexicalRoot, canonicalRoot, candidateAbs string, allowMissingTail bool, hopsRemaining int) (string, error) {
	fsys = pathSecurityFS(fsys)

	lexicalRoot = filepath.Clean(lexicalRoot)
	canonicalRoot = filepath.Clean(canonicalRoot)
	candidateAbs = filepath.Clean(candidateAbs)

	if !filepath.IsAbs(lexicalRoot) {
		return "", fmt.Errorf("destination root must be absolute: %s", lexicalRoot)
	}
	if !filepath.IsAbs(canonicalRoot) {
		return "", fmt.Errorf("destination root must be absolute: %s", canonicalRoot)
	}
	if !filepath.IsAbs(candidateAbs) {
		return "", fmt.Errorf("candidate path must be absolute: %s", candidateAbs)
	}

	if candidateAbs == canonicalRoot {
		return canonicalRoot, nil
	}
	// Containment is enforced here, before candidateAbs is split into components
	// and walked with Lstat/Readlink below, so the check dominates every use of
	// the untrusted path in this frame. relativePathWithinRoot performs the
	// equivalent filepath.Rel test, but it reports through a bool the caller
	// inspects, which static analysers (CodeQL go/zipslip) cannot follow.
	if !strings.HasPrefix(candidateAbs, restoreRootPrefix(canonicalRoot)) {
		return "", newPathSecurityError("resolved path escapes destination: %s", candidateAbs)
	}

	rel, ok, err := relativePathWithinRoot(canonicalRoot, candidateAbs)
	if err != nil {
		return "", fmt.Errorf("cannot compute relative path: %w", err)
	}
	if !ok {
		return "", newPathSecurityError("resolved path escapes destination: %s", candidateAbs)
	}
	if rel == "." {
		return canonicalRoot, nil
	}

	return walkPathWithinRootFS(fsys, lexicalRoot, canonicalRoot, canonicalRoot, splitRelativePath(rel), allowMissingTail, hopsRemaining, candidateAbs, nil)
}

// walkPathWithinRootFS resolves parts, taken from start, component by component.
// A symlink is expanded where it stands, so a ".." after it applies to the
// directory it points to, as the kernel does. Popping above canonicalRoot is a
// security error (a root of "/" has nothing above it, and the kernel keeps ".."
// there). A ".." after a component that does not exist pops that component. visit, when set,
// sees every physical location before it is looked at, links being expanded included.
func walkPathWithinRootFS(fsys FS, lexicalRoot, canonicalRoot, start string, parts []string, allowMissingTail bool, hopsRemaining int, candidateAbs string, visit func(next string) error) (string, error) {
	fsys = pathSecurityFS(fsys)
	rootPrefix := restoreRootPrefix(canonicalRoot)
	current := start
	queue := append([]string(nil), parts...)
	missing := false
	existing := current
	for len(queue) > 0 {
		part := queue[0]
		queue = queue[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if missing {
				// Pops a component that does not exist; back at the last existing
				// directory the walk looks at the filesystem again.
				current = filepath.Dir(current)
				if current == existing {
					missing = false
				}
				continue
			}
			if current == canonicalRoot {
				if canonicalRoot == string(os.PathSeparator) {
					continue
				}
				return "", newPathSecurityError("resolved path escapes destination: %s", filepath.Dir(current))
			}
			current = filepath.Dir(current)
			continue
		}

		next := filepath.Join(current, part)
		// Containment before every Lstat, in this frame, for static analysers.
		if !strings.HasPrefix(next, rootPrefix) {
			return "", newPathSecurityError("resolved path escapes destination: %s", next)
		}
		if visit != nil {
			if err := visit(next); err != nil {
				return "", err
			}
		}
		if missing {
			current = next
			continue
		}
		info, err := fsys.Lstat(next)
		if err != nil {
			if allowMissingTail && os.IsNotExist(err) {
				missing = true
				existing = current
				current = next
				continue
			}
			return "", wrapPathOperationalError(err, "lstat %s", next)
		}

		if info.Mode()&os.ModeSymlink != 0 {
			if hopsRemaining <= 0 {
				return "", newPathSecurityError("too many symlink resolutions for %s", candidateAbs)
			}
			hopsRemaining--
			target, err := fsys.Readlink(next)
			if err != nil {
				return "", wrapPathOperationalError(err, "readlink %s", next)
			}
			if filepath.IsAbs(target) {
				targetParts, err := absoluteTargetPartsWithinRoot(lexicalRoot, canonicalRoot, target)
				if err != nil {
					return "", err
				}
				current = canonicalRoot
				queue = append(targetParts, queue...)
			} else {
				// Relative to the directory that holds the link, which is current.
				queue = append(splitTargetPath(target), queue...)
			}
			continue
		}

		if !info.IsDir() && len(queue) > 0 {
			return "", newPathResolutionError(pathResolutionErrorOperational, nil, "path component is not a directory: %s", next)
		}
		current = next
	}
	if current != canonicalRoot && !strings.HasPrefix(current, rootPrefix) {
		return "", newPathSecurityError("resolved path escapes destination: %s", current)
	}
	return current, nil
}

// splitTargetPath splits a symlink target into the components to walk, dropping
// the empty and "." ones and keeping every "..".
func splitTargetPath(target string) []string {
	var parts []string
	for _, part := range strings.Split(filepath.ToSlash(target), "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	return parts
}

// absoluteTargetPartsWithinRoot returns the components of an absolute symlink
// target that follow the destination root, to be walked from the canonical root.
// The match is on the target as written, so a ".." before the root's own
// components is not collapsed into a match.
func absoluteTargetPartsWithinRoot(lexicalRoot, canonicalRoot, target string) ([]string, error) {
	parts := splitTargetPath(target)
	for _, root := range []string{lexicalRoot, canonicalRoot} {
		if rest, ok := trimRootComponents(parts, splitTargetPath(root)); ok {
			return rest, nil
		}
	}
	return nil, newPathSecurityError("resolved path escapes destination: %s", filepath.Clean(target))
}

func trimRootComponents(parts, root []string) ([]string, bool) {
	if len(parts) < len(root) {
		return nil, false
	}
	for i, comp := range root {
		if parts[i] != comp {
			return nil, false
		}
	}
	return parts[len(root):], true
}

func relativePathWithinRoot(root, candidate string) (string, bool, error) {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return "", false, err
	}
	if rel == "." {
		return rel, true, nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return rel, false, nil
	}
	return rel, true, nil
}

func splitRelativePath(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	return strings.Split(rel, string(os.PathSeparator))
}

func pathSecurityFS(fsys FS) FS {
	if fsys == nil {
		return osFS{}
	}
	return fsys
}
