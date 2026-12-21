package backup

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

type nofollowEnv struct {
	base, staging, src, outside string
	c                           *Collector
}

func newNofollowEnv(t *testing.T) nofollowEnv {
	t.Helper()
	base := t.TempDir()
	e := nofollowEnv{
		base:    base,
		staging: filepath.Join(base, "staging"),
		src:     filepath.Join(base, "src"),
		outside: filepath.Join(base, "outside"),
	}
	for _, d := range []string{e.staging, e.src, e.outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.c = NewCollector(newTestLogger(), GetDefaultCollectorConfig(), e.staging, types.ProxmoxVE, false)
	return e
}

func (e nofollowEnv) write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func (e nofollowEnv) hostFileUnchanged(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	if string(b) != content || fi.Mode() != mode {
		t.Fatalf("%s changed: %q %v, want %q %v", path, b, fi.Mode(), content, mode)
	}
}

// A symlink left at the staging leaf by an earlier copy must be replaced, never written through.
func TestSafeCopyFileReplacesAStagedSymlinkLeaf(t *testing.T) {
	e := newNofollowEnv(t)
	victim := filepath.Join(e.outside, "victim.rc")
	e.write(t, victim, "HOST-ORIGINAL\n", 0o644)
	linkSrc := filepath.Join(e.src, "link")
	if err := os.Symlink(victim, linkSrc); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(e.src, "payload")
	e.write(t, payload, "GUEST-PAYLOAD\n", os.ModeSetuid|0o755)
	dest := filepath.Join(e.staging, "etc", "a.log")
	ctx := context.Background()
	if err := e.c.safeCopyFile(ctx, linkSrc, dest, "link"); err != nil {
		t.Fatal(err)
	}
	if err := e.c.safeCopyFile(ctx, payload, dest, "payload"); err != nil {
		t.Fatal(err)
	}
	e.hostFileUnchanged(t, victim, "HOST-ORIGINAL\n", 0o644)
	fi, err := os.Lstat(dest)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("staging leaf is not a regular file: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(dest); string(b) != "GUEST-PAYLOAD\n" {
		t.Fatalf("staging content %q", b)
	}
}

func TestSafeCopyFileNeverCreatesThroughADanglingStagedSymlink(t *testing.T) {
	e := newNofollowEnv(t)
	created := filepath.Join(e.outside, "created.sh")
	linkSrc := filepath.Join(e.src, "link")
	if err := os.Symlink(created, linkSrc); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(e.src, "payload")
	e.write(t, payload, "GUEST-CREATED\n", 0o755)
	dest := filepath.Join(e.staging, "a.log")
	ctx := context.Background()
	if err := e.c.safeCopyFile(ctx, linkSrc, dest, "link"); err != nil {
		t.Fatal(err)
	}
	if err := e.c.safeCopyFile(ctx, payload, dest, "payload"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(created); err == nil {
		t.Fatal("a file was created outside the staging directory")
	}
}

func TestSafeCopyFileReplacesNonRegularStagedLeaves(t *testing.T) {
	e := newNofollowEnv(t)
	payload := filepath.Join(e.src, "payload")
	e.write(t, payload, "DATA\n", 0o644)
	fifo := filepath.Join(e.staging, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(e.staging, "sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	for _, dest := range []string{fifo, sock} {
		done := make(chan error, 1)
		go func() { done <- e.c.safeCopyFile(context.Background(), payload, dest, "payload") }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", dest, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the copy blocked", dest)
		}
		fi, err := os.Lstat(dest)
		if err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("%s is not a regular file: %v %v", dest, fi, err)
		}
	}
}

// Mode, setuid, owner and times are applied to the file that was written, and the close keeps them.
func TestSafeCopyFileKeepsSetuidOwnerAndTimes(t *testing.T) {
	e := newNofollowEnv(t)
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	for name, mode := range map[string]os.FileMode{
		"suid": os.ModeSetuid | 0o755, "sgid": os.ModeSetgid | 0o755, "sticky": os.ModeSticky | 0o644, "plain": 0o640,
	} {
		src := filepath.Join(e.src, name)
		e.write(t, src, name+"\n", mode)
		if err := os.Chtimes(src, old, old); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(e.staging, name)
		if err := e.c.safeCopyFile(context.Background(), src, dest, name); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Lstat(dest)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != mode {
			t.Errorf("%s: mode %v, want %v", name, fi.Mode(), mode)
		}
		if !fi.ModTime().Equal(old) {
			t.Errorf("%s: mtime %v, want %v", name, fi.ModTime(), old)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if int(st.Uid) != os.Getuid() || int(st.Gid) != os.Getgid() {
			t.Errorf("%s: owner %d:%d", name, st.Uid, st.Gid)
		}
	}
}

// The source was a regular file when it was looked at; a swap before the open must fail that file.
func TestSafeCopyFileFailsWhenTheSourceIsSwappedBeforeTheOpen(t *testing.T) {
	for _, kind := range []string{"symlink", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			e := newNofollowEnv(t)
			secret := filepath.Join(e.outside, "secret")
			e.write(t, secret, "HOST-SECRET\n", 0o600)
			src := filepath.Join(e.src, "a.log")
			e.write(t, src, "ORIGINAL\n", 0o644)
			orig := osOpen
			t.Cleanup(func() { osOpen = orig })
			osOpen = func(name string) (*os.File, error) {
				if name == src {
					if err := os.Remove(src); err != nil {
						t.Fatal(err)
					}
					if kind == "symlink" {
						if err := os.Symlink(secret, src); err != nil {
							t.Fatal(err)
						}
					} else if err := syscall.Mkfifo(src, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return orig(name)
			}
			dest := filepath.Join(e.staging, "a.log")
			done := make(chan error, 1)
			go func() { done <- e.c.safeCopyFile(context.Background(), src, dest, "swap") }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("the swapped source was copied")
				}
				if !errors.Is(err, safefs.ErrNotRegular) {
					t.Fatalf("unexpected error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the copy blocked on the swapped source")
			}
			if b, err := os.ReadFile(dest); err == nil {
				t.Fatalf("a destination was left: %q", b)
			}
			if got := e.c.GetStats().FilesFailed; got != 1 {
				t.Fatalf("FilesFailed=%d, want 1", got)
			}
		})
	}
}

func TestSafeCopyFileStillReadsProcFiles(t *testing.T) {
	e := newNofollowEnv(t)
	src := "/proc/self/limits"
	if _, err := os.Stat(src); err != nil {
		t.Skip("no /proc")
	}
	dest := filepath.Join(e.staging, "limits")
	if err := e.c.safeCopyFile(context.Background(), src, dest, "proc"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dest); err != nil || fi.Size() == 0 {
		t.Fatalf("a /proc file was not read: %v %v", fi, err)
	}
}

// A directory of the walk that is a staged symlink out of the staging tree gets no metadata.
func TestSafeCopyDirDoesNotChangeADirectoryBehindAStagedSymlink(t *testing.T) {
	e := newNofollowEnv(t)
	hostDir := filepath.Join(e.outside, "hostdir")
	if err := os.Mkdir(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.src, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(e.src, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(e.staging, "tree")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostDir, filepath.Join(dest, "sub")); err != nil {
		t.Fatal(err)
	}
	_ = e.c.safeCopyDir(context.Background(), e.src, dest, "tree")
	fi, err := os.Stat(hostDir)
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("the host directory was changed: %v %v", fi, err)
	}
}

// A symlink that appears at the leaf after the check is refused by the open itself.
func TestSafeCopyFileOpenRefusesALeafSwappedToASymlink(t *testing.T) {
	e := newNofollowEnv(t)
	victim := filepath.Join(e.outside, "victim.rc")
	e.write(t, victim, "HOST-ORIGINAL\n", 0o644)
	src := filepath.Join(e.src, "payload")
	e.write(t, src, "GUEST-PAYLOAD\n", os.ModeSetuid|0o755)
	dest := filepath.Join(e.staging, "a.log")
	orig := osOpenFile
	t.Cleanup(func() { osOpenFile = orig })
	osOpenFile = func(name string, flag int, perm os.FileMode) (io.WriteCloser, error) {
		if name == dest {
			if err := os.Symlink(victim, dest); err != nil {
				t.Fatal(err)
			}
		}
		return orig(name, flag, perm)
	}
	if err := e.c.safeCopyFile(context.Background(), src, dest, "swap"); err == nil {
		t.Fatal("the copy followed the leaf")
	}
	e.hostFileUnchanged(t, victim, "HOST-ORIGINAL\n", 0o644)
}

// A failed removal of the leaf is a failure of the staging side.
func TestSafeCopyFileLeafRemovalFailureIsAStagingWriteError(t *testing.T) {
	e := newNofollowEnv(t)
	payload := filepath.Join(e.src, "payload")
	e.write(t, payload, "DATA\n", 0o644)
	locked := filepath.Join(e.staging, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(locked, "leaf")
	if err := os.Symlink(payload, dest); err != nil {
		t.Fatal(err)
	}
	// The copy gives the staged directory its source directory's mode: make both read-only.
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.src, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755); _ = os.Chmod(e.src, 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root removes the leaf anyway")
	}
	err := e.c.safeCopyFile(context.Background(), payload, dest, "payload")
	if err == nil || !isStagingWriteError(err) {
		t.Fatalf("want a staging write error, got %v", err)
	}
}
