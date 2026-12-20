// Package orchestrator coordinates backup, restore, decrypt, and related workflows.
package orchestrator

import (
	"archive/tar"
	"errors"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tis24dev/proxsave/internal/logging"
)

// errUnsafeRestoreArchive stops a restore before it writes anything: the archive
// holds entries built to land outside the paths they name.
var errUnsafeRestoreArchive = errors.New("unsafe paths in the backup, nothing restored")

// maxUnsafeEntriesListed is how many unsafe entries the restore names before it
// only counts the rest.
const maxUnsafeEntriesListed = 5

// restoreArchiveEntry is what the safety check keeps of one tar header.
type restoreArchiveEntry struct {
	name     string
	typeflag byte
	linkname string
}

type unsafeRestoreEntry struct {
	entry restoreArchiveEntry
	// via is the symlink of the archive the entry passes through; empty when the
	// entry is unsafe for a ".." segment.
	via string
}

// hasDotDotSegment reports whether a tar name has a ".." segment once it is
// trimmed the way the write path trims it.
func hasDotDotSegment(name string) bool {
	for _, seg := range strings.Split(strings.TrimSpace(name), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// restoreEntryCleanName is the archive-relative name an entry is written at.
// Callers have already refused names with a ".." segment.
func restoreEntryCleanName(name string) string {
	clean := path.Clean(strings.TrimSpace(name))
	clean = strings.TrimLeft(clean, "/")
	if clean == "." {
		return ""
	}
	return clean
}

// properAncestors lists the cleaned names above a cleaned name, shortest first.
func properAncestors(clean string) []string {
	parts := strings.Split(clean, "/")
	out := make([]string, 0, len(parts))
	for i := 1; i < len(parts); i++ {
		out = append(out, strings.Join(parts[:i], "/"))
	}
	return out
}

// findUnsafeRestoreEntries returns the entries that could be written outside the
// paths they name: a ".." segment in the name (or in a hardlink's link name), or a
// path that passes through a symlink of the same archive, wherever in the archive
// that symlink sits. It returns the total count and the first maxUnsafeEntriesListed.
func findUnsafeRestoreEntries(entries []restoreArchiveEntry, legacyPrefix string) (total int, listed []unsafeRestoreEntry, symlinks int) {
	remap := func(name string) string {
		if legacyPrefix == "" {
			return name
		}
		mapped, _ := remapLegacyPVEEntry(name, legacyPrefix)
		return mapped
	}

	links := map[string]string{} // cleaned symlink name -> name as stored
	for _, e := range entries {
		if e.typeflag != tar.TypeSymlink || hasDotDotSegment(e.name) {
			continue
		}
		clean := restoreEntryCleanName(remap(e.name))
		if clean == "" {
			continue
		}
		symlinks++
		if _, seen := links[clean]; !seen {
			links[clean] = e.name
		}
	}

	record := func(e restoreArchiveEntry, via string) {
		total++
		if len(listed) < maxUnsafeEntriesListed {
			listed = append(listed, unsafeRestoreEntry{entry: e, via: via})
		}
	}
	throughLink := func(clean string, includeSelf bool) string {
		for _, anc := range properAncestors(clean) {
			if stored, ok := links[anc]; ok {
				return stored
			}
		}
		if stored, ok := links[clean]; ok && includeSelf {
			return stored
		}
		return ""
	}

	for _, e := range entries {
		if hasDotDotSegment(e.name) || (e.typeflag == tar.TypeLink && hasDotDotSegment(e.linkname)) {
			record(e, "")
			continue
		}
		clean := restoreEntryCleanName(remap(e.name))
		if clean == "" {
			continue
		}
		if via := throughLink(clean, e.typeflag == tar.TypeDir); via != "" {
			record(e, via)
			continue
		}
		if e.typeflag == tar.TypeLink {
			if linkClean := restoreEntryCleanName(remap(e.linkname)); linkClean != "" {
				if via := throughLink(linkClean, false); via != "" {
					record(e, via)
				}
			}
		}
	}
	return total, listed, symlinks
}

// displayRestoreEntryName shows an archive name the way the operator can trust it:
// a name with characters a terminal could act on is quoted, any other is as stored.
func displayRestoreEntryName(name string) string {
	if utf8.ValidString(name) && strings.IndexFunc(name, func(r rune) bool { return !strconv.IsPrint(r) }) < 0 {
		return name
	}
	return strconv.Quote(name)
}

// stopOnUnsafeRestoreEntries logs what the archive holds that cannot be restored
// safely and returns errUnsafeRestoreArchive; it returns nil for a safe archive.
func stopOnUnsafeRestoreEntries(entries []restoreArchiveEntry, legacyPrefix string, logger *logging.Logger) error {
	total, listed, symlinks := findUnsafeRestoreEntries(entries, legacyPrefix)
	logger.Debug("Archive safety scan: %d entries, %d symlinks, %d unsafe", len(entries), symlinks, total)
	if total == 0 {
		return nil
	}
	for _, u := range listed {
		logger.Debug("Unsafe entry: name=%q type=%q link=%q via=%q", u.entry.name, string(rune(u.entry.typeflag)), u.entry.linkname, u.via)
	}
	for _, u := range listed {
		name := displayRestoreEntryName(u.entry.name)
		if u.via == "" {
			logger.Info("  %s: \"..\" in the path", name)
			continue
		}
		logger.Info("  %s: inside %s, a symlink from this backup", name, displayRestoreEntryName(u.via))
	}
	if total > len(listed) {
		logger.Info("  %d more", total-len(listed))
	}
	return errUnsafeRestoreArchive
}
