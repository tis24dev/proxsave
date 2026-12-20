package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tis24dev/proxsave/internal/cli"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// stubShare makes every directory under logPath a "network share" on device 1 and every
// other directory a local one on device 2 (no unprivileged test can mount a share).
func stubShare(t *testing.T, logPath string) {
	t.Helper()
	under := func(fd int) bool {
		p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
		return err == nil && (p == logPath || strings.HasPrefix(p, logPath+"/"))
	}
	t.Cleanup(safefs.SetHeldProbesForTest(
		func(fd int) (bool, error) { return under(fd), nil },
		func(fd int) (uint64, error) {
			if under(fd) {
				return 1, nil
			}
			return 2, nil
		}))
}

// runDaemonLog runs the run-log setup of a daemon command and returns the warnings and the
// log path the logger ended up with.
func runDaemonLog(t *testing.T, logPath, daemonLogPath string) (warnings, logFile string) {
	t.Helper()
	var buf bytes.Buffer
	prevDefault := logging.GetDefaultLogger()
	defaultLogger := logging.New(types.LogLevelInfo, false)
	defaultLogger.SetOutput(&buf)
	logging.SetDefaultLogger(defaultLogger)
	t.Cleanup(func() { logging.SetDefaultLogger(prevDefault) })
	t.Setenv("LOG_FILE", "")
	logger := logging.New(types.LogLevelNone, false)
	t.Cleanup(func() { _ = logger.CloseLogFile() })
	rt := &appRuntime{
		ctx:    context.Background(),
		args:   &cli.Args{DaemonStatus: true},
		deps:   defaultAppDeps(),
		cfg:    &config.Config{LogPath: logPath, DaemonLogPath: daemonLogPath},
		logger: logger,
	}
	initializeRunLogFile(rt)
	return buf.String(), logger.GetLogFilePath()
}

// LOG_PATH/daemon is a symlink on a share that leads out of the share: no log is created
// through it and the run goes on without a log file.
func TestInitializeRunLogFileRefusesADaemonDirThatLeavesTheShare(t *testing.T) {
	logPath := t.TempDir()
	outside := t.TempDir()
	stubShare(t, logPath)
	if err := os.Symlink(outside, filepath.Join(logPath, "daemon")); err != nil {
		t.Fatal(err)
	}
	warnings, logFile := runDaemonLog(t, logPath, filepath.Join(logPath, "daemon"))

	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("a log was created outside the share through the planted link: %v", entries)
	}
	if logFile != "" {
		t.Fatal("the run opened a log file through the planted link")
	}
	want := "Failed to create log directory " + filepath.Join(logPath, "daemon") + ": symlink to " + outside + ", outside the share"
	if !strings.Contains(warnings, want) {
		t.Fatalf("want the warning %q, got %q", want, warnings)
	}
}

// What stays accepted: the operator's own links on a local filesystem (inside or outside
// LOG_PATH, relative or absolute) and a share link that stays on the share.
func TestInitializeRunLogFileFollowsLinksThatDoNotLeaveTheShare(t *testing.T) {
	cases := map[string]func(logPath, outside string) (target, want string){
		"local link outside LOG_PATH": func(logPath, outside string) (string, string) { return outside, outside },
		"local relative link inside LOG_PATH": func(logPath, outside string) (string, string) {
			return "real", filepath.Join(logPath, "real")
		},
		"local absolute link inside LOG_PATH": func(logPath, outside string) (string, string) {
			return filepath.Join(logPath, "real"), filepath.Join(logPath, "real")
		},
	}
	for name, mk := range cases {
		for _, stub := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stub=%v", name, stub), func(t *testing.T) {
				logPath := t.TempDir()
				outside := t.TempDir()
				if err := os.Mkdir(filepath.Join(logPath, "real"), 0o755); err != nil {
					t.Fatal(err)
				}
				target, wantDir := mk(logPath, outside)
				if stub && target != outside {
					// a link on the share that stays on the share
					stubShare(t, logPath)
				} else if stub {
					t.Skip("only meaningful for targets on the share")
				}
				if err := os.Symlink(target, filepath.Join(logPath, "daemon")); err != nil {
					t.Fatal(err)
				}
				warnings, logFile := runDaemonLog(t, logPath, filepath.Join(logPath, "daemon"))
				if logFile == "" || filepath.Dir(logFile) != filepath.Join(logPath, "daemon") {
					t.Fatalf("log file %q, want one in LOG_PATH/daemon; warnings %q", logFile, warnings)
				}
				if entries, _ := os.ReadDir(wantDir); len(entries) != 1 {
					t.Fatalf("%s holds %v, want the log", wantDir, entries)
				}
			})
		}
	}
}

// The same command with a real daemon directory writes its log there.
func TestInitializeRunLogFileCreatesTheDaemonDirUnderLogPath(t *testing.T) {
	prevDefault := logging.GetDefaultLogger()
	logging.SetDefaultLogger(logging.New(types.LogLevelNone, false))
	t.Cleanup(func() { logging.SetDefaultLogger(prevDefault) })
	t.Setenv("LOG_FILE", "")

	logPath := filepath.Join(t.TempDir(), "log")
	logger := logging.New(types.LogLevelNone, false)
	t.Cleanup(func() { _ = logger.CloseLogFile() })
	rt := &appRuntime{
		ctx:    context.Background(),
		args:   &cli.Args{DaemonStatus: true},
		deps:   defaultAppDeps(),
		cfg:    &config.Config{LogPath: logPath, DaemonLogPath: filepath.Join(logPath, "daemon")},
		logger: logger,
	}
	initializeRunLogFile(rt)

	got := logger.GetLogFilePath()
	if got == "" || filepath.Dir(got) != filepath.Join(logPath, "daemon") {
		t.Fatalf("log file = %q, want one in %s", got, filepath.Join(logPath, "daemon"))
	}
}

// The directory that was checked is the directory the log is created in: a swap of
// "daemon" for a symlink between the check and the open must not redirect the file.
func TestInitializeRunLogFileOpensTheCheckedDaemonDir(t *testing.T) {
	prevDefault := logging.GetDefaultLogger()
	logging.SetDefaultLogger(logging.New(types.LogLevelNone, false))
	t.Cleanup(func() { logging.SetDefaultLogger(prevDefault) })
	t.Setenv("LOG_FILE", "")

	logPath := t.TempDir()
	daemon := filepath.Join(logPath, "daemon")
	outside := t.TempDir()
	prevHook := runLogDirChecked
	t.Cleanup(func() { runLogDirChecked = prevHook })
	runLogDirChecked = func() {
		if err := os.Rename(daemon, filepath.Join(logPath, "daemon.checked")); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(outside, daemon); err != nil {
			t.Error(err)
		}
	}

	logger := logging.New(types.LogLevelNone, false)
	t.Cleanup(func() { _ = logger.CloseLogFile() })
	rt := &appRuntime{
		ctx:    context.Background(),
		args:   &cli.Args{DaemonStatus: true},
		deps:   defaultAppDeps(),
		cfg:    &config.Config{LogPath: logPath, DaemonLogPath: daemon},
		logger: logger,
	}
	initializeRunLogFile(rt)

	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("the log was created outside LOG_PATH after the swap: %v", entries)
	}
	if got := logger.GetLogFilePath(); got == "" || filepath.Dir(got) != daemon {
		t.Fatalf("GetLogFilePath = %q, want the configured path in %s", got, daemon)
	}
	if entries, _ := os.ReadDir(filepath.Join(logPath, "daemon.checked")); len(entries) != 1 {
		t.Fatalf("the log is not in the directory that was checked: %v", entries)
	}
}

// DAEMON_LOG_PATH is stored as typed: other spellings of LOG_PATH/daemon take the same
// confined path.
func TestInitializeRunLogFileConfinesOtherSpellingsOfTheDaemonDir(t *testing.T) {
	for _, spelling := range []string{"%s/daemon/", "%s//daemon", "%s/./daemon"} {
		t.Run(spelling, func(t *testing.T) {
			prevDefault := logging.GetDefaultLogger()
			logging.SetDefaultLogger(logging.New(types.LogLevelNone, false))
			t.Cleanup(func() { logging.SetDefaultLogger(prevDefault) })
			t.Setenv("LOG_FILE", "")

			logPath := t.TempDir()
			outside := t.TempDir()
			stubShare(t, logPath)
			if err := os.Symlink(outside, filepath.Join(logPath, "daemon")); err != nil {
				t.Fatal(err)
			}
			logger := logging.New(types.LogLevelNone, false)
			t.Cleanup(func() { _ = logger.CloseLogFile() })
			rt := &appRuntime{
				ctx:    context.Background(),
				args:   &cli.Args{DaemonStatus: true},
				deps:   defaultAppDeps(),
				cfg:    &config.Config{LogPath: logPath, DaemonLogPath: fmt.Sprintf(spelling, logPath)},
				logger: logger,
			}
			initializeRunLogFile(rt)
			if entries, _ := os.ReadDir(outside); len(entries) != 0 {
				t.Fatalf("a log was created outside LOG_PATH: %v", entries)
			}
			if logger.GetLogFilePath() != "" {
				t.Fatal("the run opened a log file through the planted link")
			}
		})
	}
}

// A link at LOG_PATH/daemon that cannot be resolved prints the cause the folder creation
// gave before: the name exists. Only a link that leaves the share has its own line.
func TestInitializeRunLogFileDanglingDaemonLinkReadsFileExists(t *testing.T) {
	logPath := t.TempDir()
	daemon := filepath.Join(logPath, "daemon")
	if err := os.Symlink(filepath.Join(logPath, "missing"), daemon); err != nil {
		t.Fatal(err)
	}
	warnings, logFile := runDaemonLog(t, logPath, daemon)
	want := "Failed to create log directory " + daemon + ": mkdir " + daemon + ": file exists"
	if logFile != "" || !strings.Contains(warnings, want) {
		t.Fatalf("log %q, warnings %q, want %q", logFile, warnings, want)
	}
}

// openDescriptorsOf lists the descriptors of this process that hold dir.
func openDescriptorsOf(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if target, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && target == dir {
			out = append(out, e.Name())
		}
	}
	return out
}

// A refused daemon directory is not left open: the refusal closes the held descriptor.
func TestEnsureRunLogDirRefusalClosesTheHeldDirectory(t *testing.T) {
	logPath := t.TempDir()
	outside := t.TempDir()
	stubShare(t, logPath)
	if err := os.Symlink(outside, filepath.Join(logPath, "daemon")); err != nil {
		t.Fatal(err)
	}
	rt := &appRuntime{ctx: context.Background(), cfg: &config.Config{LogPath: logPath}}
	held, err := ensureRunLogDir(rt, filepath.Join(logPath, "daemon"))
	if err == nil || held != nil {
		t.Fatalf("held %v, err %v, want the refusal", held, err)
	}
	if fds := openDescriptorsOf(t, outside); len(fds) != 0 {
		t.Fatalf("the refused directory is still open on descriptors %v", fds)
	}
}

// A daemon directory that did not exist is made with the mode the folder creation always
// used (0755 under the umask).
func TestEnsureRunLogDirCreatesTheDaemonDirWithTheDefaultMode(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "log")
	rt := &appRuntime{ctx: context.Background(), cfg: &config.Config{LogPath: logPath}}
	daemon := filepath.Join(logPath, "daemon")
	umask := syscall.Umask(0)
	syscall.Umask(umask)
	held, err := ensureRunLogDir(rt, daemon)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	fi, err := os.Stat(daemon)
	if err != nil {
		t.Fatal(err)
	}
	if want := os.FileMode(defaultDirPerm) &^ os.FileMode(umask); fi.Mode().Perm() != want {
		t.Fatalf("daemon dir mode = %v, want %v", fi.Mode().Perm(), want)
	}
}
