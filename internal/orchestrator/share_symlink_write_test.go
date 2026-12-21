package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/types"
)

// plantSymlink makes dest a symlink to a local file holding "keep", the way a host
// that writes the share would, and returns that file.
func plantSymlink(t *testing.T, dest string) string {
	t.Helper()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, dest); err != nil {
		t.Fatal(err)
	}
	return victim
}

func requireVictimUntouched(t *testing.T, victim string) {
	t.Helper()
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Fatalf("the file the planted link names was changed: %q, %v", b, err)
	}
}

func requireRegularMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != mode {
		t.Fatalf("%s is %v, want a regular file with mode %o", path, fi.Mode(), mode)
	}
}

func requireNoTempLeft(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
}

func TestBoundedCopyReplacingDoesNotFollowPlantedSymlink(t *testing.T) {
	share := t.TempDir()
	src := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(src, []byte("log body"), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(share, "backup-host-20261220-020000.log")
	victim := plantSymlink(t, dest)

	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	if err := boundedCopyReplacing(context.Background(), osFS{}, in, dest, 5*time.Second); err != nil {
		t.Fatalf("boundedCopyReplacing: %v", err)
	}
	requireVictimUntouched(t, victim)
	requireRegularMode(t, dest, 0o640)
	if b, _ := os.ReadFile(dest); string(b) != "log body" {
		t.Fatalf("dest holds %q", b)
	}
	requireNoTempLeft(t, share)
}

func TestWriteArchiveChecksumDoesNotFollowPlantedSymlink(t *testing.T) {
	share := t.TempDir()
	archive := filepath.Join(share, "h-backup-20261220-020000.tar")
	checksumPath := archive + ".sha256"
	victim := plantSymlink(t, checksumPath)

	o := New(newTestLogger(), false)
	err := o.writeArchiveChecksum(&backupWorkspace{fs: osFS{}}, &backupArtifacts{archivePath: archive, checksumPath: checksumPath}, "abc")
	if err != nil {
		t.Fatalf("writeArchiveChecksum: %v", err)
	}
	requireVictimUntouched(t, victim)
	requireRegularMode(t, checksumPath, backup.ArtifactFilePerm)
	requireNoTempLeft(t, share)
}

func TestWriteLegacyMetadataAliasDoesNotFollowPlantedSymlink(t *testing.T) {
	share := t.TempDir()
	archive := filepath.Join(share, "h-backup-20261220-020000.tar")
	manifest := archive + ".manifest.json"
	if err := os.WriteFile(manifest, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := archive + ".metadata"
	victim := plantSymlink(t, alias)

	o := New(newTestLogger(), false)
	o.writeLegacyMetadataAlias(&backupWorkspace{fs: osFS{}}, &backupArtifacts{archivePath: archive, manifestPath: manifest})

	requireVictimUntouched(t, victim)
	requireRegularMode(t, alias, backup.ArtifactFilePerm)
	requireNoTempLeft(t, share)
}

// The alias is copied from .manifest.json on the same share: a manifest the share's writer
// swapped for a link must not be read through, and a FIFO must not block the run.
func TestWriteLegacyMetadataAliasDoesNotReadTheManifestThroughASymlink(t *testing.T) {
	share := t.TempDir()
	archive := filepath.Join(share, "h-backup-20261220-020000.tar")
	manifest := archive + ".manifest.json"
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, manifest); err != nil {
		t.Fatal(err)
	}
	alias := archive + ".metadata"

	o := New(newTestLogger(), false)
	o.writeLegacyMetadataAlias(&backupWorkspace{fs: osFS{}}, &backupArtifacts{archivePath: archive, manifestPath: manifest})

	if b, err := os.ReadFile(alias); err == nil && strings.Contains(string(b), "SECRET") {
		t.Fatalf("the alias holds what the link names: %q", b)
	}
	requireNoTempLeft(t, share)
}

func TestWriteLegacyMetadataAliasDoesNotBlockOnAFifoManifest(t *testing.T) {
	share := t.TempDir()
	archive := filepath.Join(share, "h-backup-20261220-020000.tar")
	manifest := archive + ".manifest.json"
	if err := syscall.Mkfifo(manifest, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan struct{})
	go func() {
		o := New(newTestLogger(), false)
		o.writeLegacyMetadataAlias(&backupWorkspace{fs: osFS{}}, &backupArtifacts{archivePath: archive, manifestPath: manifest})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("writeLegacyMetadataAlias blocked on a FIFO manifest")
	}
	if _, err := os.Lstat(archive + ".metadata"); err == nil {
		t.Fatal("an alias was written from a FIFO")
	}
	requireNoTempLeft(t, share)
}

// LOG_PATH may be a share: the stats report goes through the exclusive temp like the other
// share-resident outputs, with the mode and content it always had.
func TestSaveStatsReportDoesNotFollowPlantedSymlink(t *testing.T) {
	logDir := t.TempDir()
	o := New(newTestLogger(), false)
	o.SetBackupConfig(t.TempDir(), logDir, types.CompressionXZ, 9, 0, "ultra", nil)
	now := time.Now()
	stats := &BackupStats{Hostname: "h", ProxmoxType: types.ProxmoxBS, Timestamp: now, StartTime: now, EndTime: now}
	planted := filepath.Join(logDir, "backup-stats-"+now.Format("20060102-150405")+".json")
	victim := plantSymlink(t, planted)

	if err := o.SaveStatsReport(stats); err != nil {
		t.Fatalf("SaveStatsReport: %v", err)
	}
	requireVictimUntouched(t, victim)
	requireRegularMode(t, planted, 0o640)
	b, err := os.ReadFile(planted)
	if err != nil || !strings.Contains(string(b), `"hostname": "h"`) {
		t.Fatalf("report content %q, %v", b, err)
	}
	requireNoTempLeft(t, logDir)
}

// createTempFailFS fails the exclusive temp open every share-resident write now goes through
// (the seam writeFileFailFS fails for the old direct write).
type createTempFailFS struct {
	FS
	dir string
	err error
}

func (f createTempFailFS) OpenFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	if flag&os.O_EXCL != 0 && filepath.Clean(filepath.Dir(path)) == filepath.Clean(f.dir) {
		return nil, f.err
	}
	return f.FS.OpenFile(path, flag, perm)
}

// createBundle reads the members of a backup set from BACKUP_PATH, which may be on a share
// another host writes: a member replaced by a symlink must not put the file it names into
// the bundle.
func bundleFixture(t *testing.T) (o *Orchestrator, archive string) {
	t.Helper()
	dir := t.TempDir()
	archive = filepath.Join(dir, "h-backup-20261220-020000.tar")
	for _, f := range []string{archive, archive + ".sha256", archive + ".metadata"} {
		if err := os.WriteFile(f, []byte("data "+filepath.Base(f)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return New(newTestLogger(), false), archive
}

func TestCreateBundleRefusesARequiredMemberThatIsASymlink(t *testing.T) {
	o, archive := bundleFixture(t)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(archive + ".sha256"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, archive+".sha256"); err != nil {
		t.Fatal(err)
	}
	_, err := o.createBundle(context.Background(), archive)
	want := filepath.Base(archive) + ".sha256: not a regular file"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want it to contain %q", err, want)
	}
	if _, serr := os.Stat(archive + ".bundle.tar"); !os.IsNotExist(serr) {
		t.Fatalf("a bundle was left behind: %v", serr)
	}
}

func TestCreateBundleSkipsAnOptionalMemberThatIsASymlink(t *testing.T) {
	o, archive := bundleFixture(t)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, archive+".metadata.sha256"); err != nil {
		t.Fatal(err)
	}
	bundle, err := o.createBundle(context.Background(), archive)
	if err != nil {
		t.Fatalf("createBundle: %v", err)
	}
	b, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "TOP SECRET") || strings.Contains(string(b), ".metadata.sha256") {
		t.Fatal("the bundle carries the symlinked optional member")
	}
}
