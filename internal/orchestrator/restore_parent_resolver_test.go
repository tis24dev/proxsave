package orchestrator

import (
	"archive/tar"
	"os"
	"path/filepath"
	"testing"
)

func TestParentResolver_CachesAndIsDroppedWhenTheRunChangesWhereThingsResolve(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	canonicalRoot, _ := filepath.EvalSymlinks(root)
	rpMkdirs(t, root, "a/sub", "b")
	lexical := filepath.Join(canonicalRoot, "a", "sub")
	resolve := func(r *parentResolver) string {
		got, err := r.parent(canonicalRoot, root, lexical)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	swap := func() { // a becomes a symlink to b behind the cache's back
		if err := os.RemoveAll(filepath.Join(root, "a")); err != nil {
			t.Fatal(err)
		}
		rpMkdirs(t, root, "b/sub")
		if err := os.Symlink("b", filepath.Join(root, "a")); err != nil {
			t.Fatal(err)
		}
	}
	wantReal, wantSwapped := lexical, filepath.Join(canonicalRoot, "b", "sub")

	for name, header := range map[string]*tar.Header{
		"symlink written":              {Name: "./elsewhere", Typeflag: tar.TypeSymlink},
		"file over an ancestor":        {Name: "./a", Typeflag: tar.TypeReg},
		"hardlink over the cached dir": {Name: "./a/sub", Typeflag: tar.TypeLink},
	} {
		t.Run(name, func(t *testing.T) {
			rpMkdirs(t, root, "a/sub")
			_ = os.Remove(filepath.Join(root, "a"))
			rpMkdirs(t, root, "a/sub")
			r := newParentResolver(root)
			if got := resolve(r); got != wantReal {
				t.Fatalf("first resolve=%s; want %s", got, wantReal)
			}
			swap()
			if got := resolve(r); got != wantReal {
				t.Fatalf("the cache was not used: %s", got)
			}
			r.wrote(header)
			if got := resolve(r); got != wantSwapped {
				t.Fatalf("after %s the cache must be dropped: got %s want %s", name, got, wantSwapped)
			}
			_ = os.Remove(filepath.Join(root, "a"))
		})
	}

	t.Run("unrelated file keeps the cache", func(t *testing.T) {
		rpMkdirs(t, root, "a/sub")
		r := newParentResolver(root)
		resolve(r)
		r.wrote(&tar.Header{Name: "./a/sub/file", Typeflag: tar.TypeReg})
		r.wrote(&tar.Header{Name: "./zzz", Typeflag: tar.TypeReg})
		if len(r.parents) != 1 {
			t.Fatal("an unrelated write dropped the cache")
		}
	})
}
