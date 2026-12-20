package orchestrator

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/storage"
	"github.com/tis24dev/proxsave/internal/types"
)

// fakeRcloneOnPath puts an executable "rclone" running script first on PATH, so the
// real CloudStorage runs it through safeexec. The retry backoff still runs between the
// attempts, with each wait recorded and returned at once (storage.SetCloudRetryWaitForTest)
// instead of sleeping 2s, 4s, ...
func fakeRcloneOnPath(t *testing.T, script string) *[]time.Duration {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rclone"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake rclone: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var mu sync.Mutex
	waits := &[]time.Duration{}
	restore := storage.SetCloudRetryWaitForTest(func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		*waits = append(*waits, d)
		mu.Unlock()
		return ctx.Err()
	})
	t.Cleanup(restore)
	return waits
}

// visibleLines are the lines an operator sees (no DEBUG), without timestamps.
var uploadTempRe = regexp.MustCompile(`\.tmp-[0-9a-f]{16}`)
var privateLogDirRe = regexp.MustCompile(`\S*/proxsave-log-\d+/`)

func visibleLines(out string) []string {
	var lines []string
	for line := range strings.SplitSeq(strings.TrimRight(out, "\n"), "\n") {
		if _, rest, ok := strings.Cut(line, "] "); ok {
			line = rest
		}
		if line == "" || strings.HasPrefix(line, "DEBUG") {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// syncRealBackend runs one adapter Sync over a real backend and returns the visible
// lines from the block's STEP up to and including its store outcome (the first
// WARNING, or the first line starting with "✓" after "Storing backup...").
func syncRealBackend(t *testing.T, cfg *config.Config, build func(*logging.Logger) storage.Storage, fsInfo *storage.FilesystemInfo, archive string) []string {
	t.Helper()
	logger := logging.New(types.LogLevelInfo, false)
	buf := &bytes.Buffer{}
	logger.SetOutput(buf)
	adapter := NewStorageAdapter(build(logger), logger, cfg)
	adapter.SetFilesystemInfo(fsInfo)
	stats := sampleAdapterStats()
	stats.ArchivePath = archive
	if err := adapter.Sync(context.Background(), stats); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	lines := visibleLines(buf.String())
	for i, line := range lines {
		if strings.HasPrefix(line, "WARNING") || strings.Contains(line, "✓") {
			return lines[:i+1]
		}
	}
	t.Fatalf("no store outcome in:\n%s", buf.String())
	return nil
}

func writeArchive(t *testing.T, sidecars ...string) string {
	t.Helper()
	archive := filepath.Join(t.TempDir(), "host-backup-20261003-100000.tar.zst")
	for _, f := range append([]string{archive}, sidecars...) {
		if f != archive {
			f = archive + f
		}
		if err := os.WriteFile(f, []byte("archive"), 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	return archive
}

func requireExactLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

var cloudFS = &storage.FilesystemInfo{Type: "rclone-remote", IsNetworkFS: true, MountPoint: "remote:backup", Device: "cloud"}

func newRealCloud(t *testing.T, cfg *config.Config) func(*logging.Logger) storage.Storage {
	return func(logger *logging.Logger) storage.Storage {
		cs, err := storage.NewCloudStorage(cfg, logger, "")
		if err != nil {
			t.Fatalf("NewCloudStorage: %v", err)
		}
		return cs
	}
}

// skipRcloneFlags drops, in a fake rclone script, the flags that precede the source and the
// destination of a local-form copyto, leaving them as $1 and $2.
const skipRcloneFlags = "shift; while [ \"${1#--}\" != \"$1\" ]; do case \"$1\" in --local-no-set-modtime) shift;; *) shift 2;; esac; done; "

const failingCopytoScript = "#!/bin/sh\n" +
	"case \"$1\" in\n" +
	"copyto) echo '2026/10/03 10:00:00 ERROR : a: Failed to copy: read-only file system' >&2\n" +
	"  echo '2026/10/03 10:00:00 Failed to copyto: read-only file system' >&2; exit 1;;\n" +
	"esac\nexit 0\n"

// RCLONE_RETRIES > 1 and every attempt failed: the attempt lines, then the outcome,
// with no "  Upload failed" line repeating the cause.
func TestCloudBlockEveryAttemptFailed(t *testing.T) {
	waits := fakeRcloneOnPath(t, failingCopytoScript)
	cfg := &config.Config{CloudEnabled: true, CloudRemote: "remote:backup", RcloneRetries: 2}
	got := syncRealBackend(t, cfg, newRealCloud(t, cfg), cloudFS, writeArchive(t))
	requireExactLines(t, got,
		"STEP     Cloud Storage (rclone)",
		"INFO     Storing backup...",
		"INFO       Attempt 1/2 failed: Failed to copyto: read-only file system",
		"INFO       Attempt 2/2 failed: Failed to copyto: read-only file system",
		"WARNING  ✗ Cloud Storage (rclone): backup not saved",
	)
	// The backoff ran between the two attempts, with the real schedule's first step.
	if len(*waits) != 1 || (*waits)[0] != 2*time.Second {
		t.Fatalf("backoff waits = %v, want [2s]", *waits)
	}
}

// The copy went through and its verification failed: "  Verification failed" with the
// error, not "  Upload failed"; the outcome is unchanged.
func TestCloudBlockVerificationFailed(t *testing.T) {
	fakeRcloneOnPath(t, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"lsl) case \"$2\" in *.tar.zst) echo '        5 2026-10-03 10:00:00.000000000 host-backup-20261003-100000.tar.zst';; esac;;\n"+
		"esac\nexit 0\n")
	cfg := &config.Config{CloudEnabled: true, CloudRemote: "remote:backup", RcloneRetries: 2}
	got := syncRealBackend(t, cfg, newRealCloud(t, cfg), cloudFS, writeArchive(t))
	requireExactLines(t, got,
		"STEP     Cloud Storage (rclone)",
		"INFO     Storing backup...",
		"INFO       Verification failed: size mismatch: local=7 remote=5",
		"WARNING  ✗ Cloud Storage (rclone): backup not saved",
	)
}

// RCLONE_RETRIES = 1: one "  Upload failed" fact with the cause, no attempt line.
func TestCloudBlockSingleAttemptFailed(t *testing.T) {
	fakeRcloneOnPath(t, failingCopytoScript)
	cfg := &config.Config{CloudEnabled: true, CloudRemote: "remote:backup", RcloneRetries: 1}
	got := syncRealBackend(t, cfg, newRealCloud(t, cfg), cloudFS, writeArchive(t))
	requireExactLines(t, got,
		"STEP     Cloud Storage (rclone)",
		"INFO     Storing backup...",
		"INFO       Upload failed: Failed to copyto: read-only file system",
		"WARNING  ✗ Cloud Storage (rclone): backup not saved",
	)
}

// A failed attempt followed by a successful one: the attempt line, then the
// unchanged success outcome.
func TestCloudBlockAttemptFailedThenSaved(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "failed-once")
	fakeRcloneOnPath(t, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"copyto) if [ ! -e "+marker+" ]; then : > "+marker+"; echo '2026/10/03 10:00:00 Failed to copyto: connection reset by peer' >&2; exit 1; fi; exit 0;;\n"+
		"lsl) case \"$2\" in *.tar.zst) echo '        7 2026-10-03 10:00:00.000000000 host-backup-20261003-100000.tar.zst';; esac; exit 0;;\n"+
		"esac\nexit 0\n")
	cfg := &config.Config{CloudEnabled: true, CloudRemote: "remote:backup", RcloneRetries: 2}
	got := syncRealBackend(t, cfg, newRealCloud(t, cfg), cloudFS, writeArchive(t))
	requireExactLines(t, got,
		"STEP     Cloud Storage (rclone)",
		"INFO     Storing backup...",
		"INFO       Attempt 1/2 failed: Failed to copyto: connection reset by peer",
		"INFO     ✓ Cloud Storage (rclone): backup saved",
	)
}

// What a failing SIDECAR upload prints with RCLONE_RETRIES=3, every visible line of
// the block up to its outcome. Round 3 leaves it as it is (the maintainer decides):
// the attempt lines do not name the sidecar, and the "  Sidecar failed" fact repeats
// the cause after them.
func TestCloudBlockSidecarFailedWithThreeAttempts(t *testing.T) {
	waits := fakeRcloneOnPath(t, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"copyto) case \"$2\" in *.sha256) echo '2026/10/03 10:00:00 Failed to copyto: permission denied' >&2; exit 1;; esac; exit 0;;\n"+
		"lsl) case \"$2\" in *.tar.zst) echo '        7 2026-10-03 10:00:00.000000000 host-backup-20261003-100000.tar.zst';; esac; exit 0;;\n"+
		"esac\nexit 0\n")
	cfg := &config.Config{CloudEnabled: true, CloudRemote: "remote:backup", RcloneRetries: 3}
	got := syncRealBackend(t, cfg, newRealCloud(t, cfg), cloudFS, writeArchive(t, ".sha256"))
	if len(*waits) != 2 || (*waits)[0] != 2*time.Second || (*waits)[1] != 4*time.Second {
		t.Fatalf("backoff waits = %v, want [2s 4s]", *waits)
	}
	requireExactLines(t, got,
		"STEP     Cloud Storage (rclone)",
		"INFO     Storing backup...",
		"INFO       Attempt 1/3 failed: Failed to copyto: permission denied",
		"INFO       Attempt 2/3 failed: Failed to copyto: permission denied",
		"INFO       Attempt 3/3 failed: Failed to copyto: permission denied",
		"INFO       Sidecar failed: host-backup-20261003-100000.tar.zst.sha256: Failed to copyto: permission denied",
		"WARNING  ⚠ Cloud Storage (rclone): backup saved, sidecar file not saved",
	)
}

// A secondary directory that cannot be created at step [6]: the same fact as at
// storage init and in the step [8] log copy, then "✗ ... backup not saved".
func TestSecondaryBlockDirectoryNotCreated(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	cfg := &config.Config{SecondaryEnabled: true, SecondaryPath: filepath.Join(blocker, "sub")}
	build := func(logger *logging.Logger) storage.Storage {
		s, err := storage.NewSecondaryStorage(cfg, logger, "")
		if err != nil {
			t.Fatalf("NewSecondaryStorage: %v", err)
		}
		return s
	}
	got := syncRealBackend(t, cfg, build, &storage.FilesystemInfo{Type: storage.FilesystemExt4, SupportsOwnership: true}, writeArchive(t))
	requireExactLines(t, got,
		"STEP     Secondary Storage",
		"INFO     Storing backup...",
		"INFO       Directory not created: not a directory",
		"WARNING  ✗ Secondary Storage: backup not saved",
	)
}

// Step [8], cloud log copy: with RCLONE_RETRIES > 1 all failed, the attempt lines
// then the outcome (no "  Copy failed"); with one attempt, "  Copy failed" carries
// the cause.
func TestDispatchLogFileCloudAttempts(t *testing.T) {
	fakeRcloneOnPath(t, failingCopytoScript)
	for _, tc := range []struct {
		retries int
		facts   []string
	}{
		{2, []string{
			"INFO       Attempt 1/2 failed: Failed to copyto: read-only file system",
			"INFO       Attempt 2/2 failed: Failed to copyto: read-only file system",
		}},
		{1, []string{"INFO       Copy failed: Failed to copyto: read-only file system"}},
	} {
		var buf bytes.Buffer
		logger := logging.New(types.LogLevelInfo, false)
		logger.SetOutput(&buf)
		cfg := &config.Config{CloudEnabled: true, CloudLogPath: "/logs", CloudRemote: "remote", RcloneRetries: tc.retries, FsIoTimeoutSeconds: 30}
		o := &Orchestrator{logger: logger, cfg: cfg}
		src := writeSrcLog(t)
		if err := o.dispatchLogFile(context.Background(), src); err != nil {
			t.Fatalf("dispatchLogFile: %v", err)
		}
		want := append([]string{
			"INFO     Dispatching log file: " + filepath.Base(src),
			"INFO     Cloud: remote:/logs/" + filepath.Base(src),
		}, tc.facts...)
		want = append(want, "WARNING  ⚠ Log not copied to cloud")
		requireExactLines(t, visibleLines(buf.String()), want...)
	}
}

// Step [8] with CLOUD_REMOTE a local directory: the log goes INSIDE it
// (CLOUD_LOG_PATH under CLOUD_REMOTE, CLOUD_REMOTE_PATH not involved), the "Cloud:"
// line names that path, and rclone receives it without a "<name>:" prefix and
// without the directory joined twice.
func TestDispatchLogFileCloudLocalDirectory(t *testing.T) {
	record := filepath.Join(t.TempDir(), "argv")
	// copyto does what rclone's local backend does: parents 0755, the file 0644.
	fakeRcloneOnPath(t, "#!/bin/sh\n"+
		"echo \"$*\" >> "+record+"\n"+
		"case \"$1\" in\n"+
		"copyto) "+skipRcloneFlags+"mkdir -p -m 0755 \"$(dirname \"$2\")\" && cp \"$1\" \"$2\" && chmod 0644 \"$2\";;\n"+
		"lsl) echo \"        7 2026-10-03 10:00:00.000000000 $(basename \"$2\")\";;\n"+
		"esac\n")
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&buf)
	root := filepath.Join(t.TempDir(), "cloud")
	cfg := &config.Config{CloudEnabled: true, CloudRemote: root, CloudRemotePath: "host1", CloudLogPath: "/proxsave/log", RcloneRetries: 1, FsIoTimeoutSeconds: 30}
	o := &Orchestrator{logger: logger, cfg: cfg}
	registerCloudInitFS(o, &storage.FilesystemInfo{Type: storage.FilesystemExt4, SupportsOwnership: true})
	src := writeSrcLog(t)
	if err := o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatalf("dispatchLogFile: %v", err)
	}
	dest := root + "/proxsave/log/" + filepath.Base(src)
	requireExactLines(t, visibleLines(buf.String()),
		"INFO     Dispatching log file: "+filepath.Base(src),
		"INFO     Cloud: "+dest,
		"INFO     ✓ Log copied to cloud",
	)
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("read the fake rclone record: %v", err)
	}
	// rclone takes a path, so it is handed a private copy of the log in a random
	// directory (same base name), not the log's own name.
	recorded := privateLogDirRe.ReplaceAllString(strings.TrimSpace(string(data)), filepath.Dir(src)+"/")
	// The upload goes to a random ".tmp-" name in the destination folder and is renamed.
	recorded = uploadTempRe.ReplaceAllString(recorded, ".tmp-<rand>")
	requireExactLines(t, strings.Split(recorded, "\n"),
		"copyto --retries 1 --low-level-retries 1 --local-no-set-modtime "+src+" "+filepath.Dir(dest)+"/.tmp-<rand>",
		"lsl "+dest,
	)
	// The log gets the mode the Secondary log copy creates (0640), not rclone's 0644.
	if st, err := os.Stat(dest); err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("log mode = %v (%v), want 0640 like the Secondary log copy", st.Mode().Perm(), err)
	}
}

// Step [8], CLOUD_REMOTE a local directory and a CLOUD_LOG_PATH that resolves outside
// it: refused before rclone runs. The "Cloud:" line names the resolved destination,
// the fact names the cleaned CLOUD_REMOTE directory.
func TestDispatchLogFileCloudLogPathOutside(t *testing.T) {
	record := filepath.Join(t.TempDir(), "argv")
	fakeRcloneOnPath(t, "#!/bin/sh\necho \"$*\" >> "+record+"\nexit 0\n")
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&buf)
	cfg := &config.Config{CloudEnabled: true, CloudRemote: "/mnt/cloud/", CloudLogPath: "../logs", FsIoTimeoutSeconds: 30}
	o := &Orchestrator{logger: logger, cfg: cfg}
	src := writeSrcLog(t)
	if err := o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatalf("dispatchLogFile: %v", err)
	}
	requireExactLines(t, visibleLines(buf.String()),
		"INFO     Dispatching log file: "+filepath.Base(src),
		"INFO     Cloud: /mnt/logs/"+filepath.Base(src),
		"INFO       CLOUD_LOG_PATH: outside /mnt/cloud",
		"WARNING  ⚠ Log not copied to cloud",
	)
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("rclone must not run for a refused destination (record err=%v)", err)
	}
}

// Step [8] cloud log copy, RCLONE_RETRIES = 1: an operation timeout is
// "  Copy failed: timed out after <N>s", and a verification that failed after a good
// copy is "  Verification failed: <error>"; the outcome stays "⚠ Log not copied".
func TestDispatchLogFileCloudTimeoutAndVerification(t *testing.T) {
	for _, tc := range []struct {
		name, script, fact string
		timeout            int
	}{
		{"timeout", "#!/bin/sh\ncase \"$1\" in\ncopyto) exec sleep 10;;\nesac\nexit 0\n",
			"INFO       Copy failed: timed out after 1s", 1},
		{"verification", "#!/bin/sh\ncase \"$1\" in\nlsl) echo \"        5 2026-10-03 10:00:00.000000000 $(basename \"$2\")\";;\nesac\nexit 0\n",
			"INFO       Verification failed: size mismatch: local=7 remote=5", 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeRcloneOnPath(t, tc.script)
			var buf bytes.Buffer
			logger := logging.New(types.LogLevelInfo, false)
			logger.SetOutput(&buf)
			cfg := &config.Config{CloudEnabled: true, CloudLogPath: "/logs", CloudRemote: "remote", RcloneRetries: 1,
				RcloneTimeoutOperation: tc.timeout, FsIoTimeoutSeconds: 30}
			o := &Orchestrator{logger: logger, cfg: cfg}
			src := writeSrcLog(t)
			if err := o.dispatchLogFile(context.Background(), src); err != nil {
				t.Fatalf("dispatchLogFile: %v", err)
			}
			requireExactLines(t, visibleLines(buf.String()),
				"INFO     Dispatching log file: "+filepath.Base(src),
				"INFO     Cloud: remote:/logs/"+filepath.Base(src),
				tc.fact,
				"WARNING  ⚠ Log not copied to cloud",
			)
		})
	}
}

// CLOUD_LOG_PATH outside the local CLOUD_REMOTE AND the local log unreadable: on
// screen only the refusal, but the source probe still runs and its result is DEBUG.
func TestDispatchLogFileCloudLogPathOutsideKeepsTheProbe(t *testing.T) {
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&buf)
	cfg := &config.Config{CloudEnabled: true, CloudRemote: "/mnt/cloud", CloudLogPath: "../logs", FsIoTimeoutSeconds: 30}
	o := &Orchestrator{logger: logger, cfg: cfg, fs: logStatDeniedFS{}}
	o.copyLogToCloudFn = func(context.Context, string, string) error {
		t.Fatal("the upload must not run for a refused destination")
		return nil
	}
	src := writeSrcLog(t)
	if err := o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatalf("dispatchLogFile: %v", err)
	}
	requireExactLines(t, visibleLines(buf.String()),
		"INFO     Dispatching log file: "+filepath.Base(src),
		"INFO     Cloud: /mnt/logs/"+filepath.Base(src),
		"INFO       CLOUD_LOG_PATH: outside /mnt/cloud",
		"WARNING  ⚠ Log not copied to cloud",
	)
	if !strings.Contains(buf.String(), "source log "+src+" not accessible either: open "+src+": permission denied") {
		t.Fatalf("the probe result must be in DEBUG:\n%s", buf.String())
	}
}

// Step [6], CLOUD_REMOTE a local directory: owner and mode are set like the
// Secondary's, and a chown that fails (unprivileged run) closes the block with the
// Secondary's facts and the cloud outcome "backup saved, permissions not set".
func TestCloudBlockLocalDirectoryPermissions(t *testing.T) {
	fakeRcloneOnPath(t, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"copyto) "+skipRcloneFlags+"cp \"$1\" \"$2\" && chmod 0644 \"$2\";;\n"+
		"lsl) if [ -f \"$2\" ]; then echo \"        7 2026-10-03 10:00:00.000000000 $(basename \"$2\")\"; fi;;\n"+
		"esac\n")
	root := filepath.Join(t.TempDir(), "cloud")
	cfg := &config.Config{CloudEnabled: true, CloudRemote: root, RcloneRetries: 1}
	archive := writeArchive(t)
	got := syncRealBackend(t, cfg, newRealCloud(t, cfg), nil, archive)
	name := filepath.Base(archive)
	if detected, err := storage.NewFilesystemDetector(logging.New(types.LogLevelInfo, false)).DetectFilesystem(context.Background(), root); err != nil || !detected.SupportsOwnership {
		t.Skipf("the temporary directory's filesystem takes no ownership here (%v): nothing is set, like on the Secondary", err)
	}
	if st, err := os.Stat(filepath.Join(root, name)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("archive mode = %v (%v), want 0600 like the Secondary", st.Mode().Perm(), err)
	}
	if os.Geteuid() == 0 {
		if last := got[len(got)-1]; last != "INFO     ✓ Cloud Storage (rclone): backup saved" {
			t.Fatalf("root: the block closes on the saved outcome, got:\n%s", strings.Join(got, "\n"))
		}
		return
	}
	tail := got[len(got)-2:]
	requireExactLines(t, tail,
		"INFO       Owner failed: "+name+": operation not permitted",
		"WARNING  ⚠ Cloud Storage (rclone): backup saved, permissions not set",
	)
}

// Step [6], CLOUD_REMOTE a local directory that cannot be (re)created before the copy:
// the Secondary's fact, then "✗ ... backup not saved".
func TestCloudBlockLocalDirectoryNotCreated(t *testing.T) {
	fakeRcloneOnPath(t, "#!/bin/sh\nexit 0\n")
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	cfg := &config.Config{CloudEnabled: true, CloudRemote: filepath.Join(blocker, "cloud"), RcloneRetries: 1}
	localFS := &storage.FilesystemInfo{Type: storage.FilesystemExt4, SupportsOwnership: true}
	got := syncRealBackend(t, cfg, newRealCloud(t, cfg), localFS, writeArchive(t))
	requireExactLines(t, got,
		"STEP     Cloud Storage (rclone)",
		"INFO     Storing backup...",
		"INFO       Directory not created: not a directory",
		"WARNING  ✗ Cloud Storage (rclone): backup not saved",
	)
}

// Step [8], local directory: a log whose mode cannot be set is there anyway:
// "  Permissions failed: <log>: <cause>" and "⚠ Log copied to cloud, permissions not set".
func TestDispatchLogFileCloudLocalLogPermissionsFailed(t *testing.T) {
	// The upload is renamed into place, so the final name is a regular file by the time the
	// verification lists it. That listing swaps it for a dangling symlink, which is what the
	// share's writer could do before the permission pass, so the pass fails on it.
	fakeRcloneOnPath(t, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"copyto) "+skipRcloneFlags+"mkdir -p -m 0755 \"$(dirname \"$2\")\" && cp \"$1\" \"$2\";;\n"+
		"lsl) if [ -f \"$2\" ] && [ ! -L \"$2\" ]; then rm -f \"$2\" && ln -s /nonexistent/target \"$2\"; fi\n"+
		"  echo \"        7 2026-10-03 10:00:00.000000000 $(basename \"$2\")\";;\n"+
		"esac\n")
	root := filepath.Join(t.TempDir(), "cloud")
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&buf)
	cfg := &config.Config{CloudEnabled: true, CloudRemote: root, CloudLogPath: "/proxsave/log", RcloneRetries: 1, FsIoTimeoutSeconds: 30}
	o := &Orchestrator{logger: logger, cfg: cfg}
	registerCloudInitFS(o, &storage.FilesystemInfo{Type: storage.FilesystemExt4, SupportsOwnership: true})
	src := writeSrcLog(t)
	if err := o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatalf("dispatchLogFile: %v", err)
	}
	dest := root + "/proxsave/log/" + filepath.Base(src)
	requireExactLines(t, visibleLines(buf.String()),
		"INFO     Dispatching log file: "+filepath.Base(src),
		"INFO     Cloud: "+dest,
		"INFO       Permissions failed: "+filepath.Base(src)+": too many levels of symbolic links",
		"WARNING  ⚠ Log copied to cloud, permissions not set",
	)
	// The log directory rclone created keeps its 0755, like the Secondary log directory.
	if st, err := os.Stat(filepath.Dir(dest)); err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("log directory mode = %v (%v), want 0755", st.Mode().Perm(), err)
	}
}

// Dry run, step [8]: the log stays in LOG_PATH. Each enabled destination names where
// the copy would go, runs the checks the real run makes that only read (cloud:
// CLOUD_LOG_PATH outside the local directory, source log readable) with their facts
// and outcomes, and otherwise ends on the SKIP. Nothing is written there (no
// SECONDARY_LOG_PATH mkdir, no rclone), checked on real temp dirs and on the argv.
func TestDispatchLogFileDryRunCopiesNothing(t *testing.T) {
	record := filepath.Join(t.TempDir(), "argv")
	fakeRcloneOnPath(t, "#!/bin/sh\necho \"$*\" >> "+record+"\nexit 0\n")
	src := writeSrcLog(t)
	name := filepath.Base(src)
	for _, tc := range []struct {
		name    string
		logPath string
		fs      FS
		cloud   []string
	}{
		{"checks pass", "/proxsave/log", nil, []string{
			"INFO     Cloud: <ROOT>/cloud/proxsave/log/" + name,
			"SKIP     Log copy: dry run mode",
		}},
		{"outside", "../outside", nil, []string{
			"INFO     Cloud: <ROOT>/outside/" + name,
			"INFO       CLOUD_LOG_PATH: outside <ROOT>/cloud",
			"WARNING  ⚠ Log not copied to cloud",
		}},
		{"source unreadable", "/proxsave/log", logStatDeniedFS{}, []string{
			"INFO     Cloud: <ROOT>/cloud/proxsave/log/" + name,
			"INFO       Source log not accessible: permission denied",
			"WARNING  ⚠ Log not copied to cloud",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := logging.New(types.LogLevelInfo, false)
			logger.SetOutput(&buf)
			base := t.TempDir()
			secondaryLog := filepath.Join(base, "secondary-log")
			cfg := &config.Config{SecondaryEnabled: true, SecondaryLogPath: secondaryLog,
				CloudEnabled: true, CloudRemote: filepath.Join(base, "cloud"), CloudLogPath: tc.logPath, FsIoTimeoutSeconds: 30}
			o := &Orchestrator{logger: logger, cfg: cfg, dryRun: true, fs: tc.fs}
			if err := o.dispatchLogFile(context.Background(), src); err != nil {
				t.Fatalf("dispatchLogFile: %v", err)
			}
			want := []string{
				"INFO     Dispatching log file: " + name,
				"INFO     Secondary: " + filepath.Join(secondaryLog, name),
				"SKIP     Log copy: dry run mode",
			}
			for _, line := range tc.cloud {
				want = append(want, strings.ReplaceAll(line, "<ROOT>", base))
			}
			requireExactLines(t, visibleLines(buf.String()), want...)
			if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
				t.Fatalf("a dry run writes nothing on the destinations, found %v (%v)", entries, err)
			}
			if _, err := os.Stat(record); !os.IsNotExist(err) {
				t.Fatalf("rclone must not run in a dry run")
			}
			if _, err := os.Stat(src); err != nil {
				t.Fatalf("the log stays in LOG_PATH: %v", err)
			}
		})
	}

	// Only the enabled destinations.
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&buf)
	o := &Orchestrator{logger: logger, cfg: &config.Config{}, dryRun: true}
	if err := o.dispatchLogFile(context.Background(), src); err != nil {
		t.Fatalf("dispatchLogFile: %v", err)
	}
	requireExactLines(t, visibleLines(buf.String()), "INFO     Dispatching log file: "+name)
}

// The whole dry-run block of step [8], through FinalizeAfterRun as the backup run
// calls it.
func TestFinalizeAfterRunDryRunLogBlock(t *testing.T) {
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&buf)
	logPath := filepath.Join(t.TempDir(), "backup-node-20261003-100000.log")
	if err := logger.OpenLogFile(logPath); err != nil {
		t.Fatalf("OpenLogFile: %v", err)
	}
	secondaryLog := filepath.Join(t.TempDir(), "secondary-log")
	cfg := &config.Config{SecondaryEnabled: true, SecondaryLogPath: secondaryLog, CloudEnabled: true, CloudRemote: "remote", CloudLogPath: "/logs", FsIoTimeoutSeconds: 30}
	o := New(logger, true)
	o.SetConfig(cfg)
	o.copyLogToCloudFn = func(context.Context, string, string) error {
		t.Fatal("a dry run copies no log to the cloud")
		return nil
	}
	o.FinalizeAfterRun(context.Background(), &BackupStats{})
	name := filepath.Base(logPath)
	requireExactLines(t, visibleLines(buf.String()),
		"STEP     [9] Log file management",
		"INFO     Closing log file: "+logPath,
		"INFO     Dispatching log file: "+name,
		"INFO     Secondary: "+filepath.Join(secondaryLog, name),
		"SKIP     Log copy: dry run mode",
		"INFO     Cloud: remote:/logs/"+name,
		"SKIP     Log copy: dry run mode",
	)
	if _, err := os.Stat(secondaryLog); !os.IsNotExist(err) {
		t.Fatalf("no SECONDARY_LOG_PATH mkdir in a dry run (stat err=%v)", err)
	}
}

// registerCloudInitFS registers a cloud target carrying the filesystem the storage
// initialization detected, the one step [8] reuses for the log mode.
func registerCloudInitFS(o *Orchestrator, info *storage.FilesystemInfo) {
	adapter := NewStorageAdapter(&fakeStorageBackend{name: "Cloud Storage (rclone)", location: storage.LocationCloud, enabled: true}, o.logger, o.cfg)
	adapter.SetFilesystemInfo(info)
	o.RegisterStorageTarget(adapter)
}

// Step [8], local directory: the log mode follows the detection made at storage init.
// With or without ownership the log gets the Secondary log's 0640; no cloud target
// detected leaves rclone's 0644.
func TestDispatchLogFileCloudLocalLogModeReusesInitDetection(t *testing.T) {
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"copyto) " + skipRcloneFlags + "mkdir -p -m 0755 \"$(dirname \"$2\")\" && cp \"$1\" \"$2\" && chmod 0644 \"$2\";;\n" +
		"lsl) echo \"        7 2026-10-03 10:00:00.000000000 $(basename \"$2\")\";;\n" +
		"esac\n"
	for _, tc := range []struct {
		name string
		info *storage.FilesystemInfo
		mode os.FileMode
	}{
		{"ownership", &storage.FilesystemInfo{Type: storage.FilesystemExt4, SupportsOwnership: true}, 0o640},
		{"no ownership", &storage.FilesystemInfo{Type: storage.FilesystemFAT32}, 0o640},
		{"no cloud target", nil, 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeRcloneOnPath(t, script)
			var buf bytes.Buffer
			logger := logging.New(types.LogLevelInfo, false)
			logger.SetOutput(&buf)
			root := filepath.Join(t.TempDir(), "cloud")
			cfg := &config.Config{CloudEnabled: true, CloudRemote: root, CloudLogPath: "/proxsave/log", RcloneRetries: 1, FsIoTimeoutSeconds: 30}
			o := &Orchestrator{logger: logger, cfg: cfg}
			if tc.info != nil {
				registerCloudInitFS(o, tc.info)
			}
			src := writeSrcLog(t)
			if err := o.dispatchLogFile(context.Background(), src); err != nil {
				t.Fatalf("dispatchLogFile: %v", err)
			}
			dest := root + "/proxsave/log/" + filepath.Base(src)
			if st, err := os.Stat(dest); err != nil || st.Mode().Perm() != tc.mode {
				t.Fatalf("log mode = %v (%v), want %v", st.Mode().Perm(), err, tc.mode)
			}
			if entries, _ := os.ReadDir(filepath.Dir(dest)); len(entries) != 1 {
				t.Fatalf("no ownership probe in the log directory: %v", entries)
			}
			if !strings.Contains(buf.String(), "✓ Log copied to cloud\n") {
				t.Fatalf("the log is copied:\n%s", buf.String())
			}
		})
	}
}

// Step [8], CLOUD_REMOTE a local directory: the log chmod (SetLocalLogMode, inside
// copyLogToCloud) only ever sees a destination inside the CLOUD_REMOTE directory. An
// absolute CLOUD_LOG_PATH is placed under CLOUD_REMOTE, never at that absolute path on
// the host; a CLOUD_LOG_PATH that resolves outside it is refused before the upload, so
// neither rclone nor the chmod runs.
func TestDispatchLogFileCloudLogChmodStaysInsideTheShare(t *testing.T) {
	for _, tc := range []struct {
		name, logPath string
		uploaded      bool
	}{
		{"absolute", "/var/log/proxsave", true},
		{"absolute with traversal", "/../../outside", false},
		{"relative traversal", "../outside", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := logging.New(types.LogLevelInfo, false)
			logger.SetOutput(&buf)
			root := filepath.Join(t.TempDir(), "cloud")
			cfg := &config.Config{CloudEnabled: true, CloudRemote: root, CloudLogPath: tc.logPath, FsIoTimeoutSeconds: 30}
			o := &Orchestrator{logger: logger, cfg: cfg}
			var dests []string
			o.copyLogToCloudFn = func(_ context.Context, _, destPath string) error {
				dests = append(dests, destPath)
				return nil
			}
			src := writeSrcLog(t)
			if err := o.dispatchLogFile(context.Background(), src); err != nil {
				t.Fatalf("dispatchLogFile: %v", err)
			}
			if !tc.uploaded {
				if len(dests) != 0 {
					t.Fatalf("upload (and its chmod) ran for a refused CLOUD_LOG_PATH: %v", dests)
				}
				if !strings.Contains(buf.String(), "CLOUD_LOG_PATH: outside "+root) {
					t.Fatalf("missing the refusal in:\n%s", buf.String())
				}
				return
			}
			want := filepath.Join(root, tc.logPath, filepath.Base(src))
			if len(dests) != 1 || dests[0] != want {
				t.Fatalf("upload destinations = %v, want [%s] inside %s", dests, want, root)
			}
		})
	}
}
