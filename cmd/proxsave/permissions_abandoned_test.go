package main

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/safefs"
)

// A resolution that finishes after its timeout hands a descriptor to nobody: it must be
// reclaimed, not leaked.
func TestApplyBackupPermissionsReclaimsADescriptorResolvedAfterTheTimeout(t *testing.T) {
	usr, grp := currentUserGroup(t)
	base := t.TempDir()
	park := make(chan struct{})
	type resolved struct {
		fd     int
		target string
	}
	finished := make(chan resolved, 1)
	prev := resolveHeld
	t.Cleanup(func() { resolveHeld = prev })
	resolveHeld = func(dir string) (*safefs.HeldDir, error) {
		<-park
		h, err := prev(dir)
		if err != nil {
			t.Error(err)
			finished <- resolved{fd: -1}
			return nil, err
		}
		// Read while h is alive: once it is abandoned its finalizer may close the
		// descriptor at any time, before the test looks at it.
		target, err := os.Readlink(safefs.ProcFdPath(uintptr(h.Fd())))
		if err != nil {
			t.Error(err)
			finished <- resolved{fd: -1}
			return h, nil
		}
		finished <- resolved{fd: h.Fd(), target: target}
		return h, nil
	}
	cfg := &config.Config{BackupUser: usr, BackupGroup: grp, BackupPath: base, FsIoTimeoutSeconds: 1}
	logger, _ := bufLogger()
	done := make(chan struct{})
	go func() {
		applyBackupPermissionsOutcome(context.Background(), cfg, logger, false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass hung on a resolution that never returned")
	}
	close(park)
	got := <-finished
	if got.fd < 0 {
		return
	}
	fd, target := got.fd, got.target
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
		if now, err := os.Readlink(safefs.ProcFdPath(uintptr(fd))); err != nil || now != target {
			return
		}
	}
	t.Fatalf("descriptor %d (%s) of a resolution that finished after its timeout is still open", fd, target)
}
