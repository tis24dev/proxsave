package logging

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// The run log lives in LOG_PATH, which may be on a share another host writes: anything
// planted at the predictable log name that is not a regular file is refused, and the
// run goes on on stdout.
func TestOpenLogFileRefusesWhatIsNotARegularFile(t *testing.T) {
	dir := t.TempDir()
	out := t.TempDir()
	victim := filepath.Join(out, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	plant := map[string]func(path string) error{
		"symlink":  func(p string) error { return os.Symlink(victim, p) },
		"dangling": func(p string) error { return os.Symlink(filepath.Join(out, "nope"), p) },
		"fifo":     func(p string) error { return syscall.Mkfifo(p, 0o600) },
		"dir":      func(p string) error { return os.Mkdir(p, 0o700) },
	}
	for name, mk := range plant {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "backup-host-"+name+".log")
			if err := mk(path); err != nil {
				t.Fatal(err)
			}
			logger := New(types.LogLevelInfo, false)
			logger.SetIOTimeout(5 * time.Second)
			done := make(chan error, 1)
			go func() { done <- logger.OpenLogFile(path) }()
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("OpenLogFile blocked")
			}
			if err == nil {
				t.Fatal("OpenLogFile accepted it")
			}
			if !errors.Is(err, safefs.ErrNotRegular) || !strings.HasSuffix(safefs.SystemErrorText(err), "not a regular file") {
				t.Fatalf("err = %v; want the cause %q", err, "not a regular file")
			}
			if logger.GetLogFilePath() != "" {
				t.Fatal("no file sink expected")
			}
		})
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("the file the planted link names was changed: %q", b)
	}
	if _, err := os.Lstat(filepath.Join(out, "nope")); !os.IsNotExist(err) {
		t.Fatalf("a dangling link target was created: %v", err)
	}
}

// Two daemon commands in one second share a name: an existing regular file is appended to.
func TestOpenLogFileAppendsToAnExistingRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon-host-20261220-020000.log")
	for _, line := range []string{"first", "second"} {
		logger := New(types.LogLevelInfo, false)
		logger.SetOutput(&strings.Builder{})
		if err := logger.OpenLogFile(path); err != nil {
			t.Fatalf("OpenLogFile: %v", err)
		}
		logger.Info("%s", line)
		if err := logger.CloseLogFile(); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "first") || !strings.Contains(string(b), "second") {
		t.Fatalf("log = %q; want both runs", b)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o, want 0600", fi.Mode().Perm())
	}
}

// OpenLogFileIn creates the log relative to the held folder, reports the configured path
// and refuses a planted symlink there too.
func TestOpenLogFileInUsesTheHeldFolder(t *testing.T) {
	dirPath := t.TempDir()
	dir, err := os.Open(dirPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dirPath, "planted.log")); err != nil {
		t.Fatal(err)
	}

	logger := New(types.LogLevelInfo, false)
	logger.SetIOTimeout(5 * time.Second)
	if err := logger.OpenLogFileIn(dir, filepath.Join(dirPath, "planted.log")); !errors.Is(err, safefs.ErrNotRegular) {
		t.Fatalf("planted symlink: err = %v, want ErrNotRegular", err)
	}
	want := filepath.Join(dirPath, "run.log")
	if err := logger.OpenLogFileIn(dir, want); err != nil {
		t.Fatalf("OpenLogFileIn: %v", err)
	}
	t.Cleanup(func() { _ = logger.CloseLogFile() })
	if got := logger.GetLogFilePath(); got != want {
		t.Fatalf("GetLogFilePath = %q, want %q", got, want)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("victim changed: %q", b)
	}
}
