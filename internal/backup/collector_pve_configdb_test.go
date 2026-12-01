package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// config.db is the pmxcfs SQLite backing store, the artifact RECOVERY writes back
// verbatim - and it runs in WAL mode: on a live node the base file is stale up to
// the last checkpoint (measured on the test node: base 40KB hours old, -wal 4.1MB
// current) and a plain io.Copy can also tear a page mid-write. The capture must go
// through sqlite3's .backup (the online-backup API reads base+WAL consistently);
// the raw copy survives only as a loudly-announced fallback.

func configDBCollector(t *testing.T, deps CollectorDeps) (*Collector, string, *bytes.Buffer) {
	t.Helper()
	// Everything resolves under a temporary SYSTEM_ROOT_PREFIX: the cluster snapshot
	// also reads /etc/corosync/authkey, which must never be the host's own file.
	root := t.TempDir()
	clusterDir := filepath.Join(root, "var", "lib", "pve-cluster")
	if err := os.MkdirAll(clusterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clusterDir, "config.db"), []byte("RAW-BASE-BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}
	logger := logging.New(types.LogLevelDebug, false)
	buf := &bytes.Buffer{}
	logger.SetOutput(buf)
	cfg := &CollectorConfig{BackupClusterConfig: true, BackupPVEACL: true, PVEClusterPath: "/var/lib/pve-cluster", SystemRootPrefix: root}
	return NewCollectorWithDeps(logger, cfg, t.TempDir(), types.ProxmoxVE, false, deps), clusterDir, buf
}

func TestConfigDBDryRunDoesNotWriteOrInvokeSQLite(t *testing.T) {
	var lookups, runs int
	deps := CollectorDeps{
		LookPath: func(name string) (string, error) {
			lookups++
			return "/usr/bin/" + name, nil
		},
		RunCommand: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			runs++
			return nil, nil
		},
	}
	c, clusterDir, buf := configDBCollector(t, deps)
	c.dryRun = true
	src := filepath.Join(clusterDir, "config.db")
	dest := c.targetPathFor(src)
	destDir := filepath.Dir(dest)

	if _, err := os.Stat(destDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("test precondition: destination directory exists before dry-run: %v", err)
	}
	if err := c.collectPVEClusterSnapshot(context.Background(), false); err != nil {
		t.Fatalf("collectPVEClusterSnapshot: %v", err)
	}
	if lookups != 0 || runs != 0 {
		t.Fatalf("dry-run dependency calls = (LookPath=%d, RunCommand=%d), want (0, 0)", lookups, runs)
	}
	if _, err := os.Stat(destDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run created destination directory %s: %v", destDir, err)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run created SQLite snapshot %s: %v", dest, err)
	}
	stats := c.GetStats()
	if stats.FilesProcessed != 1 {
		t.Fatalf("FilesProcessed = %d, want 1 simulated config.db capture", stats.FilesProcessed)
	}
	if stats.BytesCollected != 0 {
		t.Fatalf("BytesCollected = %d, want 0 in dry-run", stats.BytesCollected)
	}
	if !strings.Contains(buf.String(), "[DRY RUN] Would capture PVE configuration database via sqlite3 .backup") {
		t.Fatalf("missing dry-run SQLite capture diagnostic:\n%s", buf.String())
	}
}

func TestConfigDBCaptureGoesThroughSQLiteBackup(t *testing.T) {
	var gotName string
	var gotArgs []string
	deps := CollectorDeps{
		LookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
		RunCommand: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			gotName = name
			gotArgs = args
			// The real .backup writes the destination; the fake proves the
			// collector trusts THIS artifact and does not overwrite it raw.
			dest := strings.TrimSuffix(strings.TrimPrefix(args[len(args)-1], `.backup "`), `"`)
			if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(dest, []byte("SQLITE-SNAPSHOT"), 0o600)
		},
	}
	c, clusterDir, buf := configDBCollector(t, deps)

	if err := c.collectPVEClusterSnapshot(context.Background(), false); err != nil {
		t.Fatalf("collectPVEClusterSnapshot: %v", err)
	}
	if gotName != "sqlite3" {
		t.Fatalf("config.db was not captured via sqlite3 (ran %q %v):\n%s", gotName, gotArgs, buf.String())
	}
	src := filepath.Join(clusterDir, "config.db")
	wantPrefix := fmt.Sprintf("-readonly|-cmd|.timeout 5000|%s|.backup ", src)
	if !strings.HasPrefix(strings.Join(gotArgs, "|"), wantPrefix) {
		t.Fatalf("sqlite3 source must be read-only with a busy timeout: %v", gotArgs)
	}
	snapshotPath := strings.TrimSuffix(strings.TrimPrefix(gotArgs[len(gotArgs)-1], `.backup "`), `"`)
	if filepath.Dir(snapshotPath) != filepath.Dir(c.targetPathFor(src)) || snapshotPath == c.targetPathFor(src) {
		t.Fatalf("snapshot must use separate staging in the final directory: %s", snapshotPath)
	}
	if _, err := os.Stat(snapshotPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot temporary file survived publication: %v", err)
	}
	captured, err := os.ReadFile(c.targetPathFor(src))
	if err != nil {
		t.Fatal(err)
	}
	if string(captured) != "SQLITE-SNAPSHOT" {
		t.Fatalf("the snapshot artifact was overwritten by a raw copy: %q", captured)
	}
	if strings.Contains(buf.String(), "WARNING") {
		t.Fatalf("a clean snapshot must not warn:\n%s", buf.String())
	}
}

func TestConfigDBRawFallbackIsLoud(t *testing.T) {
	deps := CollectorDeps{
		LookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
		RunCommand: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return []byte("Error: database is locked"), errors.New("exit status 1")
		},
	}
	c, clusterDir, buf := configDBCollector(t, deps)

	if err := c.collectPVEClusterSnapshot(context.Background(), false); err != nil {
		t.Fatalf("collectPVEClusterSnapshot: %v", err)
	}
	src := filepath.Join(clusterDir, "config.db")
	captured, err := os.ReadFile(c.targetPathFor(src))
	if err != nil {
		t.Fatalf("the raw fallback did not capture config.db at all: %v", err)
	}
	if string(captured) != "RAW-BASE-BYTES" {
		t.Fatalf("fallback content drifted: %q", captured)
	}
	out := buf.String()
	var warned bool
	for l := range strings.SplitSeq(out, "\n") {
		if strings.Contains(l, "] WARNING") && strings.Contains(l, "sqlite snapshot failed") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("the raw fallback must warn about the failed snapshot and explain the risk:\n%s", out)
	}
}

func TestConfigDBWithoutSQLite3FallsBackWithoutRunning(t *testing.T) {
	ran := false
	deps := CollectorDeps{
		LookPath:   func(name string) (string, error) { return "", errors.New("not found") },
		RunCommand: func(ctx context.Context, name string, args ...string) ([]byte, error) { ran = true; return nil, nil },
	}
	c, clusterDir, buf := configDBCollector(t, deps)
	if err := c.collectPVEClusterSnapshot(context.Background(), false); err != nil {
		t.Fatalf("collectPVEClusterSnapshot: %v", err)
	}
	if ran {
		t.Fatal("sqlite3 was executed despite LookPath saying it is absent")
	}
	if captured, err := os.ReadFile(c.targetPathFor(filepath.Join(clusterDir, "config.db"))); err != nil || string(captured) != "RAW-BASE-BYTES" {
		t.Fatalf("raw fallback missing without sqlite3: %q err=%v\n%s", captured, err, buf.String())
	}
}
