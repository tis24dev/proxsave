package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/config"
)

// The cause an operator reads after a permission pass that could not read a path is the
// one the lookup by path gave before the held resolution: the operation, the configured
// path, the system error; never a descriptor path or a bare component.
func permissionsLog(t *testing.T, path string) (string, backupPermissionsOutcome) {
	t.Helper()
	usr, grp := currentUserGroup(t)
	cfg := &config.Config{BackupUser: usr, BackupGroup: grp, BackupPath: path, FsIoTimeoutSeconds: 5}
	logger, buf := bufLogger()
	out := applyBackupPermissionsOutcome(context.Background(), cfg, logger, false)
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, "/proc/self/fd") && !strings.Contains(l, " DEBUG ") {
			t.Errorf("a descriptor path reached the operator: %s", l)
		}
	}
	return buf.String(), out
}

func wantLine(t *testing.T, log, want string) {
	t.Helper()
	for _, l := range strings.Split(log, "\n") {
		if strings.HasSuffix(l, want) {
			return
		}
	}
	t.Errorf("no line ends with %q in:\n%s", want, log)
}

func TestPermissionCausePathBelowAFile(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(file, "x")
	log, _ := permissionsLog(t, p)
	wantLine(t, log, "Permissions: failed to stat "+p+" (skipping): not a directory")
}

func TestPermissionCauseLinkLoop(t *testing.T) {
	base := t.TempDir()
	loop := filepath.Join(base, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	log, _ := permissionsLog(t, loop)
	wantLine(t, log, "Permissions: failed to stat "+loop+" (skipping): EvalSymlinks: too many links")
}

func TestPermissionCauseNoAccessToTheParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root has access everywhere")
	}
	base := t.TempDir()
	noacc := filepath.Join(base, "noacc")
	if err := os.MkdirAll(filepath.Join(noacc, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(noacc, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(noacc, 0o755) })
	p := filepath.Join(noacc, "x")
	log, _ := permissionsLog(t, p)
	wantLine(t, log, "Permissions: failed to stat "+p+" (skipping): lstat "+p+": permission denied")
}

func TestPermissionCauseDirectoryThatCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	base := t.TempDir()
	unr := filepath.Join(base, "unr")
	if err := os.Mkdir(unr, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unr, 0o755) })
	log, out := permissionsLog(t, unr)
	wantLine(t, log, "Failed to apply permissions on "+unr+": 1 entries could not be changed")
	if len(out.skipped) != 1 || out.skipped[0] != unr+" could not be changed" {
		t.Errorf("skipped = %v", out.skipped)
	}
}
