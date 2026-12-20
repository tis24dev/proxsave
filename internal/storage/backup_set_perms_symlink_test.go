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

// The permission pass runs as root over a directory that may be on a share another host
// writes: a symlink planted at a name of the backup set must not have the file it names
// chowned or chmodded.
func TestBackupSetPermissionsDoNotFollowPlantedSymlinks(t *testing.T) {
	dest := t.TempDir()
	outside := t.TempDir()
	archive := filepath.Join(dest, "pve1-backup-20261002-101010.tar.xz")
	if err := os.WriteFile(archive, []byte("real"), 0o644); err != nil {
		t.Fatal(err)
	}
	var victims []string
	for _, suffix := range []string{".sha256", ".manifest.json", ".bundle.tar"} {
		v := filepath.Join(outside, "victim"+suffix)
		if err := os.WriteFile(v, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(v, archive+suffix); err != nil {
			t.Fatal(err)
		}
		victims = append(victims, v)
	}

	var out bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&out)
	d := NewFilesystemDetector(logger)
	fsInfo := &FilesystemInfo{Path: dest, Type: FilesystemExt4, SupportsOwnership: true}
	warned := map[string]error{}
	setBackupSetPermissions(context.Background(), &config.Config{}, logger, d, fsInfo, archive, func(path string, err error) {
		warned[filepath.Base(path)] = err
		logPermissionsFailure(logger, path, err)
	})

	for _, v := range victims {
		if fi, err := os.Stat(v); err != nil || fi.Mode().Perm() != 0o644 {
			t.Errorf("%s: mode %v (%v), want 0644 untouched", v, fi.Mode().Perm(), err)
		}
	}
	for _, suffix := range []string{".sha256", ".manifest.json", ".bundle.tar"} {
		name := filepath.Base(archive) + suffix
		if warned[name] == nil {
			t.Errorf("no warning for the planted link %s", name)
		}
		line := "  Permissions failed: " + name + ": not a regular file"
		if strings.Count(out.String(), line) != 1 {
			t.Errorf("want exactly one %q in:\n%s", line, out.String())
		}
		if strings.Contains(out.String(), "Owner failed: "+name) {
			t.Errorf("a refused name must not report an owner failure:\n%s", out.String())
		}
	}
	// The regular archive still gets the mode; a missing name is silently skipped.
	if fi, err := os.Stat(archive); err != nil || fi.Mode().Perm() != backup.ArtifactFilePerm {
		t.Errorf("archive mode %v (%v), want %o", fi.Mode().Perm(), err, backup.ArtifactFilePerm)
	}
	if _, ok := warned[filepath.Base(archive)+".metadata"]; ok {
		t.Error("a missing name was reported")
	}
}
