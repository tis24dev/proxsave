package orchestrator

import (
	"archive/tar"
	"strings"
	"testing"
)

// A very deep name in an archive without symlinks costs the same as a shallow one:
// the ancestor walk has nothing to look up and allocates nothing per segment.
func TestFindUnsafeRestoreEntries_DeepNameWithoutSymlinksDoesNotAllocatePerSegment(t *testing.T) {
	deep := "./" + strings.Repeat("d/", 20000) + "f"
	shallow := "./d/f"
	deepEntries := []restoreArchiveEntry{{name: deep, typeflag: tar.TypeReg}}
	shallowEntries := []restoreArchiveEntry{{name: shallow, typeflag: tar.TypeReg}}

	total, _, symlinks := findUnsafeRestoreEntries(deepEntries, "")
	if total != 0 || symlinks != 0 {
		t.Fatalf("total=%d symlinks=%d; want 0 0", total, symlinks)
	}
	deepAllocs := testing.AllocsPerRun(20, func() { findUnsafeRestoreEntries(deepEntries, "") })
	shallowAllocs := testing.AllocsPerRun(20, func() { findUnsafeRestoreEntries(shallowEntries, "") })
	if deepAllocs > shallowAllocs+2 {
		t.Fatalf("deep name allocates %.0f, shallow %.0f: cost grows with depth", deepAllocs, shallowAllocs)
	}
}

// Same answers as the walk over a list of ancestors: shortest link wins, a link
// below a link is still found, a directory entry is judged on its own name too.
func TestFindUnsafeRestoreEntries_AncestorWalkKeepsItsAnswers(t *testing.T) {
	entries := []restoreArchiveEntry{
		{name: "./a/s", typeflag: tar.TypeSymlink, linkname: "/x"},
		{name: "./a/s/b/t", typeflag: tar.TypeSymlink, linkname: "/y"},
		{name: "./a/s/b/t/c", typeflag: tar.TypeReg},
		{name: "./a/s/b", typeflag: tar.TypeDir},
		{name: "./a/s", typeflag: tar.TypeDir},
		{name: "./a/sx/f", typeflag: tar.TypeReg},
		{name: "./a/other", typeflag: tar.TypeReg},
		{name: "./h", typeflag: tar.TypeLink, linkname: "./a/s/f"},
		{name: "./h2", typeflag: tar.TypeLink, linkname: "./a/s"},
	}
	total, listed, symlinks := findUnsafeRestoreEntries(entries, "")
	if symlinks != 2 {
		t.Fatalf("symlinks=%d; want 2", symlinks)
	}
	want := map[string]string{
		"./a/s/b/t":   "./a/s",
		"./a/s/b/t/c": "./a/s",
		"./a/s/b":     "./a/s",
		"./a/s":       "./a/s",
		"./h":         "./a/s",
	}
	if total != len(want) || len(listed) != len(want) {
		t.Fatalf("total=%d listed=%d; want %d", total, len(listed), len(want))
	}
	for _, l := range listed {
		if via, ok := want[l.entry.name]; !ok || via != l.via {
			t.Errorf("entry %s via %q; want %q (known=%v)", l.entry.name, l.via, via, ok)
		}
	}
}
