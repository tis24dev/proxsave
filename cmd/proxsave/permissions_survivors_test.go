package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/safefs"
)

// The pass works on the directory it resolved: the configured name replaced by another
// directory after the resolution changes nothing for the detection, the walk and the
// chown and chmod.
func TestPermissionsActOnTheResolvedDirectoryWhateverHappensToTheName(t *testing.T) {
	usr, grp := currentUserGroup(t)
	base := t.TempDir()
	dir := filepath.Join(base, "backup")
	moved := filepath.Join(base, "backup.moved")
	name := "pve1-backup-20261001-010101.tar.xz"
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := resolveHeld
	t.Cleanup(func() { resolveHeld = prev })
	resolveHeld = func(d string) (*safefs.HeldDir, error) {
		h, err := prev(d)
		if err != nil {
			return nil, err
		}
		if err := os.Rename(dir, moved); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("y"), 0o600); err != nil {
			t.Error(err)
		}
		return h, nil
	}
	cfg := &config.Config{BackupUser: usr, BackupGroup: grp, BackupPath: dir, FsIoTimeoutSeconds: 30}
	logger, _ := bufLogger()
	applyBackupPermissionsOutcome(context.Background(), cfg, logger, false)

	for p, want := range map[string]os.FileMode{
		filepath.Join(moved, name): 0o640, // the directory that was resolved
		moved:                      0o750,
		filepath.Join(dir, name):   0o600, // the directory that took the name afterwards
		dir:                        0o755,
	} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: mode %v (%v), want %o", p, fi.Mode().Perm(), err, want)
		}
	}
}

// otherGroup returns a group the caller belongs to besides its primary one, so a chown
// that an unprivileged caller may do is visible.
func otherGroup(t *testing.T) int {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Skipf("getgroups: %v", err)
	}
	for _, g := range groups {
		if g != os.Getgid() {
			return g
		}
	}
	t.Skip("the caller has no supplementary group")
	return 0
}

// A directory swapped for a link out of the tree during the walk must not take a chown
// outside it: the chown goes through the walk's root, not through the path.
func TestWalkChownDoesNotFollowADirectorySwappedForALink(t *testing.T) {
	gid := otherGroup(t)
	base := t.TempDir()
	dir := filepath.Join(base, "tree")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(dir, "sub"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(dir, "sub", "file"), filepath.Join(outside, "file")} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prev := rootLchown
	t.Cleanup(func() { rootLchown = prev })
	rootLchown = func(root *os.Root, rel string, uid, g int) error {
		if rel == filepath.Join("sub", "file") { // the swap, after the read of sub
			if err := os.Rename(filepath.Join(dir, "sub"), filepath.Join(base, "sub.moved")); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(outside, filepath.Join(dir, "sub")); err != nil {
				t.Error(err)
			}
		}
		return prev(root, rel, uid, g)
	}
	failed, err := applyDirOwnershipRecursive(context.Background(), openTestRoot(t, dir), dir, os.Getuid(), gid, 0, false, permWalkTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(outside, "file"), &st); err != nil {
		t.Fatal(err)
	}
	if int(st.Gid) == gid {
		t.Errorf("the file behind the planted link was chowned to group %d", gid)
	}
	if failed == 0 {
		t.Errorf("the entry that could not be reached was not counted")
	}
}

// An entry swapped for something that is not what the walk saw (a FIFO for a file) is
// refused by the type check, not chmodded.
func TestWalkChmodRefusesAnEntryOfAnotherType(t *testing.T) {
	dir := t.TempDir()
	name := "pve1-backup-20261001-010101.tar.xz"
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := rootChmod
	t.Cleanup(func() { rootChmod = prev })
	rootChmod = func(root *os.Root, rel string, mode os.FileMode, wantDir bool) error {
		if rel == name {
			if err := os.Remove(file); err != nil {
				t.Error(err)
			}
			if err := syscall.Mkfifo(file, 0o600); err != nil {
				t.Error(err)
			}
		}
		return prev(root, rel, mode, wantDir)
	}
	failed, err := applyDirOwnershipRecursive(context.Background(), openTestRoot(t, dir), dir, os.Getuid(), os.Getgid(), 0, false, permWalkTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the FIFO was chmodded: %v (%v)", fi.Mode(), err)
	}
	if failed != 1 {
		t.Errorf("failed = %d, want the swapped entry counted once", failed)
	}
}

// A chown that never returns is abandoned at FS_IO_TIMEOUT: the walk goes on and the
// entry counts as not changed.
func TestWalkChownIsBounded(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	park := make(chan struct{})
	var workers parkedWorkers
	prev := rootLchown
	// Release the abandoned workers and wait for them before restoring the seam, so their
	// read of the seam happens before the restore.
	t.Cleanup(func() { workers.release(t, park); rootLchown = prev })
	rootLchown = func(*os.Root, string, int, int) error {
		workers.enter()
		defer workers.leave()
		<-park
		return nil
	}
	type result struct {
		failed int
		err    error
	}
	done := make(chan result, 1)
	go func() {
		f, err := applyDirOwnershipRecursive(context.Background(), openTestRoot(t, dir), dir, os.Getuid(), os.Getgid(), time.Second, false, permWalkTestLogger())
		done <- result{f, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || r.failed != 2 {
			t.Fatalf("failed = %d, err = %v, want the directory and the file counted", r.failed, r.err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("the walk hung on a chown that never returns")
	}
}

// A directory read that never returns is abandoned at FS_IO_TIMEOUT: the unread directory
// counts as not changed and the walk ends.
func TestWalkDirectoryReadIsBounded(t *testing.T) {
	dir := t.TempDir()
	park := make(chan struct{})
	var workers parkedWorkers
	restore := safefs.SetRootReadDirForTest(func(*os.Root, string) ([]fs.DirEntry, error) {
		workers.enter()
		defer workers.leave()
		<-park
		return nil, nil
	})
	t.Cleanup(func() { workers.release(t, park); restore() })
	done := make(chan int, 1)
	go func() {
		f, _ := applyDirOwnershipRecursive(context.Background(), openTestRoot(t, dir), dir, os.Getuid(), os.Getgid(), time.Second, false, permWalkTestLogger())
		done <- f
	}()
	select {
	case f := <-done:
		if f != 1 {
			t.Fatalf("failed = %d, want the unread directory counted once", f)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("the walk hung on a directory read that never returns")
	}
}

// The detection runs on the held directory too: the configured name pointing somewhere else
// afterwards (here a filesystem without Unix ownership) must not change what is detected.
func TestPermissionsDetectTheFilesystemOfTheResolvedDirectory(t *testing.T) {
	usr, grp := currentUserGroup(t)
	base := t.TempDir()
	dir := filepath.Join(base, "backup")
	moved := filepath.Join(base, "backup.moved")
	name := "pve1-backup-20261001-010101.tar.xz"
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := resolveHeld
	t.Cleanup(func() { resolveHeld = prev })
	resolveHeld = func(d string) (*safefs.HeldDir, error) {
		h, err := prev(d)
		if err != nil {
			return nil, err
		}
		if err := os.Rename(dir, moved); err != nil {
			t.Error(err)
		}
		if err := os.Symlink("/proc", dir); err != nil {
			t.Error(err)
		}
		return h, nil
	}
	cfg := &config.Config{BackupUser: usr, BackupGroup: grp, BackupPath: dir, FsIoTimeoutSeconds: 30}
	logger, _ := bufLogger()
	applyBackupPermissionsOutcome(context.Background(), cfg, logger, false)
	if fi, err := os.Stat(filepath.Join(moved, name)); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v (%v), want 0640: the held directory was not the one detected", fi.Mode().Perm(), err)
	}
}

// parkedWorkers counts the workers a hanging seam holds, so a test can release them and see
// them finish before it restores the seam they read.
type parkedWorkers struct{ entered, left atomic.Int32 }

func (p *parkedWorkers) enter() { p.entered.Add(1) }
func (p *parkedWorkers) leave() { p.left.Add(1) }

func (p *parkedWorkers) release(t *testing.T, park chan struct{}) {
	close(park)
	deadline := time.Now().Add(2 * time.Second)
	for p.left.Load() != p.entered.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p.left.Load() != p.entered.Load() {
		t.Error("timed out waiting for the abandoned workers")
	}
}
