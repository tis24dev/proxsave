package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadLegacyManifestWithShaAndFallbackEncryption(t *testing.T) {
	tmp := t.TempDir()
	archive := filepath.Join(tmp, "backup.tar.xz")
	if err := os.WriteFile(archive, []byte("payload"), 0o640); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	metadataPath := archive + ".metadata"
	legacyContent := strings.Join([]string{
		"COMPRESSION_TYPE=xz",
		"COMPRESSION_LEVEL=6",
		"PROXMOX_TYPE=pbs",
		"HOSTNAME=pbs-node",
		"SCRIPT_VERSION=1.0.0",
		// ENCRYPTION_MODE intentionally omitted to trigger fallback.
	}, "\n")
	if err := os.WriteFile(metadataPath, []byte(legacyContent), 0o640); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	expectedSHA := strings.Repeat("a", 64)
	shaLine := expectedSHA + "  " + filepath.Base(archive) + "\n"
	if err := os.WriteFile(archive+".sha256", []byte(shaLine), 0o640); err != nil {
		t.Fatalf("write sha256: %v", err)
	}

	m, err := LoadManifest(metadataPath)
	if err != nil {
		t.Fatalf("LoadManifest legacy: %v", err)
	}

	if m.ArchivePath != archive {
		t.Fatalf("ArchivePath = %s, want %s", m.ArchivePath, archive)
	}
	if m.CompressionType != "xz" || m.CompressionLevel != 6 {
		t.Fatalf("unexpected compression fields: type=%s level=%d", m.CompressionType, m.CompressionLevel)
	}
	if m.ProxmoxType != "pbs" || m.Hostname != "pbs-node" || m.ScriptVersion != "1.0.0" {
		t.Fatalf("unexpected metadata fields: %+v", m)
	}
	if m.EncryptionMode != "plain" {
		t.Fatalf("expected fallback encryption mode plain, got %s", m.EncryptionMode)
	}
	if m.SHA256 != expectedSHA {
		t.Fatalf("expected sha256 %s, got %s", expectedSHA, m.SHA256)
	}
	if time.Since(m.CreatedAt) > time.Minute {
		t.Fatalf("unexpected CreatedAt too old: %v", m.CreatedAt)
	}
}

func TestLoadLegacyManifestAgeFallbackFromExtension(t *testing.T) {
	tmp := t.TempDir()
	archive := filepath.Join(tmp, "backup.tar.xz.age")
	if err := os.WriteFile(archive, []byte("data"), 0o640); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	metadataPath := archive + ".metadata"
	if err := os.WriteFile(metadataPath, []byte("COMPRESSION_TYPE=xz\n"), 0o640); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	m, err := LoadManifest(metadataPath)
	if err != nil {
		t.Fatalf("LoadManifest age fallback: %v", err)
	}
	if m.EncryptionMode != "age" {
		t.Fatalf("expected EncryptionMode=age from extension, got %s", m.EncryptionMode)
	}
}

func TestLoadManifestInvalidJSONError(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "manifest.json")
	if err := os.WriteFile(path, []byte("{"), 0o640); err != nil {
		t.Fatalf("write invalid json: %v", err)
	}
	_, err := LoadManifest(path)
	if err == nil {
		t.Fatalf("expected error for invalid JSON manifest")
	}
	if strings.Contains(err.Error(), "(<nil>)") {
		t.Fatalf("error message should include JSON parse cause, not <nil>; got: %v", err)
	}
	if !strings.Contains(err.Error(), "failed to parse manifest as JSON") {
		t.Fatalf("unexpected error format; got: %v", err)
	}
}

// A sidecar that opens with "{" is JSON: when it is broken the legacy reader is never tried,
// whatever its archive does or does not look like.
func TestLoadManifestBrokenJSONSidecarNeverFallsBackToLegacy(t *testing.T) {
	tmp := t.TempDir()
	archive := filepath.Join(tmp, "h-backup-20260101-000000.tar.zst")
	if err := os.WriteFile(archive, []byte("d"), 0o640); err != nil {
		t.Fatal(err)
	}
	path := archive + ".metadata"
	if err := os.WriteFile(path, []byte(`{"hostname":"other"`), 0o640); err != nil {
		t.Fatal(err)
	}

	m, err := LoadManifest(path)
	var parseErr *ManifestParseError
	if !errors.As(err, &parseErr) || m != nil {
		t.Fatalf("LoadManifest = %v, %v; want a ManifestParseError", m, err)
	}
	if !strings.Contains(err.Error(), "failed to parse manifest as JSON") || strings.Contains(err.Error(), "legacy") {
		t.Fatalf("error = %v; want the JSON cause only", err)
	}
}

func TestLoadManifestMetadataErrorIncludesLegacyCause(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "missing-archive.tar.zst.metadata")
	if err := os.WriteFile(path, []byte("COMPRESSION_TYPE=zstd\n"), 0o640); err != nil {
		t.Fatalf("write invalid metadata: %v", err)
	}

	_, err := LoadManifest(path)
	if err == nil {
		t.Fatal("expected error for metadata with missing archive")
	}
	if _, ok := errors.AsType[*ManifestParseError](err); !ok {
		t.Fatalf("error=%v; want a ManifestParseError", err)
	}
	if !strings.Contains(err.Error(), "failed to parse manifest as JSON") {
		t.Fatalf("error=%v; want JSON parse cause in combined error", err)
	}
	if strings.Contains(err.Error(), "JSON (<nil>)") {
		t.Fatalf("error=%v; JSON parse cause must not be <nil>", err)
	}
	if !strings.Contains(err.Error(), "cannot stat archive") {
		t.Fatalf("error=%v; want legacy stat cause", err)
	}
}

// The owner of a payload: JSON wins, a broken JSON payload is an error and never a legacy file,
// and a real legacy payload still names its host.
func TestOwnerFromManifestBytesStrict(t *testing.T) {
	if host, id, err := OwnerFromManifestBytesStrict([]byte(`{"hostname":" h ","server_id":"s"}`)); err != nil || host != "h" || id != "s" {
		t.Fatalf("json = %q %q %v", host, id, err)
	}
	if host, id, err := OwnerFromManifestBytesStrict([]byte("HOSTNAME=legacy\nCOMPRESSION_TYPE=zstd\n")); err != nil || host != "legacy" || id != "" {
		t.Fatalf("legacy = %q %q %v", host, id, err)
	}
	for _, payload := range []string{
		"HOSTNAME=other\n" + strings.Repeat("x", 70000) + "\n",
		strings.Repeat("x", 70000) + "\nHOSTNAME=other\n",
	} {
		host, id, err := OwnerFromManifestBytesStrict([]byte(payload))
		if _, ok := errors.AsType[*ManifestParseError](err); !ok || host != "" || id != "" {
			t.Fatalf("overlong legacy line = %q %q %v; want a ManifestParseError", host, id, err)
		}
	}
	for _, payload := range []string{`{"hostname":"other"`, "  \n{"} {
		host, id, err := OwnerFromManifestBytesStrict([]byte(payload))
		if _, ok := errors.AsType[*ManifestParseError](err); !ok || host != "" || id != "" {
			t.Fatalf("%q = %q %q %v; want a ManifestParseError", payload, host, id, err)
		}
	}
}
