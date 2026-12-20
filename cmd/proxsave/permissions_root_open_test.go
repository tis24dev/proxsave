package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type openatCall struct {
	name  string
	flags int
}

func recordOpenat(t *testing.T) *[]openatCall {
	t.Helper()
	var calls []openatCall
	prev := heldOpenat
	t.Cleanup(func() { heldOpenat = prev })
	heldOpenat = func(fd int, name string, flags int, mode uint32) (int, error) {
		calls = append(calls, openatCall{name, flags})
		return prev(fd, name, flags, mode)
	}
	return &calls
}

// An automount point that has not been triggered yet is only mounted by a lookup that is
// not O_PATH: every directory component must be tried with a real O_RDONLY|O_DIRECTORY
// open first. The automount itself is proven live, not here.
func TestResolveHeldDirOpensDirectoriesForReading(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "a", "b")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	calls := recordOpenat(t)
	h, err := resolveHeldDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	if len(*calls) == 0 {
		t.Fatal("no openat recorded")
	}
	first := map[string]int{}
	for _, c := range *calls {
		if _, ok := first[c.name]; !ok {
			first[c.name] = c.flags
		}
	}
	for _, name := range []string{"a", "b"} {
		f := first[name]
		if f&syscall.O_DIRECTORY == 0 || f&syscall.O_NOFOLLOW == 0 || f&oPath != 0 {
			t.Errorf("first open of %q used flags %#x, want O_RDONLY|O_DIRECTORY|O_NOFOLLOW without O_PATH", name, f)
		}
	}
}

// A symlink component fails the directory open (ELOOP/ENOTDIR) and is read through the
// O_PATH branch, then spliced.
func TestResolveHeldDirFollowsASymlinkComponent(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	h, err := resolveHeldDir(link)
	if err != nil {
		t.Fatalf("resolveHeldDir: %v", err)
	}
	defer h.close()
	want, _ := filepath.EvalSymlinks(real)
	if h.real != want {
		t.Fatalf("real = %q, want %q", h.real, want)
	}
}

// A directory the caller may search but not read cannot be opened for reading: the
// resolution falls back to O_PATH instead of reporting it missing.
func TestResolveHeldDirFallsBackToOPathWithoutReadPermission(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	base := t.TempDir()
	parent := filepath.Join(base, "noread")
	if err := os.MkdirAll(filepath.Join(parent, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	h, err := resolveHeldDir(filepath.Join(parent, "inner"))
	if err != nil {
		t.Fatalf("resolveHeldDir: %v", err)
	}
	h.close()
	h, err = resolveHeldDir(parent)
	if err != nil {
		t.Fatalf("resolveHeldDir on the unreadable directory: %v", err)
	}
	h.close()
}

func TestResolveHeldDirReportsAFileInTheMiddleAsNotADirectory(t *testing.T) {
	base := t.TempDir()
	f := filepath.Join(base, "file")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveHeldDir(filepath.Join(f, "x")); err == nil {
		t.Fatal("expected an error below a file")
	}
	if _, err := resolveHeldDir(f); err != errNotADirectory {
		t.Fatalf("err = %v, want errNotADirectory", err)
	}
}
