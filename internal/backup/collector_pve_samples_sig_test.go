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

// A staged symlink resolving inside staging is not followed as a parent directory.
func TestCopyBackupSampleRefusesASymlinkInTheParentChain(t *testing.T) {
	l := newSampleLayout(t)
	root := filepath.Join(l.storage, "root")
	sampleWrite(t, filepath.Join(root, "a.log", "cron.d", "b.log"), "B\n", 0o644)
	dest := filepath.Join(l.staging, "samples")
	inside := filepath.Join(l.staging, "etc")
	if err := os.MkdirAll(filepath.Join(inside, "cron.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(inside, "cron.d"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inside, filepath.Join(dest, "a.log")); err != nil {
		t.Fatal(err)
	}
	c := NewCollector(newTestLogger(), GetDefaultCollectorConfig(), l.staging, "pve", false)
	if err := c.copyBackupSample(context.Background(), filepath.Join(root, "a.log", "cron.d", "b.log"), root, dest, "sample"); err == nil {
		t.Fatal("a destination under a staged symlink was written")
	}
	if _, err := os.Lstat(filepath.Join(inside, "cron.d", "b.log")); err == nil {
		t.Fatal("the sample landed behind the symlink")
	}
	if fi, _ := os.Stat(filepath.Join(inside, "cron.d")); fi.Mode().Perm() != 0o750 {
		t.Fatalf("directory changed to %v", fi.Mode())
	}
}
