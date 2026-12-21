package orchestrator

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/tis24dev/proxsave/internal/block"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// fakePBSBlock is a destination block that records the path the log upload was handed
// and reads the file there at that moment.
type fakePBSBlock struct {
	uploadedPath string
	uploadedData string
	mode         os.FileMode
	dirMode      os.FileMode
	dryRun       bool
}

func (f *fakePBSBlock) Name() string                     { return "PBS" }
func (f *fakePBSBlock) Execute(block.Input) block.Result { return block.Result{} }
func (f *fakePBSBlock) Snapshot() string {
	if f.dryRun {
		return ""
	}
	return "host/ct/100/2026"
}
func (f *fakePBSBlock) UploadLog(_ context.Context, path string) *block.ServerCause {
	f.uploadedPath = path
	b, _ := os.ReadFile(path)
	f.uploadedData = string(b)
	if fi, err := os.Stat(path); err == nil {
		f.mode = fi.Mode().Perm()
	}
	if fi, err := os.Stat(filepath.Dir(path)); err == nil {
		f.dirMode = fi.Mode().Perm()
	}
	return nil
}

type dispatchFixture struct {
	o         *Orchestrator
	buf       *bytes.Buffer
	secondary string
	cloudSrc  []string
	cloudData []string
	pbs       *fakePBSBlock
}

func newDispatchFixture(t *testing.T) *dispatchFixture {
	t.Helper()
	f := &dispatchFixture{buf: &bytes.Buffer{}, secondary: t.TempDir(), pbs: &fakePBSBlock{}}
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(f.buf)
	cfg := &config.Config{SecondaryEnabled: true, SecondaryLogPath: f.secondary, CloudEnabled: true,
		CloudLogPath: "/logs", CloudRemote: "remote", FsIoTimeoutSeconds: 30}
	f.o = &Orchestrator{logger: logger, cfg: cfg}
	f.o.RegisterBackupBlock(f.pbs)
	f.o.copyLogToCloudFn = func(_ context.Context, src, _ string) error {
		f.cloudSrc = append(f.cloudSrc, src)
		b, _ := os.ReadFile(src)
		f.cloudData = append(f.cloudData, string(b))
		return nil
	}
	return f
}

func TestDispatchLogFileSourceReplacedBySymlinkIsRefusedEverywhere(t *testing.T) {
	f := newDispatchFixture(t)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "backup-host-20261220-020000.log")
	if err := os.Symlink(secret, src); err != nil {
		t.Fatal(err)
	}

	if err := f.o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	out := f.buf.String()
	entries, _ := os.ReadDir(f.secondary)
	if len(entries) != 0 {
		t.Errorf("secondary got %v", entries)
	}
	if len(f.cloudSrc) != 0 {
		t.Errorf("cloud upload was handed %v", f.cloudSrc)
	}
	if f.pbs.uploadedPath != "" {
		t.Errorf("PBS upload was handed %s", f.pbs.uploadedPath)
	}
	lines := visibleLines(out)
	for _, outcome := range []string{"WARNING  ⚠ Log not copied to secondary", "WARNING  ⚠ Log not copied to cloud", "WARNING  ⚠ Log not copied to PBS"} {
		at := slices.Index(lines, outcome)
		if at < 1 || lines[at-1] != "INFO       Source log: replaced during the run" {
			t.Errorf("outcome %q is not preceded by the replaced line:\n%s", outcome, out)
		}
	}
}

func TestDispatchLogFileSourceFIFOIsRefused(t *testing.T) {
	f := newDispatchFixture(t)
	src := filepath.Join(t.TempDir(), "backup-host-20261220-020000.log")
	if err := syscall.Mkfifo(src, 0o600); err != nil {
		t.Fatal(err)
	}
	runDispatchWithWatchdog(t, f.o, src)
	if strings.Count(f.buf.String(), "Source log: replaced during the run") != 3 {
		t.Fatalf("want the replaced line before each of the 3 outcomes:\n%s", f.buf.String())
	}
}

func TestDispatchLogFileHealthySourceShipsEverywhereFromPrivateCopies(t *testing.T) {
	f := newDispatchFixture(t)
	src := filepath.Join(t.TempDir(), "backup-host-20261220-020000.log")
	if err := os.WriteFile(src, []byte("the log"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := f.o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.secondary, filepath.Base(src))); string(b) != "the log" {
		t.Errorf("secondary holds %q", b)
	}
	if len(f.cloudSrc) != 1 || f.cloudData[0] != "the log" {
		t.Fatalf("cloud got %v %v", f.cloudSrc, f.cloudData)
	}
	if f.pbs.uploadedData != "the log" {
		t.Errorf("PBS got %q", f.pbs.uploadedData)
	}
	for _, p := range []string{f.cloudSrc[0], f.pbs.uploadedPath} {
		if p == src || filepath.Base(p) != filepath.Base(src) {
			t.Errorf("upload path %s: want a private copy with the base name %s", p, filepath.Base(src))
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("private copy %s was not removed: %v", p, err)
		}
	}
	if f.pbs.dirMode != 0o700 {
		t.Errorf("private dir mode %o, want 0700", f.pbs.dirMode)
	}
	if strings.Contains(f.buf.String(), "replaced during the run") {
		t.Errorf("unexpected replaced line:\n%s", f.buf.String())
	}
}

func TestDispatchLogFileDryRunMakesNoPrivateCopy(t *testing.T) {
	f := newDispatchFixture(t)
	f.o.dryRun = true
	f.pbs.dryRun = true
	src := filepath.Join(t.TempDir(), "backup-host-20261220-020000.log")
	if err := os.WriteFile(src, []byte("the log"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := f.o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if len(f.cloudSrc) != 0 || f.pbs.uploadedPath != "" {
		t.Fatalf("dry run uploaded: %v %q", f.cloudSrc, f.pbs.uploadedPath)
	}
}
