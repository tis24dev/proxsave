package safefs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestWriteReplacingReplacesPlantedSymlink(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "out.log")
	if err := os.Symlink(victim, dest); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileReplacing(nil, dest, []byte("new"), 0o640); err != nil {
		t.Fatalf("WriteFileReplacing: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("the file the link names was written: %q", b)
	}
	fi, err := os.Lstat(dest)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o640 {
		t.Fatalf("dest = %v, %v; want a regular 0640 file", fi, err)
	}
	if b, _ := os.ReadFile(dest); string(b) != "new" {
		t.Fatalf("dest content %q", b)
	}
	assertNoTemp(t, dir)
}

func TestWriteReplacingRemovesTempOnFillFailure(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "out")
	want := errors.New("boom")
	err := WriteReplacing(nil, dest, 0o600, func(w io.Writer) error {
		_, _ = w.Write([]byte("partial"))
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("dest exists after a failed write: %v", err)
	}
	assertNoTemp(t, dir)
}

func TestWriteReplacingRemovesTempOnRenameFailure(t *testing.T) {
	dir := t.TempDir()
	// A non-empty directory at the destination makes rename fail.
	dest := filepath.Join(dir, "out")
	if err := os.MkdirAll(filepath.Join(dest, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileReplacing(nil, dest, []byte("data"), 0o600); err == nil {
		t.Fatal("expected a rename failure")
	}
	assertNoTemp(t, dir)
}

func TestReplaceTempNameIsNotABackupOrLogName(t *testing.T) {
	var seen string
	fsys := recordingReplacer{onOpen: func(path string) { seen = filepath.Base(path) }}
	if err := WriteFileReplacing(fsys, filepath.Join(t.TempDir(), "out"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(seen, ".tmp-") || strings.Contains(seen, "backup-") {
		t.Fatalf("temp name %q must start with .tmp- and carry no backup- part", seen)
	}
}

// A share that refuses chmod must change nothing: the mode is perm masked by the umask,
// exactly what a plain create gives, and no chmod is ever sent.
func TestWriteReplacingModeIsPermMaskedByUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	dir := t.TempDir()
	dest := filepath.Join(dir, "out.log")
	if err := WriteFileReplacing(nil, dest, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600 (0640 masked by umask 077, no chmod)", fi.Mode().Perm())
	}
}

func TestWriteReplacingRetriesOnExistingTempName(t *testing.T) {
	dir := t.TempDir()
	opens, collide := 0, 3
	fsys := recordingReplacer{onOpen: func(string) { opens++ }, collide: &collide}
	if err := WriteFileReplacing(fsys, filepath.Join(dir, "out"), []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFileReplacing: %v", err)
	}
	if opens != 4 {
		t.Fatalf("opens = %d, want 3 EEXIST retries and one success", opens)
	}
	assertNoTemp(t, dir)
}

func TestWriteReplacingGivesUpOnPersistentCollision(t *testing.T) {
	collide := 1 << 30
	fsys := recordingReplacer{collide: &collide}
	err := WriteFileReplacing(fsys, filepath.Join(t.TempDir(), "out"), []byte("x"), 0o600)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("err = %v, want an exist error", err)
	}
}

// recordingReplacer is the os behaviour with a hook on each temp open and an optional
// number of leading EEXIST answers.
type recordingReplacer struct {
	onOpen  func(path string)
	collide *int
}

func (r recordingReplacer) OpenFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	if r.onOpen != nil {
		r.onOpen(path)
	}
	if r.collide != nil && *r.collide > 0 {
		*r.collide--
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EEXIST}
	}
	return os.OpenFile(path, flag, perm)
}
func (recordingReplacer) Rename(o, n string) error { return os.Rename(o, n) }
func (recordingReplacer) Remove(p string) error    { return os.Remove(p) }

func assertNoTemp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("leftover temp %s", e.Name())
		}
	}
}
