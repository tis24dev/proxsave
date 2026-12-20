package safefs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOpenRegularRefusesWhatIsNotARegularFile(t *testing.T) {
	dir := t.TempDir()
	out := t.TempDir()
	victim := filepath.Join(out, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "reg"), []byte("r"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustLink := func(old, name string) {
		t.Helper()
		if err := os.Symlink(old, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	mustLink(victim, "abs")
	mustLink("reg", "rel")
	mustLink(filepath.Join(out, "nope"), "dangling")
	mustLink(out, "dirlink")
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}

	flag := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	for _, name := range []string{"abs", "rel", "dangling", "dirlink", "fifo", "dir"} {
		f, err := OpenRegular(filepath.Join(dir, name), flag, 0o600)
		if err == nil {
			_ = f.Close()
			t.Errorf("%s: opened, want a refusal", name)
			continue
		}
		if !errors.Is(err, ErrNotRegular) {
			t.Errorf("%s: err = %v, want ErrNotRegular", name, err)
		}
		if got := SystemErrorText(err); got != "not a regular file" {
			t.Errorf("%s: cause text %q, want %q", name, got, "not a regular file")
		}
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("victim changed: %q", b)
	}
	if _, err := os.Lstat(filepath.Join(out, "nope")); !os.IsNotExist(err) {
		t.Errorf("a dangling link target was created: %v", err)
	}
}

func TestOpenRegularOpensAndAppendsToARegularFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	for _, want := range []string{"a", "b"} { // second open appends: no O_EXCL
		f, err := OpenRegular(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatalf("OpenRegular: %v", err)
		}
		if _, err := f.WriteString(want); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(path); string(b) != "ab" {
		t.Fatalf("content %q, want %q", b, "ab")
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
}

func TestOpenRegularClearsNonblock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	f, err := OpenRegular(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	rc, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var flags uintptr
	var errno syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		flags, _, errno = syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFL, 0)
	}); err != nil || errno != 0 {
		t.Fatalf("fcntl: %v %v", err, errno)
	}
	if flags&syscall.O_NONBLOCK != 0 {
		t.Fatal("O_NONBLOCK is still set on the descriptor")
	}
}

func TestOpenRegularFifoWithAReaderIsStillRefused(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	done := make(chan error, 1)
	go func() {
		f, err := OpenRegular(fifo, os.O_WRONLY, 0)
		if f != nil {
			_ = f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRegular) {
			t.Fatalf("err = %v, want ErrNotRegular", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OpenRegular blocked on a FIFO")
	}
}

func TestOpenDirUnderRoot(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	d, err := OpenDirUnderRoot(ctx, root, "daemon", 0o755, time.Second)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// The held directory is what files are opened in, whatever the name becomes.
	if err := os.Rename(filepath.Join(root, "daemon"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := os.Symlink(out, filepath.Join(root, "daemon")); err != nil {
		t.Fatal(err)
	}
	f, err := OpenRegularAt(d, "log", "configured/path", os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenRegularAt: %v", err)
	}
	_ = f.Close()
	_ = d.Close()
	if f.Name() != "configured/path" {
		t.Errorf("file named %q", f.Name())
	}
	if _, err := os.Stat(filepath.Join(root, "moved", "log")); err != nil {
		t.Errorf("not created in the held directory: %v", err)
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("outside directory got %v", entries)
	}

	root2 := t.TempDir()
	d2, err := OpenDirUnderRoot(ctx, root2, "daemon", 0o755, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = d2.Close()
	if d3, err := OpenDirUnderRoot(ctx, root2, "daemon", 0o755, time.Second); err != nil {
		t.Fatalf("existing directory: %v", err)
	} else {
		_ = d3.Close()
	}

	if err := os.Symlink(out, filepath.Join(root2, "esc")); err != nil {
		t.Fatal(err)
	}
	if d4, err := OpenDirUnderRoot(ctx, root2, "esc", 0o755, time.Second); err == nil {
		_ = d4.Close()
		t.Fatal("a symlink leaving the root was accepted")
	}
}

// A file where the folder belongs gives the cause MkdirAll gave: "mkdir <path>: not a directory".
func TestOpenDirUnderRootFileInPlaceOfTheFolder(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "daemon"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := OpenDirUnderRoot(context.Background(), root, "daemon", 0o755, time.Second)
	want := "mkdir " + filepath.Join(root, "daemon") + ": not a directory"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

// The folder that was checked is the folder that is returned: a name swapped for a link to
// another folder after the check changes nothing for the descriptor.
func TestOpenDirUnderRootReturnsTheCheckedDirectoryWhateverHappensToTheName(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	prev := dirChecked
	t.Cleanup(func() { dirChecked = prev })
	dirChecked = func() {
		if err := os.Rename(filepath.Join(root, "daemon"), filepath.Join(root, "daemon.moved")); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "daemon")); err != nil {
			t.Error(err)
		}
	}
	d, err := OpenDirUnderRoot(context.Background(), root, "daemon", 0o755, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	got, err := d.Stat()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(filepath.Join(root, "daemon.moved"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(got, want) {
		t.Fatal("the returned descriptor is not the directory that was checked")
	}
}
