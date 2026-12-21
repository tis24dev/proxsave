package orchestrator

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// A sidecar that opens with a brace is JSON, so a truncated one is a manifest that cannot be
// read, not a legacy file with empty fields: the candidate is skipped and counted.
func TestDiscoverBackupCandidatesSkipsABrokenJSONManifest(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "h-backup-20260101-000000.tar.zst")
	if err := os.WriteFile(archive, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+".sha256", []byte(strings.Repeat("a", 64)+"  "+filepath.Base(archive)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+".metadata", []byte(`{"hostname":"other"`), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&out)
	candidates, err := discoverBackupCandidates(logger, dir)
	if err != nil {
		t.Fatalf("discoverBackupCandidates() error = %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("returned %d candidates, want the broken one skipped", len(candidates))
	}
	log := out.String()
	if !strings.Contains(log, "Skipping metadata "+filepath.Base(archive)+".metadata: failed to parse manifest as JSON (") {
		t.Fatalf("the Skipping metadata warning is missing:\n%s", log)
	}
	if !strings.Contains(log, "metadata_manifest_errors=1") || !strings.Contains(log, "candidates=0") {
		t.Fatalf("the summary does not count the skipped manifest:\n%s", log)
	}
	t.Logf("captured:\n%s", log)
}

// The same rule on the cloud restore list: a remote .metadata that opens with a brace and does
// not parse skips the candidate with the existing "Skipping rclone metadata" warning.
func TestDiscoverRcloneBackupsSkipsABrokenJSONManifest(t *testing.T) {
	tmpDir := t.TempDir()
	script := `#!/bin/sh
case "$1" in
  lsf)
    printf 'h-backup-20260101-000000.tar.xz\nh-backup-20260101-000000.tar.xz.metadata\nh-backup-20260101-000000.tar.xz.sha256\n'
    ;;
  cat)
    printf '{"hostname":"other"'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(tmpDir, "rclone"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmpDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var out bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&out)
	candidates, err := discoverRcloneBackups(t.Context(), nil, "gdrive:pbs", logger, nil)
	// The only candidate is skipped, so the list ends with the existing "no usable cloud backups" error.
	if err == nil || !strings.Contains(err.Error(), "1 candidate(s) skipped due to manifest/metadata read errors") {
		t.Fatalf("discoverRcloneBackups() error = %v, want the no usable backups error", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("returned %d candidates, want the broken one skipped", len(candidates))
	}
	log := out.String()
	if !strings.Contains(log, "WARNING  Skipping rclone metadata h-backup-20260101-000000.tar.xz.metadata: failed to parse manifest as JSON (") {
		t.Fatalf("the Skipping rclone metadata warning is missing:\n%s", log)
	}
	t.Logf("captured:\n%s", log)
}
