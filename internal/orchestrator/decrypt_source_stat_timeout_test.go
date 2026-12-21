package orchestrator

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// stuckStatFS blocks Stat for one path until park is closed, like a stat on a dead mount.
type stuckStatFS struct {
	osFS
	stuck string
	park  chan struct{}
}

func (f *stuckStatFS) Stat(p string) (os.FileInfo, error) {
	if p == f.stuck {
		<-f.park
		return nil, errBlockReleased
	}
	return f.osFS.Stat(p)
}

func stagedSourceFixture(t *testing.T) (*backupCandidate, string) {
	t.Helper()
	src := t.TempDir()
	cand := &backupCandidate{
		Source:          sourceRaw,
		RawArchivePath:  filepath.Join(src, "backup.tar.xz"),
		RawMetadataPath: filepath.Join(src, "backup.metadata"),
		RawChecksumPath: filepath.Join(src, "backup.sha256"),
	}
	for _, p := range []string{cand.RawArchivePath, cand.RawMetadataPath, cand.RawChecksumPath} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return cand, t.TempDir()
}

type stagedResult struct {
	staged stagedFiles
	err    error
}

func stageWithWatchdog(t *testing.T, cand *backupCandidate, workDir string, logger *logging.Logger) stagedResult {
	t.Helper()
	done := make(chan stagedResult, 1)
	go func() {
		staged, err := copyRawArtifactsToWorkdirWithLogger(t.Context(), cand, workDir, logger, 300*time.Millisecond)
		done <- stagedResult{staged, err}
	}()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("staging hung on a source stat")
		return stagedResult{}
	}
}

func TestCopyRawArtifactsBoundsTheMetadataSourceStat(t *testing.T) {
	park := make(chan struct{})
	t.Cleanup(func() { close(park) })
	cand, workDir := stagedSourceFixture(t)
	useRestoreFS(t, &stuckStatFS{stuck: cand.RawMetadataPath, park: park})

	r := stageWithWatchdog(t, cand, workDir, logging.New(types.LogLevelError, false))
	if !errors.Is(r.err, safefs.ErrTimeout) {
		t.Fatalf("err = %v, want a timeout", r.err)
	}
	if !strings.HasPrefix(r.err.Error(), "copy metadata: ") {
		t.Fatalf("err = %q, want the copy metadata wrap", r.err)
	}
}

func TestCopyRawArtifactsDropsTheChecksumWhenItsSourceStatTimesOut(t *testing.T) {
	park := make(chan struct{})
	t.Cleanup(func() { close(park) })
	cand, workDir := stagedSourceFixture(t)
	useRestoreFS(t, &stuckStatFS{stuck: cand.RawChecksumPath, park: park})

	var buf bytes.Buffer
	logger := logging.New(types.LogLevelWarning, false)
	logger.SetOutput(&buf)
	r := stageWithWatchdog(t, cand, workDir, logger)
	if r.err != nil {
		t.Fatalf("err = %v, want the staging to go on without the checksum", r.err)
	}
	if r.staged.ChecksumPath != "" {
		t.Fatalf("ChecksumPath = %q, want empty", r.staged.ChecksumPath)
	}
	if !strings.Contains(buf.String(), "Failed to copy checksum") || !strings.Contains(buf.String(), "timeout after") {
		t.Fatalf("expected the checksum warning with the timeout, got:\n%s", buf.String())
	}
}

func TestCopyRawArtifactsStatTimeoutZeroKeepsTheInlineStat(t *testing.T) {
	cand, workDir := stagedSourceFixture(t)
	useRestoreFS(t, osFS{})
	staged, err := copyRawArtifactsToWorkdirWithLogger(t.Context(), cand, workDir, nil, 0)
	if err != nil || staged.ChecksumPath == "" {
		t.Fatalf("staged = %+v err = %v", staged, err)
	}
}
