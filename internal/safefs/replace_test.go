package safefs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteReplacingReplacesPlantedSymlink(t *testing.T) {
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
	f, err := os.CreateTemp(t.TempDir(), replaceTempPattern)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	base := filepath.Base(f.Name())
	if !strings.HasPrefix(base, ".tmp-") || strings.Contains(base, "backup-") {
		t.Fatalf("temp name %q must start with .tmp- and carry no backup- part", base)
	}
}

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
