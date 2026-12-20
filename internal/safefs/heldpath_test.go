package safefs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOpenHeldRegularRefusesWhatIsNotARegularFile(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, err := OpenHeldDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	for _, name := range []string{"sub", "link", "fifo"} {
		f, err := OpenHeldRegular(dir, name, filepath.Join(root, name))
		if !errors.Is(err, ErrNotRegular) || f != nil {
			t.Errorf("%s: f=%v err=%v, want ErrNotRegular", name, f, err)
		}
	}
	if _, err := OpenHeldRegular(dir, "missing", "missing"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: err=%v, want not-exist", err)
	}
}

// The held descriptors need no read permission, and the errors carry the configured path,
// never /proc/self/fd/<n>.
func TestHeldChownChmodWithoutReadPermission(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "f")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o200); err != nil {
		t.Fatal(err)
	}
	dir, err := OpenHeldDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	f, err := OpenHeldRegular(dir, "f", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := ChownHeld(f, file, os.Getuid(), os.Getgid()); err != nil {
		t.Fatalf("ChownHeld: %v", err)
	}
	if err := ChmodHeld(f, file, 0o640); err != nil {
		t.Fatalf("ChmodHeld: %v", err)
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v, want 0640", fi.Mode().Perm())
	}
	if os.Geteuid() != 0 {
		err := ChownHeld(f, file, 0, 0)
		var pe *os.PathError
		if !errors.As(err, &pe) || pe.Path != file || pe.Op != "chown" || !errors.Is(err, syscall.EPERM) {
			t.Fatalf("ChownHeld to root: %v, want a chown PathError on %s with EPERM", err, file)
		}
	}
}
