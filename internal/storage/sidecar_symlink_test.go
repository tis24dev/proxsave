package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/types"
)

// BACKUP_PATH may be on a share another host writes: a sidecar replaced there by a symlink
// to a local file must not be copied or uploaded as if it were the sidecar.
func plantSidecarLink(t *testing.T, archive string) string {
	t.Helper()
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := archive + ".metadata.sha256"
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func TestSecondaryStoreDoesNotCopyASymlinkedSidecar(t *testing.T) {
	srcDir := t.TempDir()
	destDir := t.TempDir()
	archive, _ := writeBackupSet(t, srcDir, false)
	link := plantSidecarLink(t, archive)

	cfg := &config.Config{SecondaryEnabled: true, SecondaryPath: destDir}
	s, err := NewSecondaryStorage(cfg, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	s.fsInfo = &FilesystemInfo{Path: destDir, Type: FilesystemExt4}
	if err := s.Store(context.Background(), archive, &types.BackupMetadata{}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(destDir, filepath.Base(link))); !os.IsNotExist(err) {
		t.Fatalf("the symlinked sidecar was copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, filepath.Base(archive))); err != nil {
		t.Fatalf("the archive must still be stored: %v", err)
	}
}

func TestSecondaryCopyFileRefusesASymlinkSource(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "src")
	if err := os.Symlink(secret, src); err != nil {
		t.Fatal(err)
	}
	s, err := NewSecondaryStorage(&config.Config{SecondaryEnabled: true, SecondaryPath: t.TempDir()}, newTestLogger(), "")
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "out")
	if err := s.copyFile(context.Background(), src, dest, nil); err == nil {
		t.Fatal("copyFile followed a symlink source")
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("dest exists: %v", err)
	}
}

func TestCloudStoreDoesNotUploadASymlinkedSidecar(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	link := plantSidecarLink(t, archive)
	if err := cs.Store(context.Background(), archive, nil); err != nil {
		t.Fatalf("Store: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, filepath.Base(link))); !os.IsNotExist(err) {
		t.Fatalf("the symlinked sidecar was uploaded: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.Base(archive))); err != nil {
		t.Fatalf("the archive must still be uploaded: %v", err)
	}
}
