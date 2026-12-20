package storage

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

func runBackupSetPerms(t *testing.T, archive string) string {
	t.Helper()
	var out bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&out)
	d := NewFilesystemDetector(logger)
	fsInfo := &FilesystemInfo{Path: filepath.Dir(archive), Type: FilesystemExt4, SupportsOwnership: true}
	setBackupSetPermissions(context.Background(), &config.Config{}, logger, d, fsInfo, archive, func(path string, err error) {
		logPermissionsFailure(logger, path, err)
	})
	return out.String()
}

// The pass needs no read permission: a file the caller cannot read still gets its mode and
// a failed chown is still reported, as when the pass worked by path (a root squashed by the
// server can chown and chmod what it cannot read).
func TestBackupSetPermissionsNeedNoReadPermissionOnTheFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file; the failure needs an unprivileged run")
	}
	dest := t.TempDir()
	archive := filepath.Join(dest, "pve1-backup-20261002-101010.tar.xz")
	if err := os.WriteFile(archive, []byte("real"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(archive, 0o200); err != nil {
		t.Fatal(err)
	}
	log := runBackupSetPerms(t, archive)
	if fi, err := os.Stat(archive); err != nil || fi.Mode().Perm() != backup.ArtifactFilePerm {
		t.Fatalf("mode %v (%v), want %o set on an unreadable file", fi.Mode().Perm(), err, backup.ArtifactFilePerm)
	}
	line := "  Owner failed: " + filepath.Base(archive) + ": operation not permitted"
	if !strings.Contains(log, line) {
		t.Fatalf("want %q in:\n%s", line, log)
	}
}

// The destination folder may be searchable but not readable: the pass holds it without
// reading it.
func TestBackupSetPermissionsNeedNoReadPermissionOnTheFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory; the failure needs an unprivileged run")
	}
	dest := t.TempDir()
	archive := filepath.Join(dest, "pve1-backup-20261002-101010.tar.xz")
	if err := os.WriteFile(archive, []byte("real"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dest, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dest, 0o700) })
	log := runBackupSetPerms(t, archive)
	if fi, err := os.Stat(archive); err != nil || fi.Mode().Perm() != backup.ArtifactFilePerm {
		t.Fatalf("mode %v (%v), want %o set in a folder that cannot be read", fi.Mode().Perm(), err, backup.ArtifactFilePerm)
	}
	if !strings.Contains(log, "Owner failed: "+filepath.Base(archive)) {
		t.Fatalf("the failed chown is not reported:\n%s", log)
	}
}

// The pass works on the folder it holds: the configured folder replaced by another one after
// it was held changes nothing for the open, the chown and the chmod of the names under it.
func TestBackupSetPermissionsActOnTheHeldFolder(t *testing.T) {
	base := t.TempDir()
	dest := filepath.Join(base, "dest")
	moved := filepath.Join(base, "dest.moved")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dest, "pve1-backup-20261002-101010.tar.xz")
	if err := os.WriteFile(archive, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	prev := backupSetDirHeld
	t.Cleanup(func() { backupSetDirHeld = prev })
	backupSetDirHeld = func() {
		if err := os.Rename(dest, moved); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(dest, 0o755); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(archive, []byte("y"), 0o644); err != nil {
			t.Error(err)
		}
	}
	runBackupSetPerms(t, archive)
	if fi, err := os.Stat(filepath.Join(moved, filepath.Base(archive))); err != nil || fi.Mode().Perm() != backup.ArtifactFilePerm {
		t.Errorf("the held folder's file: mode %v (%v), want %o", fi.Mode().Perm(), err, backup.ArtifactFilePerm)
	}
	if fi, err := os.Stat(archive); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("the file in the folder that took the name afterwards: mode %v (%v), want 0644 untouched", fi.Mode().Perm(), err)
	}
}

// A name of the set that is a FIFO or a folder is refused with the fact line, nothing changed.
func TestBackupSetPermissionsRefuseAFifoAndAFolder(t *testing.T) {
	dest := t.TempDir()
	archive := filepath.Join(dest, "pve1-backup-20261002-101010.tar.xz")
	if err := os.WriteFile(archive, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifo := archive + ".sha256"
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	folder := archive + ".manifest.json"
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	log := runBackupSetPerms(t, archive)
	for _, name := range []string{filepath.Base(fifo), filepath.Base(folder)} {
		if want := "  Permissions failed: " + name + ": not a regular file"; !strings.Contains(log, want) {
			t.Errorf("missing %q in:\n%s", want, log)
		}
	}
	if fi, _ := os.Lstat(fifo); fi.Mode().Perm() != 0o644 {
		t.Errorf("the FIFO was chmodded to %v", fi.Mode().Perm())
	}
	if fi, _ := os.Lstat(folder); fi.Mode().Perm() != 0o755 {
		t.Errorf("the folder was chmodded to %v", fi.Mode().Perm())
	}
}

// The owner is set on the held file too, not on the path: the folder swapped after it was
// held keeps its own group.
func TestSetPermissionsAtChownsTheHeldFile(t *testing.T) {
	groups, err := os.Getgroups()
	if err != nil {
		t.Skipf("getgroups: %v", err)
	}
	gid := -1
	for _, g := range groups {
		if g != os.Getgid() {
			gid = g
		}
	}
	if gid < 0 {
		t.Skip("the caller has no supplementary group")
	}
	base := t.TempDir()
	dest := filepath.Join(base, "dest")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dest, "f")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := safefs.OpenHeldDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	moved := filepath.Join(base, "dest.moved")
	if err := os.Rename(dest, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := NewFilesystemDetector(newTestLogger())
	info := &FilesystemInfo{Type: FilesystemExt4, SupportsOwnership: true}
	if err := d.SetPermissionsAt(context.Background(), dir, "f", file, os.Getuid(), gid, 0o600, info); err != nil {
		t.Fatalf("SetPermissionsAt: %v", err)
	}
	groupOf := func(p string) int {
		var st syscall.Stat_t
		if err := syscall.Stat(p, &st); err != nil {
			t.Fatal(err)
		}
		return int(st.Gid)
	}
	if got := groupOf(filepath.Join(moved, "f")); got != gid {
		t.Errorf("the held file has group %d, want %d", got, gid)
	}
	if got := groupOf(file); got == gid {
		t.Errorf("the file at the configured path was chowned to group %d", gid)
	}
}
