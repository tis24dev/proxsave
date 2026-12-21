package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// A source that was replaced is reported before the warning of a destination refused for
// another reason too.
func TestDispatchLogFileReplacedSourceAfterTheCloudLogPathLine(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "backup-host-20261220-020000.log")
	if err := os.Symlink(secret, src); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&buf)
	cfg := &config.Config{CloudEnabled: true, CloudRemote: "/mnt/cloud/", CloudLogPath: "../logs", FsIoTimeoutSeconds: 30}
	o := &Orchestrator{logger: logger, cfg: cfg}
	if err := o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	requireExactLines(t, visibleLines(buf.String()),
		"INFO     Dispatching log file: "+filepath.Base(src),
		"INFO     Cloud: /mnt/logs/"+filepath.Base(src),
		"INFO       CLOUD_LOG_PATH: outside /mnt/cloud",
		"INFO       Source log: replaced during the run",
		"WARNING  ⚠ Log not copied to cloud",
	)
}

// dispatchFS wraps the os filesystem with the failures a private copy can meet.
type dispatchFS struct {
	osFS
	mkdirTempErr error
	parkCreate   chan struct{} // an exclusive create blocks until closed
	mu           sync.Mutex
	readOpened   []*os.File
}

func (f *dispatchFS) MkdirTemp(dir, pattern string) (string, error) {
	if f.mkdirTempErr != nil {
		return "", f.mkdirTempErr
	}
	return f.osFS.MkdirTemp(dir, pattern)
}

func (f *dispatchFS) OpenFile(p string, flag int, m os.FileMode) (*os.File, error) {
	if f.parkCreate != nil && flag&os.O_EXCL != 0 {
		<-f.parkCreate
		return nil, errBlockReleased
	}
	file, err := f.osFS.OpenFile(p, flag, m)
	if err == nil && flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		f.mu.Lock()
		f.readOpened = append(f.readOpened, file)
		f.mu.Unlock()
	}
	return file, err
}

func newPrivateCopyFixture(t *testing.T, fs *dispatchFS) (*dispatchFixture, string) {
	t.Helper()
	f := newDispatchFixture(t)
	f.o.cfg.SecondaryEnabled = false
	f.o.fs = fs
	src := filepath.Join(t.TempDir(), "backup-host-20261220-020000.log")
	if err := os.WriteFile(src, []byte("the log"), 0o640); err != nil {
		t.Fatal(err)
	}
	return f, src
}

// A private copy that cannot be made is a fact with its cause, then the outcome, for the
// cloud and for PBS.
func TestDispatchLogFilePrivateCopyFailureIsReported(t *testing.T) {
	f, src := newPrivateCopyFixture(t, &dispatchFS{mkdirTempErr: errors.New("no space left on device")})
	if err := f.o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	lines := visibleLines(f.buf.String())
	for _, outcome := range []string{"WARNING  ⚠ Log not copied to cloud", "WARNING  ⚠ Log not copied to PBS"} {
		at := slices.Index(lines, outcome)
		if at < 1 || lines[at-1] != "INFO       Copy failed: no space left on device" {
			t.Errorf("outcome %q is not preceded by the cause:\n%s", outcome, f.buf.String())
		}
	}
	if len(f.cloudSrc) != 0 || f.pbs.uploadedPath != "" {
		t.Errorf("an upload ran without a private copy: %v %q", f.cloudSrc, f.pbs.uploadedPath)
	}
}

// The private copy is bounded like every other call on the share.
func TestDispatchLogFilePrivateCopyIsBounded(t *testing.T) {
	park := make(chan struct{})
	t.Cleanup(func() { close(park) })
	f, src := newPrivateCopyFixture(t, &dispatchFS{parkCreate: park})
	f.o.cfg.FsIoTimeoutSeconds = 1
	runDispatchWithWatchdog(t, f.o, src)
	if n := strings.Count(f.buf.String(), "INFO       Copy failed: timed out after 1s\n"); n != 2 {
		t.Fatalf("want the timeout fact for the cloud and for PBS, got %d:\n%s", n, f.buf.String())
	}
}

// The descriptor the log was opened with is closed when the dispatch ends.
func TestDispatchLogFileClosesTheSourceDescriptor(t *testing.T) {
	fs := &dispatchFS{}
	f, src := newPrivateCopyFixture(t, fs)
	if err := f.o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.readOpened) == 0 {
		t.Fatal("the source was not opened through the FS")
	}
	for _, file := range fs.readOpened {
		deadline := time.Now().Add(time.Second)
		for file.Fd() != ^uintptr(0) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if file.Fd() != ^uintptr(0) {
			t.Fatal("a descriptor opened for reading is still open after the dispatch")
		}
	}
}
