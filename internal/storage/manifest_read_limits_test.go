package storage

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/safefs"
)

// A remote object that never ends stops being read at the cap, and rclone with it.
func TestRunCommandCappedStopsAnEndlessOutput(t *testing.T) {
	start := time.Now()
	out, err := runCommandCapped(context.Background(), 1000, "sh", "-c", "yes")
	if !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the reader went on for %s", d)
	}
	if len(out.stdout) > 1000 {
		t.Fatalf("kept %d bytes, cap is 1000", len(out.stdout))
	}
}

func TestRunCommandCappedKeepsAnOutputAtTheCap(t *testing.T) {
	out, err := runCommandCapped(context.Background(), 1000, "sh", "-c", "head -c 1000 /dev/zero | tr '\\0' a")
	if err != nil || len(out.stdout) != 1000 {
		t.Fatalf("a read of exactly the cap must pass: %d bytes, %v", len(out.stdout), err)
	}
}

// Only the manifest reads (rclone cat) are capped: a listing keeps its size.
func TestDefaultRunCommandCapsOnlyCat(t *testing.T) {
	if got := rcloneOutputCap([]string{"cat", "x:y"}); got != backup.MaxManifestBytes {
		t.Fatalf("cat cap = %d", got)
	}
	if got := rcloneOutputCap([]string{"lsl", "x:"}); got != 0 {
		t.Fatalf("lsl cap = %d, want none", got)
	}
}

func writeBundleWithManifest(t *testing.T, bundlePath, body string) {
	t.Helper()
	f, err := os.Create(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	tw := tar.NewWriter(f)
	name := strings.TrimSuffix(filepath.Base(bundlePath), bundleSuffix) + ".metadata"
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
}

// A manifest entry above the cap is refused whatever it holds: here valid JSON behind
// 4 MiB of blanks, which an uncapped decoder reads whole and accepts.
func TestManifestFromBundleRefusesAManifestAboveTheCap(t *testing.T) {
	dir := t.TempDir()
	bundle := filepath.Join(dir, "h-backup-20260101-000000.tar.zst"+bundleSuffix)
	writeBundleWithManifest(t, bundle, strings.Repeat(" ", 4<<20)+`{"hostname":"h"}`)
	m, err := manifestFromBundle(bundle)
	if err == nil {
		t.Fatalf("accepted a manifest entry of 4 MiB: %+v", m)
	}
	if !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	ok := filepath.Join(dir, "g-backup-20260101-000000.tar.zst"+bundleSuffix)
	writeBundleWithManifest(t, ok, `{"hostname":"g"}`)
	if m, err := manifestFromBundle(ok); err != nil || m.Hostname != "g" {
		t.Fatalf("a normal manifest must load: %v %+v", err, m)
	}
}

// A legacy entry whose line the scanner cannot read is an error, as the JSON form is, and
// a legacy entry with short lines still names its host.
func TestManifestFromBundleReturnsTheLegacyScannerError(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"after":  "HOSTNAME=other\n" + strings.Repeat("x", 70000) + "\n",
		"before": strings.Repeat("x", 70000) + "\nHOSTNAME=other\n",
	} {
		bundle := filepath.Join(dir, name+"-backup-20260101-000000.tar.zst"+bundleSuffix)
		writeBundleWithManifest(t, bundle, body)
		m, err := manifestFromBundle(bundle)
		var parseErr *backup.ManifestParseError
		if !errors.As(err, &parseErr) {
			t.Fatalf("%s: = %+v, %v; want a ManifestParseError", name, m, err)
		}
	}
	ok := filepath.Join(dir, "g-backup-20260101-000000.tar.zst"+bundleSuffix)
	writeBundleWithManifest(t, ok, "HOSTNAME=g\nCOMPRESSION_TYPE=zstd\n")
	if m, err := manifestFromBundle(ok); err != nil || m.Hostname != "g" {
		t.Fatalf("a short-line legacy manifest must load: %v %+v", err, m)
	}
}

func TestRunCommandCappedRefusesOneByteOverTheCap(t *testing.T) {
	_, err := runCommandCapped(context.Background(), 1000, "sh", "-c", "head -c 1001 /dev/zero | tr '\\0' a")
	if !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}
