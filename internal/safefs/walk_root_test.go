package safefs

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func TestWalkRootBoundedVisitsTheTreeAndNeverDescendsALink(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "a", "link")); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	var seen []string
	err = WalkRootBounded(context.Background(), r, dir, time.Second, func(rel string, d fs.DirEntry, werr error) error {
		if werr != nil {
			t.Errorf("%s: %v", rel, werr)
		}
		seen = append(seen, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(seen)
	want := []string{".", "a", "a/b", "a/f", "a/link"}
	if len(seen) != len(want) {
		t.Fatalf("seen %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("seen %v, want %v", seen, want)
		}
	}
}

// A name that is not valid UTF-8 is a valid Linux name: it is walked, not refused.
func TestWalkRootBoundedWalksANameThatIsNotUTF8(t *testing.T) {
	dir := t.TempDir()
	odd := "caf\xe9"
	if err := os.MkdirAll(filepath.Join(dir, odd), 0o755); err != nil {
		t.Skipf("the filesystem refuses the name: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, odd, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	var seen []string
	err = WalkRootBounded(context.Background(), r, dir, time.Second, func(rel string, d fs.DirEntry, werr error) error {
		if werr != nil {
			t.Errorf("%q: %v", rel, werr)
		}
		seen = append(seen, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(seen)
	want := []string{".", odd, odd + "/f"}
	if len(seen) != len(want) || seen[1] != want[1] || seen[2] != want[2] {
		t.Fatalf("seen %q, want %q", seen, want)
	}
}
