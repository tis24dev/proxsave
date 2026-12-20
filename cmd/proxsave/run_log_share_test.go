package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/cli"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// A daemon command writes its log into LOG_PATH/daemon. LOG_PATH may be on a share
// another host writes: if "daemon" there is a symlink to a directory outside LOG_PATH,
// no log is created through it and the run goes on without a log file.
func TestInitializeRunLogFileRefusesADaemonDirThatLeavesLogPath(t *testing.T) {
	var warnings bytes.Buffer
	prevDefault := logging.GetDefaultLogger()
	defaultLogger := logging.New(types.LogLevelInfo, false)
	defaultLogger.SetOutput(&warnings)
	logging.SetDefaultLogger(defaultLogger)
	t.Cleanup(func() { logging.SetDefaultLogger(prevDefault) })
	t.Setenv("LOG_FILE", "")

	logPath := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(logPath, "daemon")); err != nil {
		t.Fatal(err)
	}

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

	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a log was created outside LOG_PATH through the planted link: %v", entries)
	}
	if logger.GetLogFilePath() != "" {
		t.Fatal("the run opened a log file through the planted link")
	}
	if !strings.Contains(warnings.String(), "Failed to create log directory "+filepath.Join(logPath, "daemon")) {
		t.Fatalf("expected the existing create-directory warning, got %q", warnings.String())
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
