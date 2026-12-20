package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCopyBackupSampleNeverEscapesTheDestination(t *testing.T) {
	l := newSampleLayout(t)
	src := filepath.Join(l.storage, "x.log")
	sampleWrite(t, src, "x\n", 0o644)
	c := NewCollector(newTestLogger(), GetDefaultCollectorConfig(), l.staging, "pve", false)
	dest := filepath.Join(l.staging, "samples")
	// A source outside the root it is read from has no path below it.
	if err := c.copyBackupSample(context.Background(), src, filepath.Join(l.base, "elsewhere"), dest, "sample"); err == nil {
		t.Fatal("expected an error for a source outside its read root")
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Fatalf("something was copied: %v", entries)
	}
}

func TestCopyBackupSampleDryRunAndExclusion(t *testing.T) {
	l := newSampleLayout(t)
	src := filepath.Join(l.storage, "sub", "x.log")
	sampleWrite(t, src, "x\n", 0o644)
	dest := filepath.Join(l.staging, "samples")

	dry := NewCollector(newTestLogger(), GetDefaultCollectorConfig(), l.staging, "pve", true)
	if err := dry.copyBackupSample(context.Background(), src, l.storage, dest, "sample"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "sub", "x.log")); err == nil {
		t.Fatal("dry run wrote a sample")
	}

	cfg := GetDefaultCollectorConfig()
	cfg.ExcludePatterns = []string{"**/samples/sub/*"}
	ex := NewCollector(newTestLogger(), cfg, l.staging, "pve", false)
	if err := ex.copyBackupSample(context.Background(), src, l.storage, dest, "sample"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "sub", "x.log")); err == nil {
		t.Fatal("an excluded destination was written")
	}
	if got := ex.GetStats().FilesSkipped; got != 1 {
		t.Fatalf("FilesSkipped=%d, want 1", got)
	}
}
