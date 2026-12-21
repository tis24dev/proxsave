package orchestrator

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

func fakeRclone(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rclone"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	prependPathEnv(t, dir)
}

// A sidecar on a remote that never ends is read up to the cap and rclone is stopped.
func TestInspectRcloneMetadataManifestStopsAtTheCap(t *testing.T) {
	fakeRclone(t, "exec yes")
	logger := logging.New(types.LogLevelError, false)
	logger.SetOutput(io.Discard)

	done := make(chan error, 1)
	go func() {
		_, err := inspectRcloneMetadataManifest(context.Background(), "remote:x.metadata", "remote:x.tar.zst", logger)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, safefs.ErrTooLarge) {
			t.Fatalf("err = %v, want ErrTooLarge", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the read of an endless remote object did not stop")
	}
}

func TestInspectRcloneMetadataManifestKeepsAManifestAtTheCap(t *testing.T) {
	body := `{"hostname":"h"}` + strings.Repeat(" ", 1<<20-len(`{"hostname":"h"}`))
	file := filepath.Join(t.TempDir(), "m")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeRclone(t, "cat "+shellQuote(file))
	logger := logging.New(types.LogLevelError, false)
	logger.SetOutput(io.Discard)
	m, err := inspectRcloneMetadataManifest(context.Background(), "remote:x.metadata", "remote:x.tar.zst", logger)
	if err != nil || m.Hostname != "h" {
		t.Fatalf("a manifest of exactly the cap must load: %v %+v", err, m)
	}
}

// The checksum file beside a sidecar on a share goes through the regular-only open too.
func TestParseLocalChecksumFileRefusesAFIFOAndASymlink(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "a.sha256")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	real := filepath.Join(dir, "real")
	if err := os.WriteFile(real, []byte(strings.Repeat("ab", 32)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "b.sha256")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fifo, link} {
		done := make(chan error, 1)
		go func() { _, err := parseLocalChecksumFile(p); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("%s was read", filepath.Base(p))
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s blocked", filepath.Base(p))
		}
	}
	if sum, err := parseLocalChecksumFile(real); err != nil || sum != strings.Repeat("ab", 32) {
		t.Fatalf("a regular file must still be read: %q %v", sum, err)
	}
}
