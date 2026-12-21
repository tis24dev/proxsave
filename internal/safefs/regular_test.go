package safefs

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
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

func TestResolveHeldChild(t *testing.T) {
	root := t.TempDir()
	h, err := ResolveHeldChild(root, "daemon", 0o755)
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
	f, err := OpenRegularAt(h.File, "log", "configured/path", os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenRegularAt: %v", err)
	}
	_ = f.Close()
	h.Close()
	if _, err := os.Stat(filepath.Join(root, "moved", "log")); err != nil {
		t.Errorf("not created in the held directory: %v", err)
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("outside directory got %v", entries)
	}

	// An existing directory is opened, a local link is followed.
	root2 := t.TempDir()
	for range 2 {
		d, err := ResolveHeldChild(root2, "daemon", 0o755)
		if err != nil || d.LeavesShare {
			t.Fatalf("daemon: %v leaves=%v", err, d != nil && d.LeavesShare)
		}
		d.Close()
	}
	if err := os.Symlink(out, filepath.Join(root2, "local")); err != nil {
		t.Fatal(err)
	}
	d, err := ResolveHeldChild(root2, "local", 0o755)
	if err != nil || d.LeavesShare {
		t.Fatalf("local link: %v", err)
	}
	d.Close()
}

// A file where the folder belongs gives the cause MkdirAll gave.
func TestResolveHeldChildFileInPlaceOfTheFolder(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "daemon"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ResolveHeldChild(root, "daemon", 0o755)
	want := "mkdir " + filepath.Join(root, "daemon") + ": not a directory"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

// Only the child is judged: a link in the parent path never makes the result leave the share.
func TestResolveHeldChildJudgesOnlyTheChild(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetHeldProbesForTest(
		func(int) (bool, error) { return true, nil },
		func(fd int) (uint64, error) {
			p, _ := os.Readlink(ProcFdPath(uintptr(fd)))
			if p == base {
				return 1, nil
			}
			return 2, nil
		}))
	h, err := ResolveHeldChild(link, "daemon", 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.LeavesShare {
		t.Fatal("a link in the parent path was judged")
	}
}

// A symlink at the child's name that cannot be resolved reads as it did when the folder was
// made with MkdirAll: "mkdir <dir>: file exists", whatever made the link unusable.
func TestResolveHeldChildUnusableLinkKeepsTheMkdirCause(t *testing.T) {
	closed := func(t *testing.T) string {
		if os.Geteuid() == 0 {
			t.Skip("root reads every folder")
		}
		dir := filepath.Join(t.TempDir(), "closed")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		return dir
	}
	for name, target := range map[string]func(t *testing.T, root string) string{
		"dangling absolute link": func(*testing.T, string) string { return "/nonexistent-proxsave-target" },
		"dangling relative link": func(*testing.T, string) string { return "missing" },
		"link loop":              func(*testing.T, string) string { return "daemon" },
		"link below a folder without access": func(t *testing.T, _ string) string {
			return filepath.Join(closed(t), "x")
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Symlink(target(t, root), filepath.Join(root, "daemon")); err != nil {
				t.Fatal(err)
			}
			_, err := ResolveHeldChild(root, "daemon", 0o755)
			want := "mkdir " + filepath.Join(root, "daemon") + ": file exists"
			if err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
		})
	}
}

// A child process holds a write lease on a file and gives it up when it is asked to
// (SIGIO, sent by the kernel when another process opens the file).
func TestOpenRegularLeaseHelper(t *testing.T) {
	path := os.Getenv("SAFEFS_LEASE_FILE")
	if path == "" {
		t.Skip("helper process")
	}
	const fSetLease, fWrLck, fUnlck = 1024, 1, 2
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGIO)
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), fSetLease, fWrLck); e != 0 {
		fmt.Println("nolease", e)
		return
	}
	fmt.Println("ready")
	select {
	case <-sig:
		time.Sleep(300 * time.Millisecond)
		_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), fSetLease, fUnlck)
	case <-time.After(20 * time.Second):
	}
}

// A regular file under a conflicting lease is waited for, not failed at once.
func TestOpenRegularWaitsForALease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leased")
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestOpenRegularLeaseHelper$")
	cmd.Env = append(os.Environ(), "SAFEFS_LEASE_FILE="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, _ := bufio.NewReader(out).ReadString('\n')
	if !strings.HasPrefix(line, "ready") {
		t.Skipf("a lease cannot be taken here: %q", line)
	}
	done := make(chan error, 1)
	var f *os.File
	go func() {
		var err error
		f, err = OpenRegular(path, os.O_RDONLY, 0)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("OpenRegular under a lease: %v", err)
		}
		if f.Name() != path {
			t.Fatalf("the file is named %q, want %q", f.Name(), path)
		}
		defer func() { _ = f.Close() }()
		b := make([]byte, 4)
		if n, _ := f.Read(b); string(b[:n]) != "data" {
			t.Fatalf("read %q", b[:n])
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the open never returned")
	}
}

// OpenRegularAt waits for a conflicting lease like OpenRegularVia does, and names the file path.
func TestOpenRegularAtWaitsForALease(t *testing.T) {
	dirPath := t.TempDir()
	path := filepath.Join(dirPath, "leased")
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestOpenRegularLeaseHelper$")
	cmd.Env = append(os.Environ(), "SAFEFS_LEASE_FILE="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, _ := bufio.NewReader(out).ReadString('\n')
	if !strings.HasPrefix(line, "ready") {
		t.Skipf("a lease cannot be taken here: %q", line)
	}
	dir, err := os.Open(dirPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	done := make(chan error, 1)
	var f *os.File
	go func() {
		var err error
		f, err = OpenRegularAt(dir, "leased", path, os.O_RDONLY, 0)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("OpenRegularAt under a lease: %v", err)
		}
		if f.Name() != path {
			t.Fatalf("the file is named %q, want %q", f.Name(), path)
		}
		defer func() { _ = f.Close() }()
		b := make([]byte, 4)
		if n, _ := f.Read(b); string(b[:n]) != "data" {
			t.Fatalf("read %q", b[:n])
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the open never returned")
	}
}
