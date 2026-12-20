package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

func TestGenerateAndVerifyChecksum(t *testing.T) {
	logger := logging.New(types.LogLevelDebug, false)
	ctx := context.Background()

	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "test.txt")
	content := []byte("checksum-test-content")

	if err := os.WriteFile(filePath, content, 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	checksum, err := GenerateChecksumBounded(ctx, logger, filePath, 0)
	if err != nil {
		t.Fatalf("GenerateChecksumBounded failed: %v", err)
	}
	if checksum == "" {
		t.Fatal("checksum should not be empty")
	}

	ok, err := VerifyChecksumBounded(ctx, logger, filePath, checksum, 0)
	if err != nil {
		t.Fatalf("VerifyChecksumBounded failed: %v", err)
	}
	if !ok {
		t.Fatal("expected checksum verification to succeed")
	}

	// Modify file and ensure verification fails
	if err := os.WriteFile(filePath, []byte("modified"), 0644); err != nil {
		t.Fatalf("failed to modify test file: %v", err)
	}

	ok, err = VerifyChecksumBounded(ctx, logger, filePath, checksum, 0)
	if err != nil {
		t.Fatalf("VerifyChecksumBounded after modification failed: %v", err)
	}
	if ok {
		t.Fatal("expected checksum verification to fail after modification")
	}
}

func TestCreateAndLoadManifest(t *testing.T) {
	logger := logging.New(types.LogLevelInfo, false)
	ctx := context.Background()

	tmpDir := t.TempDir()
	manifestPath := filepath.Join(tmpDir, "manifest.json")

	manifest := &Manifest{
		ArchivePath:      "/opt/proxsave/backup/test.tar.xz",
		ArchiveSize:      1024,
		SHA256:           "abc123",
		CreatedAt:        time.Now().UTC().Truncate(time.Second),
		CompressionType:  "xz",
		CompressionLevel: 6,
		CompressionMode:  "ultra",
		ProxmoxType:      "pbs",
		ProxmoxTargets:   []string{"pbs"},
		ProxmoxVersion:   "7.4-3",
		Hostname:         "test-host",
		ScriptVersion:    "0.2.0",
		EncryptionMode:   "age",
		ClusterMode:      "cluster",
	}

	if err := CreateManifest(ctx, logger, manifest, manifestPath); err != nil {
		t.Fatalf("CreateManifest failed: %v", err)
	}

	loaded, err := LoadManifest(manifestPath)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}

	if loaded.ArchivePath != manifest.ArchivePath {
		t.Errorf("ArchivePath mismatch: got %s, want %s", loaded.ArchivePath, manifest.ArchivePath)
	}
	if loaded.SHA256 != manifest.SHA256 {
		t.Errorf("SHA256 mismatch: got %s, want %s", loaded.SHA256, manifest.SHA256)
	}
	if loaded.CompressionType != manifest.CompressionType {
		t.Errorf("CompressionType mismatch: got %s, want %s", loaded.CompressionType, manifest.CompressionType)
	}
	if loaded.CompressionLevel != manifest.CompressionLevel {
		t.Errorf("CompressionLevel mismatch: got %d, want %d", loaded.CompressionLevel, manifest.CompressionLevel)
	}
	if loaded.CompressionMode != manifest.CompressionMode {
		t.Errorf("CompressionMode mismatch: got %s, want %s", loaded.CompressionMode, manifest.CompressionMode)
	}
	if loaded.Hostname != manifest.Hostname {
		t.Errorf("Hostname mismatch: got %s, want %s", loaded.Hostname, manifest.Hostname)
	}
	if loaded.ScriptVersion != manifest.ScriptVersion {
		t.Errorf("ScriptVersion mismatch: got %s, want %s", loaded.ScriptVersion, manifest.ScriptVersion)
	}
	if loaded.EncryptionMode != manifest.EncryptionMode {
		t.Errorf("EncryptionMode mismatch: got %s, want %s", loaded.EncryptionMode, manifest.EncryptionMode)
	}
	if loaded.ClusterMode != manifest.ClusterMode {
		t.Errorf("ClusterMode mismatch: got %s, want %s", loaded.ClusterMode, manifest.ClusterMode)
	}
	if len(loaded.ProxmoxTargets) != len(manifest.ProxmoxTargets) {
		t.Errorf("ProxmoxTargets length mismatch: got %d, want %d", len(loaded.ProxmoxTargets), len(manifest.ProxmoxTargets))
	} else {
		for i := range loaded.ProxmoxTargets {
			if loaded.ProxmoxTargets[i] != manifest.ProxmoxTargets[i] {
				t.Errorf("ProxmoxTargets mismatch at %d: got %s, want %s", i, loaded.ProxmoxTargets[i], manifest.ProxmoxTargets[i])
			}
		}
	}
	if loaded.ProxmoxVersion != manifest.ProxmoxVersion {
		t.Errorf("ProxmoxVersion mismatch: got %s, want %s", loaded.ProxmoxVersion, manifest.ProxmoxVersion)
	}
}

func TestLoadManifestLegacy(t *testing.T) {
	tmpDir := t.TempDir()
	archivePath := filepath.Join(tmpDir, "backup.tar.xz")
	if err := os.WriteFile(archivePath, []byte("legacy data"), 0644); err != nil {
		t.Fatalf("failed to write archive: %v", err)
	}

	metadata := `COMPRESSION_TYPE=xz
COMPRESSION_LEVEL=6
PROXMOX_TYPE=pve
HOSTNAME=legacy-host
SCRIPT_VERSION=legacy-1.0
ENCRYPTION_MODE=age
`
	metadataPath := archivePath + ".metadata"
	if err := os.WriteFile(metadataPath, []byte(metadata), 0644); err != nil {
		t.Fatalf("failed to write metadata: %v", err)
	}
	expectedSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaPath := archivePath + ".sha256"
	if err := os.WriteFile(shaPath, []byte(expectedSHA+" "+filepath.Base(archivePath)), 0644); err != nil {
		t.Fatalf("failed to write sha file: %v", err)
	}

	manifest, err := LoadManifest(metadataPath)
	if err != nil {
		t.Fatalf("LoadManifest legacy failed: %v", err)
	}
	if manifest.ArchivePath != archivePath {
		t.Fatalf("ArchivePath = %s; want %s", manifest.ArchivePath, archivePath)
	}
	if manifest.CompressionType != "xz" || manifest.CompressionLevel != 6 {
		t.Fatalf("compression fields not preserved: %+v", manifest)
	}
	if manifest.Hostname != "legacy-host" || manifest.ScriptVersion != "legacy-1.0" {
		t.Fatalf("legacy metadata not parsed correctly: %+v", manifest)
	}
	if manifest.SHA256 != expectedSHA {
		t.Fatalf("expected SHA256 from sidecar, got %q", manifest.SHA256)
	}
	if manifest.EncryptionMode != "age" {
		t.Fatalf("expected ENCRYPTION_MODE=age, got %q", manifest.EncryptionMode)
	}
	if manifest.ArchiveSize == 0 {
		t.Fatalf("ArchiveSize should be filled from archive stat")
	}
	if manifest.CreatedAt.IsZero() {
		t.Fatalf("CreatedAt should be derived from archive mod time")
	}
}

func TestLoadManifestLegacyDetectsAgeByExtension(t *testing.T) {
	tmpDir := t.TempDir()
	archivePath := filepath.Join(tmpDir, "backup.tar.age")
	if err := os.WriteFile(archivePath, []byte("encrypted data"), 0644); err != nil {
		t.Fatalf("failed to write archive: %v", err)
	}
	metadataPath := archivePath + ".metadata"
	if err := os.WriteFile(metadataPath, []byte("COMPRESSION_TYPE=xz\n"), 0644); err != nil {
		t.Fatalf("failed to write metadata: %v", err)
	}

	manifest, err := LoadManifest(metadataPath)
	if err != nil {
		t.Fatalf("LoadManifest legacy age fallback failed: %v", err)
	}
	if manifest.EncryptionMode != "age" {
		t.Fatalf("expected encryption mode derived from .age extension, got %q", manifest.EncryptionMode)
	}
}

func TestLoadManifestInvalidFile(t *testing.T) {
	tmpDir := t.TempDir()
	manifestPath := filepath.Join(tmpDir, "invalid.json")
	if err := os.WriteFile(manifestPath, []byte("{invalid"), 0644); err != nil {
		t.Fatalf("failed to write invalid manifest: %v", err)
	}
	if _, err := LoadManifest(manifestPath); err == nil {
		t.Fatal("expected LoadManifest to fail for invalid JSON")
	}
}

func TestCreateManifestDoesNotFollowPlantedSymlink(t *testing.T) {
	share := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(share, "h-backup-20261220-020000.tar.manifest.json")
	if err := os.Symlink(victim, out); err != nil {
		t.Fatal(err)
	}

	logger := logging.New(types.LogLevelError, false)
	if err := CreateManifest(context.Background(), logger, &Manifest{ArchivePath: "x"}, out); err != nil {
		t.Fatalf("CreateManifest: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("the file the planted link names was changed: %q", b)
	}
	fi, err := os.Lstat(out)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("manifest is %v, %v; want a regular 0600 file", fi, err)
	}
}
