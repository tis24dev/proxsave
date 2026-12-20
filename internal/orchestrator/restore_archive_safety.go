// Package orchestrator coordinates backup, restore, decrypt, and related workflows.
package orchestrator

import (
	"archive/tar"
	"errors"
	"fmt"
	"path"
	"path/filepath"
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

// canonicalRestoreEntryName is the one spelling of a tar name that every restore
// decision (skip policy, category filter, hardlink check) and the write use. It
// keeps the leading "./" or "/" and a trailing "/" of the name, so an honest name
// reads as before, and cleans the rest. A name with a ".." segment is refused: the
// backup never writes one, and its cleaned form names another path than the one
// the filters see. A name that is empty or only a root marker comes back as is.
func canonicalRestoreEntryName(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if hasDotDotSegment(s) {
		return "", fmt.Errorf("illegal path: %s", raw)
	}
	lead, rest := "", s
	switch {
	case strings.HasPrefix(s, "./"):
		lead, rest = "./", s[2:]
	case strings.HasPrefix(s, "/"):
		lead, rest = "/", s
	}
	clean := strings.TrimLeft(path.Clean(rest), "/")
	if clean == "" || clean == "." {
		return raw, nil
	}
	if strings.HasSuffix(s, "/") {
		clean += "/"
	}
	return lead + clean, nil
}

// extractedLinks tracks the symlinks one extraction created, by cleaned name, with
// the name each was stored under. A link restored from the backup is a leaf:
// nothing is written through it.
type extractedLinks map[string]string

// through returns the extracted symlink an entry would act through: one of its
// parents, itself when it is a directory, and for a hardlink the link name or any
// parent of it. It returns "" when the entry stays clear of them.
func (l extractedLinks) through(h *tar.Header) string {
	if len(l) == 0 {
		return ""
	}
	hit := func(name string, includeSelf bool) string {
		clean := restoreEntryCleanName(name)
		if clean == "" {
			return ""
		}
		for _, anc := range properAncestors(clean) {
			if stored, ok := l[anc]; ok {
				return stored
			}
		}
		if stored, ok := l[clean]; ok && includeSelf {
			return stored
		}
		return ""
	}
	if via := hit(h.Name, h.Typeflag == tar.TypeDir); via != "" {
		return via
	}
	if h.Typeflag == tar.TypeLink {
		return hit(h.Linkname, true)
	}
	return ""
}

// record notes a written entry: a symlink becomes a leaf to protect, anything
// else written under that name replaces it.
func (l extractedLinks) record(h *tar.Header) {
	clean := restoreEntryCleanName(h.Name)
	if clean == "" {
		return
	}
	if h.Typeflag == tar.TypeSymlink {
		l[clean] = h.Name
		return
	}
	delete(l, clean)
}

// canonicalizeRestoreHeader rewrites the name of a header, and the link name of a
// hardlink, to their canonical spelling. It refuses a ".." segment in either.
func canonicalizeRestoreHeader(header *tar.Header) error {
	name, err := canonicalRestoreEntryName(header.Name)
	if err != nil {
		return err
	}
	if header.Typeflag == tar.TypeLink {
		if hasDotDotSegment(header.Linkname) {
			return fmt.Errorf("illegal path: %s", header.Name)
		}
		link, err := canonicalRestoreEntryName(header.Linkname)
		if err != nil {
			return err
		}
		header.Linkname = link
	}
	header.Name = name
	return nil
}

// restoreEntryResolvedName returns the archive-relative name an entry really lands
// at once the symlinks the host already has are followed: in its parent
// directories, and in the name itself when followLast is set. moved is false when
// that is the name it already has, or when it cannot be worked out.
func restoreEntryResolvedName(destRoot, name string, followLast bool) (resolved string, moved bool) {
	sanitized, err := normalizeRestoreEntryName(name)
	if err != nil {
		return "", false
	}
	_, canonicalRoot, err := prepareRootPathsFS(restoreFS, destRoot)
	if err != nil {
		return "", false
	}
	lexical := filepath.Join(canonicalRoot, filepath.FromSlash(sanitized))
	var landed string
	if followLast {
		landed, err = resolvePathWithinRootFS(restoreFS, destRoot, lexical)
	} else {
		var parent string
		parent, err = resolvePathWithinRootFS(restoreFS, destRoot, filepath.Dir(lexical))
		landed = filepath.Join(parent, filepath.Base(lexical))
	}
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(canonicalRoot, landed)
	if err != nil {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	if rel == sanitized {
		return "", false
	}
	return rel, true
}

// hardlinkTargetAllowed reports whether a hardlink may alias link in a selective
// restore: the target belongs to a selected category by its name, and still does
// at the path it really resolves to when a host symlink is on the way. A category
// path behind the same host symlink (a merged /usr, /lib -> usr/lib) counts.
func hardlinkTargetAllowed(destRoot, link string, categories []Category) bool {
	if !restoreEntryMatchesCategories(link, categories) {
		return false
	}
	resolved, moved := restoreEntryResolvedName(destRoot, link, false)
	if !moved || restoreEntryMatchesCategories(resolved, categories) {
		return true
	}
	for _, cat := range categories {
		for _, p := range cat.Paths {
			if p == "" || strings.ContainsAny(p, "*?[") {
				continue
			}
			rp, ok := restoreEntryResolvedName(destRoot, p, true)
			if !ok {
				continue
			}
			if strings.HasSuffix(p, "/") {
				rp += "/"
			}
			if PathMatchesCategory(resolved, Category{Paths: []string{rp}}) {
				return true
			}
		}
	}
	return false
}
