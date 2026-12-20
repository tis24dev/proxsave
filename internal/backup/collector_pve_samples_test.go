package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
)

type sampleLayout struct {
	base, staging, storage, guest, outside string
}

func newSampleLayout(t *testing.T) sampleLayout {
	t.Helper()
	base := t.TempDir()
	l := sampleLayout{
		base:    base,
		staging: filepath.Join(base, "staging"),
		storage: filepath.Join(base, "storage"),
		outside: filepath.Join(base, "outside"),
	}
	l.guest = filepath.Join(l.storage, "images", "100", "subvol-100-disk-0.subvol")
	for _, d := range []string{l.staging, l.guest, l.outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func sampleWrite(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func sampleSymlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func sampleRun(t *testing.T, l sampleLayout, small bool, include string) {
	t.Helper()
	cfg := GetDefaultCollectorConfig()
	cfg.BackupSmallPVEBackups = small
	cfg.MaxPVEBackupSizeBytes = 100 << 20
	cfg.PVEBackupIncludePattern = include
	c := NewCollector(newTestLogger(), cfg, l.staging, "pve", false)
	fakeFree(t, 1<<50)
	meta := filepath.Join(l.staging, "meta")
	if err := os.MkdirAll(meta, 0o755); err != nil {
		t.Fatal(err)
	}
	st := pveStorageEntry{Name: "local", Path: l.storage, Type: "btrfs"}
	if err := c.collectDetailedPVEBackups(context.Background(), st, meta, 0); err != nil {
		t.Fatalf("collectDetailedPVEBackups: %v", err)
	}
}

func sampleRead(t *testing.T, path string) (string, os.FileMode) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), fi.Mode()
}

func sampleDir(l sampleLayout, kind string) string {
	return filepath.Join(l.staging, "var/lib/pve-cluster", kind, "local")
}

func TestPVESamplesKeepTheirPathInTheStorage(t *testing.T) {
	for _, kind := range []string{"small_backups", "selected_backups"} {
		t.Run(kind, func(t *testing.T) {
			l := newSampleLayout(t)
			sampleWrite(t, filepath.Join(l.guest, "a.log"), "FIRST\n", 0o644)
			sampleWrite(t, filepath.Join(l.guest, "var", "log", "a.log"), "SECOND\n", 0o640)
			sampleWrite(t, filepath.Join(l.storage, "dump", "a.log"), "THIRD\n", 0o600)
			if kind == "small_backups" {
				sampleRun(t, l, true, "")
			} else {
				sampleRun(t, l, false, "subvol-100")
			}
			root := sampleDir(l, kind)
			rel := filepath.Join("images", "100", "subvol-100-disk-0.subvol")
			want := map[string]string{
				filepath.Join(rel, "a.log"):               "FIRST\n",
				filepath.Join(rel, "var", "log", "a.log"): "SECOND\n",
			}
			if kind == "small_backups" {
				want[filepath.Join("dump", "a.log")] = "THIRD\n"
			}
			for p, content := range want {
				got, _ := sampleRead(t, filepath.Join(root, p))
				if got != content {
					t.Errorf("%s: got %q, want %q", p, got, content)
				}
			}
			if _, err := os.Lstat(filepath.Join(root, "a.log")); err == nil {
				t.Errorf("a flat %s/a.log exists", kind)
			}
		})
	}
}

func TestPVESamplesPlantedSymlinkDoesNotTouchTheHost(t *testing.T) {
	for _, mode := range []string{"small", "include"} {
		t.Run(mode, func(t *testing.T) {
			l := newSampleLayout(t)
			victim := filepath.Join(l.outside, "victim.rc")
			sampleWrite(t, victim, "HOST-ORIGINAL\n", 0o644)
			sampleSymlink(t, victim, filepath.Join(l.guest, "a.log"))
			sampleWrite(t, filepath.Join(l.guest, "var", "log", "a.log"), "GUEST-PAYLOAD\n", os.ModeSetuid|0o755)
			if mode == "small" {
				sampleRun(t, l, true, "")
			} else {
				sampleRun(t, l, false, "subvol-100")
			}
			got, fi := sampleRead(t, victim)
			if got != "HOST-ORIGINAL\n" || fi != 0o644 {
				t.Fatalf("host file changed: %q %v", got, fi)
			}
			kind := map[string]string{"small": "small_backups", "include": "selected_backups"}[mode]
			rel := filepath.Join("images", "100", "subvol-100-disk-0.subvol")
			link, err := os.Readlink(filepath.Join(sampleDir(l, kind), rel, "a.log"))
			if err != nil || link != victim {
				t.Fatalf("the symlink sample is not stored as a symlink: %q %v", link, err)
			}
			if got, _ := sampleRead(t, filepath.Join(sampleDir(l, kind), rel, "var", "log", "a.log")); got != "GUEST-PAYLOAD\n" {
				t.Fatalf("the second sample is missing: %q", got)
			}
		})
	}
}

func TestPVESamplesRelativeSymlinkCreatesNothingOutside(t *testing.T) {
	l := newSampleLayout(t)
	smallDir := sampleDir(l, "small_backups")
	rel, err := filepath.Rel(l.base, smallDir)
	if err != nil {
		t.Fatal(err)
	}
	n := len(strings.Split(rel, string(os.PathSeparator)))
	target := strings.Repeat("../", n) + "outside/created.sh"
	dirs := make([]string, n)
	for i := range dirs {
		dirs[i] = fmt.Sprintf("d%d", i+1)
	}
	linkDir := filepath.Join(append([]string{l.guest}, dirs...)...)
	sampleWrite(t, filepath.Join(l.guest, "outside", "created.sh"), "GUEST-DECOY\n", 0o644)
	sampleSymlink(t, target, filepath.Join(linkDir, "a.log"))
	sampleWrite(t, filepath.Join(linkDir, "zz", "a.log"), "GUEST-CREATED\n", 0o755)
	sampleRun(t, l, true, "")
	if _, err := os.Lstat(filepath.Join(l.outside, "created.sh")); err == nil {
		t.Fatal("a file was created outside the staging directory")
	}
	if got, _ := sampleRead(t, filepath.Join(l.guest, "outside", "created.sh")); got != "GUEST-DECOY\n" {
		t.Fatalf("decoy changed: %q", got)
	}
	got, _ := sampleRead(t, filepath.Join(smallDir, "images", "100", "subvol-100-disk-0.subvol", filepath.Join(dirs...), "zz", "a.log"))
	if got != "GUEST-CREATED\n" {
		t.Fatalf("the regular sample is missing: %q", got)
	}
}

// Samples read under SYSTEM_ROOT_PREFIX keep their path below the prefixed storage root.
func TestPVESamplesUnderSystemRootPrefixKeepTheirPath(t *testing.T) {
	root := t.TempDir()
	staging := t.TempDir()
	writeArchivePathFixture(t, root, map[string]string{
		"var/lib/vz/dump/a.log":      "ONE\n",
		"var/lib/vz/other/dir/a.log": "TWO\n",
	})
	cfg := GetDefaultCollectorConfig()
	cfg.SystemRootPrefix = root
	cfg.BackupSmallPVEBackups = true
	cfg.MaxPVEBackupSizeBytes = 1 << 20
	c := NewCollector(newTestLogger(), cfg, staging, "pve", false)
	fakeFree(t, 1<<50)
	st := pveStorageEntry{Name: "local", Path: "/var/lib/vz", Type: "dir"}
	if err := c.collectDetailedPVEBackups(context.Background(), st, filepath.Join(staging, "meta"), 0); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(staging, "var/lib/pve-cluster/small_backups/local")
	for p, want := range map[string]string{"dump/a.log": "ONE\n", "other/dir/a.log": "TWO\n"} {
		if got, _ := sampleRead(t, filepath.Join(base, p)); got != want {
			t.Errorf("%s: %q", p, got)
		}
	}
}

// A storage path that contains the staging directory is not copied into itself.
func TestPVESamplesNeverDescendIntoTheStagingDirectory(t *testing.T) {
	for _, prefixed := range []bool{false, true} {
		name := map[bool]string{false: "plain", true: "prefix"}[prefixed]
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			staging := filepath.Join(root, "a-work", "staging")
			if err := os.MkdirAll(staging, 0o755); err != nil {
				t.Fatal(err)
			}
			sampleWrite(t, filepath.Join(root, "z-data", "a.log"), "A\n", 0o644)
			sampleWrite(t, filepath.Join(root, "z-data", "sub", "b.log"), "B\n", 0o644)
			cfg := GetDefaultCollectorConfig()
			cfg.BackupSmallPVEBackups = true
			cfg.MaxPVEBackupSizeBytes = 1 << 20
			// The storage is reached through an alias, so the staging directory is not
			// recognised by its path text.
			alias := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(root, alias); err != nil {
				t.Fatal(err)
			}
			storagePath := alias
			if prefixed {
				cfg.SystemRootPrefix = filepath.Dir(alias)
				storagePath = "/" + filepath.Base(alias)
			}
			c := NewCollector(newTestLogger(), cfg, staging, "pve", false)
			fakeFree(t, 1<<50)
			st := pveStorageEntry{Name: "local", Path: storagePath, Type: "dir"}
			if err := c.collectDetailedPVEBackups(context.Background(), st, filepath.Join(staging, "meta"), 0); err != nil {
				t.Fatal(err)
			}
			count := 0
			_ = filepath.WalkDir(filepath.Join(staging, "var/lib/pve-cluster/small_backups"), func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					count++
				}
				return nil
			})
			if count != 2 {
				t.Fatalf("staged %d samples, want 2", count)
			}
		})
	}
}

// A storage that hangs on the stat of the staging check ends the analysis with the
// timeout, like a hanging listing.
func TestStagingDirCheckIsBounded(t *testing.T) {
	release := make(chan struct{})
	restore := safefs.SetOsStatForTest(func(string) (os.FileInfo, error) {
		<-release
		return nil, os.ErrNotExist
	})
	t.Cleanup(restore)
	t.Cleanup(func() { close(release) })
	c := &Collector{tempDir: t.TempDir()}
	if _, err := c.isStagingDirPath(context.Background(), "/mnt/dead", 50*time.Millisecond); !errors.Is(err, safefs.ErrTimeout) {
		t.Fatalf("err = %v; want the timeout", err)
	}
}
