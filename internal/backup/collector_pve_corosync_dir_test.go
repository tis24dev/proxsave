package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const corosyncDirWarning = "COROSYNC_CONFIG_PATH - points to a directory, not to corosync.conf; reading "

// newCorosyncDirCollector reproduces issue 362: COROSYNC_CONFIG_PATH=/etc/corosync,
// resolved under a temporary SYSTEM_ROOT_PREFIX so the host is never read.
func newCorosyncDirCollector(t *testing.T, withStandardConf bool) (*Collector, *bytes.Buffer, string) {
	t.Helper()
	collector := newPVECollector(t)
	root := t.TempDir()
	corosyncDir := filepath.Join(root, "etc", "corosync")
	if err := os.MkdirAll(corosyncDir, 0o755); err != nil {
		t.Fatalf("mkdir corosync dir: %v", err)
	}
	standard := filepath.Join(corosyncDir, "corosync.conf")
	if withStandardConf {
		if err := os.WriteFile(standard, []byte("totem {}\n"), 0o644); err != nil {
			t.Fatalf("write corosync.conf: %v", err)
		}
	}
	collector.config.SystemRootPrefix = root
	collector.config.CorosyncConfigPath = "/etc/corosync"
	var out bytes.Buffer
	collector.logger.SetOutput(&out)
	return collector, &out, standard
}

func countLines(log, level, text string) int {
	n := 0
	for line := range strings.SplitSeq(log, "\n") {
		if strings.Contains(line, level) && strings.Contains(line, text) {
			n++
		}
	}
	return n
}

func TestIsClusteredPVECorosyncPathDirectoryReadsStandardPath(t *testing.T) {
	collector, out, standard := newCorosyncDirCollector(t, true)

	clustered, err := collector.isClusteredPVE(context.Background())
	if err != nil {
		t.Fatalf("isClusteredPVE: %v", err)
	}
	if !clustered {
		t.Fatal("expected clustered=true from the standard corosync.conf")
	}
	log := out.String()
	if got := countLines(log, "WARNING", corosyncDirWarning+standard); got != 1 {
		t.Fatalf("expected one WARNING %q, got %d in:\n%s", corosyncDirWarning+standard, got, log)
	}
	if got := countLines(log, "WARNING", ""); got != 1 {
		t.Fatalf("expected exactly one WARNING line, got %d in:\n%s", got, log)
	}
	for _, text := range []string{
		"Corosync configuration: COROSYNC_CONFIG_PATH=/etc/corosync",
		"Corosync configuration: " + filepath.Dir(standard) + " is a directory",
	} {
		if countLines(log, "DEBUG", text) != 1 {
			t.Fatalf("missing DEBUG %q in:\n%s", text, log)
		}
	}
	if strings.Index(log, "is a directory") > strings.Index(log, corosyncDirWarning) {
		t.Fatalf("DEBUG evidence must precede the WARNING:\n%s", log)
	}
}

func TestIsClusteredPVECorosyncPathDirectoryDebugWithoutClusterBackup(t *testing.T) {
	collector, out, standard := newCorosyncDirCollector(t, true)
	collector.config.BackupClusterConfig = false

	clustered, err := collector.isClusteredPVE(context.Background())
	if err != nil || !clustered {
		t.Fatalf("expected clustered=true without error, got %v, %v", clustered, err)
	}
	log := out.String()
	if countLines(log, "WARNING", "") != 0 {
		t.Fatalf("BACKUP_CLUSTER_CONFIG=false must not warn:\n%s", log)
	}
	if countLines(log, "DEBUG", corosyncDirWarning+standard) != 1 {
		t.Fatalf("expected the notice at DEBUG:\n%s", log)
	}
}

func TestIsClusteredPVECorosyncPathDirectoryContinuesWithoutStandardConf(t *testing.T) {
	collector, _, _ := newCorosyncDirCollector(t, false)

	clustered, err := collector.isClusteredPVE(context.Background())
	if clustered {
		t.Fatal("no corosync.conf: must not report a cluster")
	}
	// Past the Corosync paths, a prefixed host stops as unsupported. Reaching
	// that point proves the directory no longer ends detection.
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("expected detection to continue past the directory, got %v", err)
	}
}

func TestIsClusteredPVECorosyncPathDirectoryKeepsStandalone(t *testing.T) {
	c, root := standaloneEvidenceCollector(t)
	corosyncDir := filepath.Join(root, "etc", "corosync")
	if err := os.MkdirAll(corosyncDir, 0o755); err != nil {
		t.Fatal(err)
	}
	c.config.CorosyncConfigPath = corosyncDir

	clustered, err := c.isClusteredPVE(context.Background())
	if err != nil {
		t.Fatalf("a directory in COROSYNC_CONFIG_PATH must not make a standalone node unknown: %v", err)
	}
	if clustered {
		t.Fatal("standalone fixture reported as cluster")
	}
	if got := c.logger.WarningCount(); got != 1 {
		t.Fatalf("expected exactly one WARNING, got %d", got)
	}
}

func TestIsClusteredPVECorosyncPathDirectoryTurningIntoFileIsNotStandalone(t *testing.T) {
	c, root := standaloneEvidenceCollector(t)
	corosyncDir := filepath.Join(root, "etc", "corosync")
	if err := os.MkdirAll(corosyncDir, 0o755); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(root, "conf-file")
	mustCoreWrite(t, conf, "totem {}\n")
	c.config.CorosyncConfigPath = corosyncDir
	base := c.deps.Stat
	calls := 0
	c.deps.Stat = func(path string) (os.FileInfo, error) {
		if path == corosyncDir {
			calls++
			if calls > 1 {
				// The directory has become a regular file by the final recheck.
				return os.Stat(conf)
			}
		}
		return base(path)
	}

	clustered, err := c.isClusteredPVE(context.Background())
	if clustered || err == nil || !strings.Contains(err.Error(), "Corosync configuration changed") {
		t.Fatalf("a file appearing at COROSYNC_CONFIG_PATH must not end as standalone: clustered=%v err=%v", clustered, err)
	}
	if calls != 2 {
		t.Fatalf("COROSYNC_CONFIG_PATH inspected %d times, want 2 (first observation and final recheck)", calls)
	}
}

func TestIsClusteredPVECorosyncPathDirectoryAppearingIsNotStandalone(t *testing.T) {
	c, root := standaloneEvidenceCollector(t)
	override := filepath.Join(root, "etc", "corosync")
	elsewhere := filepath.Join(root, "some-dir")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	c.config.CorosyncConfigPath = override
	base := c.deps.Stat
	calls := 0
	c.deps.Stat = func(path string) (os.FileInfo, error) {
		if path == override {
			calls++
			if calls > 1 {
				// Absent at the first observation, a directory by the final recheck.
				return os.Stat(elsewhere)
			}
		}
		return base(path)
	}

	clustered, err := c.isClusteredPVE(context.Background())
	if clustered || err == nil || !strings.Contains(err.Error(), "Corosync configuration changed") {
		t.Fatalf("a path appearing at COROSYNC_CONFIG_PATH during detection must not end as standalone: clustered=%v err=%v", clustered, err)
	}
}

func TestIsClusteredPVEEmptyCorosyncPathDoesNotBlameTheVariable(t *testing.T) {
	collector, out, standard := newCorosyncDirCollector(t, true)
	collector.config.CorosyncConfigPath = ""
	collector.config.PVEConfigPath = "/etc/pve"
	defaultPath := filepath.Join(collector.config.SystemRootPrefix, "etc", "pve", "corosync.conf")
	if err := os.MkdirAll(defaultPath, 0o755); err != nil {
		t.Fatal(err)
	}

	clustered, err := collector.isClusteredPVE(context.Background())
	if err != nil || !clustered {
		t.Fatalf("expected clustered=true from the standard corosync.conf, got %v, %v", clustered, err)
	}
	log := out.String()
	want := "Corosync configuration - " + defaultPath + " is a directory, not a file; reading " + standard
	if countLines(log, "WARNING", want) != 1 || countLines(log, "WARNING", "") != 1 {
		t.Fatalf("expected exactly one WARNING %q in:\n%s", want, log)
	}
	if strings.Contains(log, corosyncDirWarning) {
		t.Fatalf("an empty COROSYNC_CONFIG_PATH must not be named as pointing to a directory:\n%s", log)
	}
	if countLines(log, "DEBUG", "Corosync configuration: COROSYNC_CONFIG_PATH is empty, default "+defaultPath) != 1 {
		t.Fatalf("missing DEBUG evidence of the empty variable:\n%s", log)
	}
}

// collectCorosyncWithDirectoryOverride runs the PVE config snapshot, the cluster
// snapshot and the manifest with COROSYNC_CONFIG_PATH=/etc/corosync (a directory).
func collectCorosyncWithDirectoryOverride(t *testing.T, pveConf, standalone bool) (*Collector, string) {
	t.Helper()
	c := newPVECollector(t)
	root := t.TempDir()
	mustCoreWrite(t, filepath.Join(root, "etc/corosync/corosync.conf"), "totem { standard }\n")
	mustCoreWrite(t, filepath.Join(root, "etc/pve/storage.cfg"), "dir: local\n")
	if pveConf {
		mustCoreWrite(t, filepath.Join(root, "etc/pve/corosync.conf"), "totem { pve }\n")
	}
	mustCoreWrite(t, filepath.Join(root, "var/lib/pve-cluster/config.db"), "db")
	c.config.SystemRootPrefix = root
	c.config.PVEConfigPath = "/etc/pve"
	c.config.PVEClusterPath = "/var/lib/pve-cluster"
	c.config.CorosyncConfigPath = "/etc/corosync"
	c.config.BackupClusterConfig = true
	c.standalonePVE = standalone
	var out bytes.Buffer
	c.logger.SetOutput(&out)
	ctx := context.Background()
	if err := c.collectPVEConfigSnapshot(ctx); err != nil {
		t.Fatalf("config snapshot: %v", err)
	}
	if err := c.collectPVEClusterSnapshot(ctx, !standalone); err != nil {
		t.Fatalf("cluster snapshot: %v", err)
	}
	c.populatePVEManifest()
	return c, out.String()
}

func TestCorosyncDirectoryOverrideClusterRecordsTheArchivedFile(t *testing.T) {
	c, log := collectCorosyncWithDirectoryOverride(t, true, false)

	entry := c.pveManifest["etc/pve/corosync.conf"]
	if entry.Status != StatusCollected || entry.Size != int64(len("totem { pve }\n")) {
		t.Fatalf("manifest must describe /etc/pve/corosync.conf, got %+v", entry)
	}
	got, err := os.ReadFile(filepath.Join(c.tempDir, "etc/pve/corosync.conf"))
	if err != nil || string(got) != "totem { pve }\n" {
		t.Fatalf("archive must hold /etc/pve/corosync.conf, got %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(c.tempDir, "etc/corosync/corosync.conf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("/etc/corosync/corosync.conf must not enter the archive (the default never stores it): %v", err)
	}
	if countLines(log, "INFO", "Corosync configuration: collected (14 B)") != 1 {
		t.Fatalf("expected the collected line with its size:\n%s", log)
	}
}

func TestCorosyncDirectoryOverrideStandaloneStaysSilent(t *testing.T) {
	c, log := collectCorosyncWithDirectoryOverride(t, false, true)

	if entry := c.pveManifest["etc/pve/corosync.conf"]; entry.Status != StatusNotFound {
		t.Fatalf("standalone without corosync.conf must record not found, got %+v", entry)
	}
	if countLines(log, "WARNING", "Corosync configuration") != 0 {
		t.Fatalf("a standalone node must not warn about Corosync configuration:\n%s", log)
	}
}
