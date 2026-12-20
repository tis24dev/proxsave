package storage

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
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
