package security

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/safeexec"
)

// These tests pin readProcInfo as it behaves today, value by value, against what the
// kernel reports through plain /proc reads in the test itself. They are the safety
// net for reading comm, status and exe through one handle on /proc/<pid>, so they
// assert the three values, never how they are read.

// referenceProcInfo computes the values readProcInfo must return, with plain reads.
func referenceProcInfo(t *testing.T, pid int) procInfo {
	t.Helper()
	dir := "/proc/" + strconv.Itoa(pid)
	want := procInfo{}
	if data, err := os.ReadFile(dir + "/comm"); err == nil {
		want.comm = strings.TrimSpace(string(data))
	}
	if data, err := os.ReadFile(dir + "/status"); err == nil {
		for line := range strings.SplitSeq(string(data), "\n") {
			if rest, ok := strings.CutPrefix(line, "PPid:"); ok {
				want.ppid, _ = strconv.Atoi(strings.TrimSpace(rest))
				break
			}
		}
	}
	if target, err := filepath.EvalSymlinks(dir + "/exe"); err == nil {
		want.exe = target
	}
	return want
}

func assertProcInfo(t *testing.T, got, want procInfo) {
	t.Helper()
	if got != want {
		t.Fatalf("readProcInfo = {comm:%q ppid:%d exe:%q}, want {comm:%q ppid:%d exe:%q}",
			got.comm, got.ppid, got.exe, want.comm, want.ppid, want.exe)
	}
}

// copySleep copies the system sleep binary into dir under name and returns its path.
func copySleep(t *testing.T, dir, name string) string {
	t.Helper()
	src, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("sleep not available: %v", err)
	}
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open %s: %v", src, err)
	}
	defer func() { _ = in.Close() }()
	dst := filepath.Join(dir, name)
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("copy: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return dst
}

// startSleeper starts bin with a long sleep and kills it at cleanup. A binary that was
// just written can briefly fail with ETXTBSY while another goroutine of the test
// binary forks with the write descriptor inherited, so that error is retried.
// The child's stderr goes to a file, whose path is returned, so a child that dies
// early leaves its own error message for the failure report.
func startSleeper(t *testing.T, bin string) (*exec.Cmd, string) {
	t.Helper()
	stderr, err := os.CreateTemp(t.TempDir(), "sleeper-stderr-")
	if err != nil {
		t.Fatalf("create sleeper stderr file: %v", err)
	}
	defer func() { _ = stderr.Close() }()
	var cmd *exec.Cmd
	for range 50 {
		cmd = exec.Command(bin, "60")
		cmd.Stderr = stderr
		if err = cmd.Start(); !errors.Is(err, syscall.ETXTBSY) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("start %s: %v", bin, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	waitForExec(t, cmd.Process.Pid, bin, stderr.Name())
	return cmd, stderr.Name()
}

// waitForExec returns once /proc/<pid> shows bin as the child's exe and comm.
// cmd.Start returns as soon as the child is inside execve, while the kernel
// updates comm and the exe link a moment later: reading /proc before that sees
// the parent's values (measured: 3 of 500 runs idle, 53 of 500 under load).
func waitForExec(t *testing.T, pid int, bin, stderrPath string) {
	t.Helper()
	dir := "/proc/" + strconv.Itoa(pid)
	comm := filepath.Base(bin)
	if len(comm) > 15 {
		comm = comm[:15] // TASK_COMM_LEN - 1
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		exe, exeErr := os.Readlink(dir + "/exe")
		data, commErr := os.ReadFile(dir + "/comm")
		if exeErr == nil && commErr == nil && exe == bin && strings.TrimSpace(string(data)) == comm {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %d did not finish exec of %s: exe=%q (%v) comm=%q (%v); %s",
				pid, bin, exe, exeErr, data, commErr, childDiagnosis(pid, stderrPath))
		}
		time.Sleep(time.Millisecond)
	}
}

// assertChildProcInfo is assertProcInfo for a started child: on a mismatch it also
// reports the child's state and the exe link read again both ways, through a plain
// path and through the same os.Root handle readProcInfo uses, with every error.
// readProcInfo drops those errors, so without this a child that died and a read
// that failed look the same.
func assertChildProcInfo(t *testing.T, pid int, stderrPath string, got, want procInfo) {
	t.Helper()
	if got == want {
		return
	}
	t.Fatalf("readProcInfo = {comm:%q ppid:%d exe:%q}, want {comm:%q ppid:%d exe:%q}; %s; %s",
		got.comm, got.ppid, got.exe, want.comm, want.ppid, want.exe,
		exeReadEvidence(pid), childDiagnosis(pid, stderrPath))
}

// exeReadEvidence reads /proc/<pid>/exe the way the test does and the way
// readProcInfo does, and resolves the link, keeping every error.
func exeReadEvidence(pid int) string {
	var b strings.Builder
	link, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	fmt.Fprintf(&b, "path readlink=%q (%v)", link, err)
	proc, err := safeexec.OpenProcDir(pid)
	if err != nil {
		fmt.Fprintf(&b, ", root open failed (%v)", err)
		return b.String()
	}
	defer func() { _ = proc.Close() }()
	rootLink, err := proc.Readlink("exe")
	fmt.Fprintf(&b, ", root readlink=%q (%v)", rootLink, err)
	if err == nil {
		target, evalErr := filepath.EvalSymlinks(rootLink)
		fmt.Fprintf(&b, ", resolved=%q (%v)", target, evalErr)
	}
	return b.String()
}

// childDiagnosis describes a child that never showed the expected exe: its state
// from /proc/<pid>/stat and, for a zombie, how it ended, read from the exit_code
// field (field 52, Linux 3.5+) without reaping it, plus whatever it wrote to stderr.
// An exe link that stays missing while comm already shows the new name means the
// child has no mm, which in practice is a child that already exited.
func childDiagnosis(pid int, stderrPath string) string {
	var b strings.Builder
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	// comm (field 2) may itself contain ") ", so the fields start after the last one.
	var fields []string
	if i := strings.LastIndex(string(stat), ") "); i >= 0 {
		fields = strings.Fields(string(stat)[i+2:])
	}
	switch {
	case err != nil:
		fmt.Fprintf(&b, "stat unreadable (%v)", err)
	case len(fields) == 0:
		fmt.Fprintf(&b, "stat unparsable %q", stat)
	default:
		// fields starts at field 3 (state), so field 52 is index 49.
		fmt.Fprintf(&b, "state=%s", fields[0])
		if fields[0] == "Z" && len(fields) > 49 {
			if code, convErr := strconv.Atoi(fields[49]); convErr == nil {
				ws := syscall.WaitStatus(code)
				switch {
				case ws.Exited():
					fmt.Fprintf(&b, " exited with status %d", ws.ExitStatus())
				case ws.Signaled():
					fmt.Fprintf(&b, " killed by signal %v (core dumped: %v)", ws.Signal(), ws.CoreDump())
				default:
					fmt.Fprintf(&b, " raw exit_code %d", code)
				}
			}
		}
	}
	if out, readErr := os.ReadFile(stderrPath); readErr != nil {
		fmt.Fprintf(&b, "; stderr unreadable (%v)", readErr)
	} else {
		fmt.Fprintf(&b, "; stderr=%q", out)
	}
	return b.String()
}

func TestReadProcInfoCurrentProcessCharacterization(t *testing.T) {
	pid := os.Getpid()
	got := readProcInfo(pid)
	assertProcInfo(t, got, referenceProcInfo(t, pid))
	if got.ppid != os.Getppid() {
		t.Fatalf("ppid = %d, want os.Getppid() = %d", got.ppid, os.Getppid())
	}
	if got.comm == "" || got.exe == "" {
		t.Fatalf("current process must have comm and exe, got %+v", got)
	}
}

// A child started from a binary in a temp directory: comm is its file name, ppid is
// this test process, exe is the binary's resolved path.
func TestReadProcInfoChildCharacterization(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	bin := copySleep(t, dir, "char-sleeper")
	cmd, stderrPath := startSleeper(t, bin)

	got := readProcInfo(cmd.Process.Pid)
	assertChildProcInfo(t, cmd.Process.Pid, stderrPath, got, procInfo{comm: "char-sleeper", ppid: os.Getpid(), exe: bin})
}

// A child whose binary was deleted after it started: the kernel reports the exe link
// as "<path> (deleted)", which does not resolve, so exe stays empty while comm and
// ppid are still read.
func TestReadProcInfoDeletedBinaryCharacterization(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	bin := copySleep(t, dir, "char-deleted")
	cmd, stderrPath := startSleeper(t, bin)
	if err := os.Remove(bin); err != nil {
		t.Fatalf("remove %s: %v", bin, err)
	}
	link, err := os.Readlink("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/exe")
	if err != nil || !strings.HasSuffix(link, " (deleted)") {
		t.Skipf("kernel does not report the deleted binary as expected: link=%q err=%v", link, err)
	}

	got := readProcInfo(cmd.Process.Pid)
	assertChildProcInfo(t, cmd.Process.Pid, stderrPath, got, procInfo{comm: "char-deleted", ppid: os.Getpid(), exe: ""})
}

// A process that already exited and was reaped yields the zero value.
func TestReadProcInfoReapedProcessCharacterization(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Skipf("true not runnable: %v", err)
	}
	assertProcInfo(t, readProcInfo(cmd.Process.Pid), procInfo{})
}

func TestReadProcInfoNonPositivePIDCharacterization(t *testing.T) {
	for _, pid := range []int{0, -1} {
		assertProcInfo(t, readProcInfo(pid), procInfo{})
	}
}

// pid 1 belongs to another user when the tests do not run as root: comm and status
// are world readable, exe usually is not. Whatever the kernel allows, readProcInfo
// returns exactly that.
func TestReadProcInfoInitCharacterization(t *testing.T) {
	if _, err := os.Stat("/proc/1"); err != nil {
		t.Skipf("no /proc/1: %v", err)
	}
	got := readProcInfo(1)
	assertProcInfo(t, got, referenceProcInfo(t, 1))
	if got.ppid != 0 {
		t.Fatalf("pid 1 ppid = %d, want 0", got.ppid)
	}
}
