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
