package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
)

// lastFlagValue is the value of the last occurrence of flag in args, the one rclone
// honours.
func lastFlagValue(args []string, flag string) string {
	v := ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			v = args[i+1]
		}
	}
	return v
}

// retryingRclone stands for rclone 1.60.1 writing through the destination name: it opens
// the name following symlinks, without O_EXCL, and when a transfer fails it removes the
// name and retries under the SAME name unless the last "--retries" on the line is 1.
// plant plays the share's writer: it runs after the first write of the first run (the swap
// during the upload, which makes the transfer fail) and again before every retry.
type retryingRclone struct {
	mu    sync.Mutex
	names []string
	plant func(dst string)
}

func (r *retryingRclone) exec(_ context.Context, _ string, args ...string) ([]byte, error) {
	if args[0] != "copyto" {
		return nil, nil
	}
	src, dst := args[len(args)-2], args[len(args)-1]
	r.mu.Lock()
	r.names = append(r.names, dst)
	first := len(r.names) == 1
	r.mu.Unlock()
	attempts := 3 // rclone's default --retries
	if v := lastFlagValue(args, "--retries"); v != "" {
		attempts, _ = strconv.Atoi(v)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return nil, err
	}
	for i := 0; i < attempts; i++ {
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, err
		}
		_, werr := f.Write(data)
		_ = f.Close()
		if werr != nil {
			return nil, werr
		}
		if !first || r.plant == nil {
			return nil, nil
		}
		if i == 0 {
			_ = os.Remove(dst)
			r.plant(dst)
		}
		// the transfer is "corrupted": rclone removes the name, then retries or gives up
		_ = os.Remove(dst)
		if i+1 < attempts {
			r.plant(dst)
		}
	}
	return []byte("Failed to copyto: corrupted on transfer\n"), errors.New("exit status 1")
}

func fileState(t *testing.T, p string) (string, os.FileMode, time.Time) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), fi.Mode(), fi.ModTime()
}

func newVictim(t *testing.T) string {
	t.Helper()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(victim, old, old); err != nil {
		t.Fatal(err)
	}
	return victim
}

func requireVictimUntouched(t *testing.T, victim string) {
	t.Helper()
	content, mode, mtime := fileState(t, victim)
	if content != "keep" || mode.Perm() != 0o640 || !mtime.Equal(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("the file behind the planted link changed: content %q mode %v mtime %v", content, mode.Perm(), mtime)
	}
}

// The local form adds the three flags after RCLONE_FLAGS, so they win; the remote form
// keeps its argv byte for byte.
func TestCloudLocalFormUploadFlagsComeAfterRcloneFlags(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	cs.config.RcloneFlags = []string{"--retries", "9", "--low-level-retries", "9", "--checkers", "4"}
	var got []string
	cs.execCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "copyto" {
			got = append([]string(nil), args...)
			return nil, os.WriteFile(args[len(args)-1], []byte("x"), 0o644)
		}
		return nil, nil
	}
	if err := cs.UploadToRemotePath(context.Background(), archive, filepath.Join(root, "a.tar"), false); err != nil {
		t.Fatal(err)
	}
	if v := lastFlagValue(got, "--retries"); v != "1" {
		t.Errorf("the last --retries is %q, want 1 (argv %q)", v, got)
	}
	if v := lastFlagValue(got, "--low-level-retries"); v != "1" {
		t.Errorf("the last --low-level-retries is %q, want 1", v)
	}
	joined := " " + strings.Join(got, " ") + " "
	if !strings.Contains(joined, " --local-no-set-modtime ") {
		t.Errorf("--local-no-set-modtime missing: %q", got)
	}
	if n := len(got); got[n-2] != archive || !strings.HasPrefix(filepath.Base(got[n-1]), ".tmp-") {
		t.Errorf("the source and the temp must stay the last two words: %q", got)
	}
}

func TestCloudRemoteFormUploadHasNoRetryFlags(t *testing.T) {
	cs, _, archive, _ := newLocalFormStore(t, "", false)
	cs.localDir, cs.localRoot = "", ""
	cs.remote = "remote"
	var got []string
	cs.execCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return nil, nil
	}
	if err := cs.rcloneCopy(context.Background(), archive, "remote:backup/a.tar"); err != nil {
		t.Fatal(err)
	}
	for _, a := range got {
		if a == "--retries" || a == "--low-level-retries" || a == "--local-no-set-modtime" {
			t.Fatalf("the remote form got %s: %q", a, got)
		}
	}
}

// rclone retries under the same name; the writer swaps the name for a link to a local
// file during the upload. With one rclone attempt the link is never written through, and
// ProxSave's next attempt, under a new random name, succeeds.
func TestCloudLocalFormSwapDuringUploadDoesNotReachTheTarget(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	cs.config.RcloneRetries = 2
	cs.waitForRetry = func(context.Context, time.Duration) error { return nil }
	cs.sleep = func(time.Duration) {}
	victim := newVictim(t)
	rc := &retryingRclone{}
	rc.plant = func(dst string) {
		if err := os.Symlink(victim, dst); err != nil {
			t.Error(err)
		}
	}
	cs.execCommand = rc.exec
	final := filepath.Join(root, filepath.Base(archive))
	if err := cs.UploadToRemotePath(context.Background(), archive, final, false); err != nil {
		t.Fatalf("the next attempt must succeed: %v", err)
	}
	requireVictimUntouched(t, victim)
	if b, _ := os.ReadFile(final); string(b) != "archive" {
		t.Fatalf("final content %q", b)
	}
	requireNoTempIn(t, root)
	if len(rc.names) != 2 || rc.names[0] == rc.names[1] {
		t.Fatalf("every attempt must take a new random temp name, got %q", rc.names)
	}
}

// The swap happens after rclone is done: the temp name is a link when ProxSave looks at
// it. It is refused with the cause "not a regular file", the target keeps content, mode
// and time, and the next attempt succeeds.
func TestCloudLocalFormTempSwappedAfterTheUploadIsRefused(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	victim := newVictim(t)
	calls := 0
	cs.execCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] != "copyto" {
			return nil, nil
		}
		dst := args[len(args)-1]
		calls++
		if calls == 1 {
			return nil, os.Symlink(victim, dst)
		}
		return nil, os.WriteFile(dst, []byte("archive"), 0o644)
	}
	final := filepath.Join(root, filepath.Base(archive))
	cs.config.RcloneRetries = 1
	err := cs.UploadToRemotePath(context.Background(), archive, final, false)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("err = %v, want the cause \"not a regular file\"", err)
	}
	requireVictimUntouched(t, victim)
	if _, serr := os.Lstat(final); !os.IsNotExist(serr) {
		t.Fatalf("a refused temp left a final file: %v", serr)
	}
	requireNoTempIn(t, root)

	cs.config.RcloneRetries = 2
	cs.waitForRetry = func(context.Context, time.Duration) error { return nil }
	cs.sleep = func(time.Duration) {}
	calls = 0
	if err := cs.UploadToRemotePath(context.Background(), archive, final, false); err != nil {
		t.Fatalf("the next attempt must succeed: %v", err)
	}
	requireVictimUntouched(t, victim)
}

// rclone no longer sets the time: ProxSave sets the source's time on the temp through the
// descriptor before the rename.
func TestCloudLocalFormFinalFileCarriesTheSourceMtime(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	want := time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(archive, want, want); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(root, filepath.Base(archive))
	if err := cs.UploadToRemotePath(context.Background(), archive, final, false); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(final)
	if err != nil || !fi.ModTime().Equal(want) {
		t.Fatalf("mtime = %v (%v), want %v", fi.ModTime(), err, want)
	}
}

// A refused time change is a DEBUG fact only: the upload succeeds.
func TestCloudLocalFormRefusedTimeChangeIsNotAFailure(t *testing.T) {
	cs, buf, archive, root := newLocalFormStore(t, "", false)
	old := uploadChtimes
	uploadChtimes = func(*os.File, string, time.Time, time.Time) error { return syscall.EPERM }
	t.Cleanup(func() { uploadChtimes = old })
	final := filepath.Join(root, filepath.Base(archive))
	if err := cs.UploadToRemotePath(context.Background(), archive, final, false); err != nil {
		t.Fatalf("a refused time change failed the upload: %v", err)
	}
	if got := visibleOf(buf.String()); len(got) != 0 {
		t.Fatalf("a refused time change printed %q", got)
	}
}

// The final rename of a local-form upload has the upload's own time limit
// (RCLONE_TIMEOUT_OPERATION), not FS_IO_TIMEOUT: renaming a big bundle on an object-store
// mount can take longer than a metadata call.
func TestCloudLocalFormRenameIsBoundedByTheUploadLimitNotFsIoTimeout(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	cs.config.FsIoTimeoutSeconds = 1
	cs.config.RcloneTimeoutOperation = 60
	t.Cleanup(safefs.SetOsRenameForTest(func(oldpath, newpath string) error {
		time.Sleep(1500 * time.Millisecond) // longer than FS_IO_TIMEOUT, far below the upload limit
		return os.Rename(oldpath, newpath)
	}))
	final := filepath.Join(root, filepath.Base(archive))
	if err := cs.UploadToRemotePath(context.Background(), archive, final, false); err != nil {
		t.Fatalf("a rename slower than FS_IO_TIMEOUT failed the upload: %v", err)
	}
	if _, err := os.Lstat(final); err != nil {
		t.Fatal(err)
	}
}

// A rename that never returns ends with the upload's limit.
func TestCloudLocalFormHungRenameEndsWithTheUploadLimit(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	cs.config.RcloneTimeoutOperation = 1
	release := make(chan struct{})
	t.Cleanup(safefs.SetOsRenameForTest(func(string, string) error { <-release; return errors.New("late") }))
	t.Cleanup(func() { close(release) })
	done := make(chan error, 1)
	go func() {
		done <- cs.UploadToRemotePath(context.Background(), archive, filepath.Join(root, filepath.Base(archive)), false)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a hung rename must fail the upload")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the upload hung on the rename")
	}
}

// Every upload, and every attempt of one, takes a new random temp name.
func TestCloudLocalFormEveryUploadTakesANewTempName(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	var names []string
	cs.execCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "copyto" {
			names = append(names, filepath.Base(args[len(args)-1]))
			return nil, os.WriteFile(args[len(args)-1], []byte("x"), 0o644)
		}
		return nil, nil
	}
	for range 3 {
		if err := cs.UploadToRemotePath(context.Background(), archive, filepath.Join(root, filepath.Base(archive)), false); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for _, n := range names {
		if !uploadTempName.MatchString(n) || seen[n] {
			t.Fatalf("temp names %q: want three distinct .tmp-<16 hex>", names)
		}
		seen[n] = true
	}
}

// Only an absolute destination under the local directory goes through a temp; anything else
// is handed to rclone as it came, with no extra flag.
func TestCloudLocalFormRelativeDestinationIsNotRewritten(t *testing.T) {
	cs, _, archive, _ := newLocalFormStore(t, "", false)
	var got []string
	cs.execCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return nil, nil
	}
	if err := cs.rcloneCopy(context.Background(), archive, "relative/dir/a.tar"); err != nil {
		t.Fatal(err)
	}
	if n := len(got); n == 0 || got[n-1] != "relative/dir/a.tar" || lastFlagValue(got, "--retries") != "" {
		t.Fatalf("argv = %q, want the destination untouched and no retry flag", got)
	}
}

// A cancelled run still removes the temp it made: the removal does not run on the dead
// context.
func TestCloudLocalFormTempIsRemovedAfterTheRunWasCancelled(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs.execCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] != "copyto" {
			return nil, nil
		}
		_ = os.WriteFile(args[len(args)-1], []byte("partial"), 0o644)
		cancel()
		return nil, errors.New("signal: killed")
	}
	err := cs.UploadToRemotePath(ctx, archive, filepath.Join(root, filepath.Base(archive)), false)
	if err == nil {
		t.Fatal("a cancelled upload must fail")
	}
	requireNoTempIn(t, root)
}

// --metadata makes rclone set mode, owner and time by name, through a swapped temp. It is
// switched off only where RCLONE_FLAGS turns it on: the flag does not exist before rclone 1.59.
func TestCloudLocalFormSwitchesMetadataOffOnlyWhenAsked(t *testing.T) {
	for _, tc := range []struct {
		flags []string
		want  bool
	}{
		{nil, false},
		{[]string{"--checkers", "4", "--bwlimit", "10M"}, false},
		{[]string{"--metadata"}, true},
		{[]string{"--metadata=true", "--checkers", "4"}, true},
		{[]string{"-M"}, true},
		{[]string{"-vM"}, true},
	} {
		cs, _, archive, root := newLocalFormStore(t, "", false)
		cs.config.RcloneFlags = tc.flags
		var got []string
		cs.execCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "copyto" {
				got = append([]string(nil), args...)
				return nil, os.WriteFile(args[len(args)-1], []byte("x"), 0o644)
			}
			return nil, nil
		}
		if err := cs.UploadToRemotePath(context.Background(), archive, filepath.Join(root, "a.tar"), false); err != nil {
			t.Fatal(err)
		}
		if has := got[len(got)-3] == "--metadata=false"; has != tc.want {
			t.Errorf("RCLONE_FLAGS %q: --metadata=false last = %v, want %v (argv %q)", tc.flags, has, tc.want, got)
		}
	}
}

// The temp is swapped for a link between its check and the time change: the time goes to
// the inode that was checked, never to the name.
func TestCloudLocalFormTimeGoesToTheCheckedInode(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	victim := newVictim(t)
	old := uploadChtimes
	uploadChtimes = func(f *os.File, name string, atime, mtime time.Time) error {
		if err := os.Remove(name); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(victim, name); err != nil {
			t.Error(err)
		}
		return old(f, name, atime, mtime)
	}
	t.Cleanup(func() { uploadChtimes = old })
	final := filepath.Join(root, filepath.Base(archive))
	err := cs.UploadToRemotePath(context.Background(), archive, final, false)
	requireVictimUntouched(t, victim)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("err = %v, want the refusal \"not a regular file\"", err)
	}
	if _, serr := os.Lstat(final); !os.IsNotExist(serr) {
		t.Fatalf("a refused temp left a final file: %v", serr)
	}
	requireNoTempIn(t, root)
}

// swapTempDuring replaces the name of the temp at the chtimes seam, after the descriptor
// was opened and checked, with what replace creates.
func swapTempDuring(t *testing.T, replace func(name string) error) {
	t.Helper()
	old := uploadChtimes
	uploadChtimes = func(f *os.File, name string, atime, mtime time.Time) error {
		if err := os.Remove(name); err != nil {
			t.Error(err)
		}
		if err := replace(name); err != nil {
			t.Error(err)
		}
		return old(f, name, atime, mtime)
	}
	t.Cleanup(func() { uploadChtimes = old })
}

// The temp is swapped for a link after the time was set on the held file: the name is
// looked at again before the rename and the link is never published.
func TestCloudLocalFormTempSwappedForALinkBeforeTheRenameIsRefused(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	victim := newVictim(t)
	swapTempDuring(t, func(name string) error { return os.Symlink(victim, name) })
	final := filepath.Join(root, filepath.Base(archive))
	err := cs.rcloneCopy(context.Background(), archive, final)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("err = %v, want the cause \"not a regular file\"", err)
	}
	if fi, serr := os.Lstat(final); serr == nil {
		t.Fatalf("the final name exists after a refusal: %v", fi.Mode())
	}
	requireVictimUntouched(t, victim)
	requireNoTempIn(t, root)
}

// The temp is swapped for another regular file: same kind, not the file that was opened.
func TestCloudLocalFormTempReplacedByAnotherFileBeforeTheRenameIsRefused(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	swapTempDuring(t, func(name string) error { return os.WriteFile(name, []byte("other"), 0o644) })
	final := filepath.Join(root, filepath.Base(archive))
	err := cs.rcloneCopy(context.Background(), archive, final)
	if err == nil || !strings.Contains(err.Error(), "replaced before it was published") {
		t.Fatalf("err = %v, want the cause \"replaced before it was published\"", err)
	}
	if _, serr := os.Lstat(final); !os.IsNotExist(serr) {
		t.Fatalf("the replacement was published: %v", serr)
	}
	requireNoTempIn(t, root)
}

// The operator sees the cause on the retry line.
func TestCloudLocalFormReplacedTempShowsItsCauseOnTheAttemptLine(t *testing.T) {
	cs, buf, archive, root := newLocalFormStore(t, "", false)
	cs.config.RcloneRetries = 3
	cs.waitForRetry = func(context.Context, time.Duration) error { return nil }
	cs.sleep = func(time.Duration) {}
	swaps := 0
	old := uploadChtimes
	uploadChtimes = func(f *os.File, name string, atime, mtime time.Time) error {
		swaps++
		if swaps == 1 {
			if err := os.Remove(name); err != nil {
				t.Error(err)
			}
			if err := os.WriteFile(name, []byte("other"), 0o644); err != nil {
				t.Error(err)
			}
		}
		return old(f, name, atime, mtime)
	}
	t.Cleanup(func() { uploadChtimes = old })
	final := filepath.Join(root, filepath.Base(archive))
	if err := cs.UploadToRemotePath(context.Background(), archive, final, false); err != nil {
		t.Fatalf("the second attempt must succeed: %v", err)
	}
	if want := "  Attempt 1/3 failed: replaced before it was published"; !strings.Contains(buf.String(), want+"\n") {
		t.Fatalf("missing %q in:\n%s", want, buf.String())
	}
}

// A worker that outlives the upload's limit still owns the temp descriptor.
func TestCloudLocalFormKeepsTheTempOpenForAnAbandonedWorker(t *testing.T) {
	cs, _, archive, root := newLocalFormStore(t, "", false)
	cs.config.RcloneTimeoutOperation = 60 // 0 would run the worker inline
	temp := filepath.Join(root, ".tmp-0011223344556677")
	if err := os.WriteFile(temp, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release, woke := make(chan struct{}), make(chan error, 1)
	old := uploadChtimes
	uploadChtimes = func(f *os.File, _ string, _, _ time.Time) error {
		cancel()
		<-release
		_, err := f.Stat()
		woke <- err
		return err
	}
	t.Cleanup(func() { uploadChtimes = old })
	_ = cs.sealUploadTemp(ctx, archive, temp)
	close(release)
	if err := <-woke; err != nil {
		t.Fatalf("the abandoned worker found its descriptor closed: %v", err)
	}
}

// A link planted at the temp name shows its cause on the retry line.
func TestCloudLocalFormLinkedTempShowsItsCauseOnTheAttemptLine(t *testing.T) {
	cs, buf, archive, root := newLocalFormStore(t, "", false)
	victim := newVictim(t)
	cs.config.RcloneRetries = 3
	cs.waitForRetry = func(context.Context, time.Duration) error { return nil }
	cs.sleep = func(time.Duration) {}
	swaps := 0
	old := uploadChtimes
	uploadChtimes = func(f *os.File, name string, atime, mtime time.Time) error {
		swaps++
		if swaps == 1 {
			if err := os.Remove(name); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(victim, name); err != nil {
				t.Error(err)
			}
		}
		return old(f, name, atime, mtime)
	}
	t.Cleanup(func() { uploadChtimes = old })
	final := filepath.Join(root, filepath.Base(archive))
	if err := cs.UploadToRemotePath(context.Background(), archive, final, false); err != nil {
		t.Fatalf("the second attempt must succeed: %v", err)
	}
	if want := "  Attempt 1/3 failed: not a regular file"; !strings.Contains(buf.String(), want+"\n") {
		t.Fatalf("missing %q in:\n%s", want, buf.String())
	}
	requireVictimUntouched(t, victim)
}
