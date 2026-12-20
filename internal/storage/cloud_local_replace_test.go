package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func requireNoTempIn(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("leftover temp %s in %s", e.Name(), dir)
		}
	}
}

// rclone writes through a symlink planted at the final name. The local form uploads to a
// random temp in the same folder and renames it over the name, so the link is replaced and
// never followed.
func TestCloudLocalFormUploadReplacesAPlantedSymlink(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(root, filepath.Base(archive))
	if err := os.Symlink(victim, final); err != nil {
		t.Fatal(err)
	}
	if err := cs.Store(context.Background(), archive, nil); err != nil {
		t.Fatalf("Store: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("the file behind the planted link was overwritten: %q", b)
	}
	fi, err := os.Lstat(final)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the final name is %v (%v), want a regular file", fi, err)
	}
	if b, _ := os.ReadFile(final); string(b) != "archive" {
		t.Fatalf("final content %q", b)
	}
	requireNoTempIn(t, root)
}

// An upload that fails after writing leaves no temp behind, and the cause is the rclone one.
func TestCloudLocalFormFailedUploadLeavesNoTemp(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	cs.execCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "copyto" {
			dst := args[len(args)-1]
			_ = os.WriteFile(dst, []byte("partial"), 0o644)
			return []byte("Failed to copyto: out of space writing " + dst + "\n"), errors.New("exit status 1")
		}
		return nil, nil
	}
	err := cs.UploadToRemotePath(context.Background(), archive, filepath.Join(root, filepath.Base(archive)), false)
	if err == nil {
		t.Fatal("expected the upload to fail")
	}
	if strings.Contains(err.Error(), ".tmp-") {
		t.Errorf("the temp name reached the cause: %v", err)
	}
	if _, serr := os.Lstat(filepath.Join(root, filepath.Base(archive))); !os.IsNotExist(serr) {
		t.Errorf("a failed upload left a final file: %v", serr)
	}
	requireNoTempIn(t, root)
}

// A rename that fails removes the temp too.
func TestCloudLocalFormFailedRenameLeavesNoTemp(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	final := filepath.Join(root, filepath.Base(archive))
	if err := os.MkdirAll(filepath.Join(final, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cs.UploadToRemotePath(context.Background(), archive, final, false); err == nil {
		t.Fatal("expected the rename to fail")
	}
	requireNoTempIn(t, root)
}

// A real remote gets exactly the argv it always got.
func TestCloudRemoteFormUploadArgvIsUnchanged(t *testing.T) {
	cs, _, archive, _ := newLocalFormStore(t, "", false)
	cs.localDir, cs.localRoot = "", ""
	cs.remote = "remote"
	var got []string
	cs.execCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return nil, nil
	}
	remoteFile := "remote:backup/" + filepath.Base(archive)
	if err := cs.rcloneCopy(context.Background(), archive, remoteFile); err != nil {
		t.Fatal(err)
	}
	want := cs.buildRcloneUploadArgs(archive, remoteFile)
	if strings.Join(got, "\x00") != strings.Join(want[1:], "\x00") || got[len(got)-1] != remoteFile {
		t.Fatalf("argv = %q, want %q", got, want[1:])
	}
}

// The temp name is an in-flight temp for the listing and retention, never a backup or a log.
func TestCloudUploadTempNameIsIgnoredByListingAndRetention(t *testing.T) {
	const name = ".tmp-0123456789abcdef"
	if !isBackupTempArtifact(name) || IsBackupSetFile(name) {
		t.Fatalf("%s must be a temp artifact and not a backup-set file", name)
	}
	for _, pattern := range append(append([]string{}, backupSetGlobs...), "backup-*.log", "*-backup-*.log") {
		if ok, _ := filepath.Match(pattern, name); ok {
			t.Errorf("%s matches the pattern %s", name, pattern)
		}
	}
}
