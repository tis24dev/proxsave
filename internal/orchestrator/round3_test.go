package orchestrator

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
)

// A FIFO or a symlink named like a bundle does not stop discovery, and the good bundle is found.
func TestDiscoverBackupCandidatesSkipsAFIFOAndASymlinkBundle(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "g-backup-20260101-000000.tar.zst.bundle.tar")
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	regEntry(t, tw, "g-backup-20260101-000000.tar.zst.metadata", []byte(`{"hostname":"g","archive_path":"/x/g.tar.zst"}`))
	_ = tw.Close()
	if err := os.WriteFile(good, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "h-backup-20260101-000001.tar.zst.bundle.tar"), 0o600); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(good, filepath.Join(dir, "s-backup-20260101-000002.tar.zst.bundle.tar")); err != nil {
		t.Fatal(err)
	}
	type res struct {
		n   int
		err error
	}
	done := make(chan res, 1)
	go func() {
		c, err := discoverBackupCandidatesWithin(quietLogger(), dir, 2*time.Second)
		done <- res{len(c), err}
	}()
	select {
	case r := <-done:
		if r.err != nil || r.n != 1 {
			t.Fatalf("candidates = %d, err = %v, want only the good bundle", r.n, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("discovery blocked")
	}
}

func TestExtractBundleRefusesAFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "x.bundle.tar")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := extractBundleToWorkdirWithinTimeout(fifo, t.TempDir(), quietLogger(), 2*time.Second)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO was extracted")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("blocked")
	}
}

// The checksum file is capped at 4 KiB wherever it comes from.
func TestChecksumFileCapWhenStagingAndReading(t *testing.T) {
	src, work := t.TempDir(), t.TempDir()
	archive := filepath.Join(src, "h-backup-20260101-000000.tar.zst")
	for _, f := range []string{archive, archive + ".metadata"} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sum := archive + ".sha256"
	f, _ := os.Create(sum)
	_, _ = f.WriteString(strings.Repeat("ab", 32) + "\n")
	_ = f.Truncate(8 << 20)
	_ = f.Close()
	cand := &backupCandidate{RawArchivePath: archive, RawMetadataPath: archive + ".metadata", RawChecksumPath: sum}
	staged, err := copyRawArtifactsToWorkdirWithLogger(context.Background(), cand, work, quietLogger(), 5*time.Second)
	if err != nil || staged.ChecksumPath != "" {
		t.Fatalf("a checksum file above 4 KiB must not be staged: %q %v", staged.ChecksumPath, err)
	}
	if _, err := os.Stat(filepath.Join(work, filepath.Base(sum))); err == nil {
		t.Fatal("the oversized checksum file was copied")
	}

	// A bundle member.
	bundle := writeBundleFile(t, func(tw *tar.Writer) {
		regEntry(t, tw, "backup.tar.xz", []byte("a"))
		regEntry(t, tw, "backup.metadata", []byte("{}"))
		regEntry(t, tw, "backup.sha256", append([]byte(strings.Repeat("ab", 32)+"\n"), make([]byte, 8192)...))
	})
	if _, err := extractBundleToWorkdirWithLogger(bundle, t.TempDir(), quietLogger()); !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("bundle member: err = %v", err)
	}

	// The read in the integrity check.
	big := filepath.Join(t.TempDir(), "x.sha256")
	if err := os.WriteFile(big, append([]byte(strings.Repeat("ab", 32)+"\n"), make([]byte, 1<<20)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveStagedIntegrityExpectation(stagedFiles{ChecksumPath: big}, nil); !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("integrity read: err = %v", err)
	}
}

// rclone downloads are checked after the download (metadata, checksum).
func TestRcloneStagedMetadataAndChecksumAreCapped(t *testing.T) {
	fakeRclone(t, `case "$1" in copyto) : > "$3"; truncate -s 8388608 "$3";; esac`)
	work := t.TempDir()
	cand := &backupCandidate{IsRclone: true, RawArchivePath: "r:x.tar.zst", RawMetadataPath: "r:x.tar.zst.metadata"}
	_, err := copyRawArtifactsToWorkdirWithLogger(context.Background(), cand, work, quietLogger(), 5*time.Second)
	if !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("metadata: err = %v", err)
	}
	if _, serr := os.Stat(filepath.Join(work, "x.tar.zst.metadata")); serr == nil {
		t.Fatal("the oversized metadata was kept")
	}
	fakeRclone(t, `case "$1" in copyto) case "$3" in *.sha256) : > "$3"; truncate -s 8388608 "$3";; *) echo "{}" > "$3";; esac;; esac`)
	work = t.TempDir()
	cand.RawChecksumPath = "r:x.tar.zst.sha256"
	staged, err := copyRawArtifactsToWorkdirWithLogger(context.Background(), cand, work, quietLogger(), 5*time.Second)
	if err != nil || staged.ChecksumPath != "" {
		t.Fatalf("checksum: %q %v", staged.ChecksumPath, err)
	}
	if _, serr := os.Stat(filepath.Join(work, "x.tar.zst.sha256")); serr == nil {
		t.Fatal("the oversized checksum was kept")
	}
}
