package storage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

func TestFilesystemDetectorTestOwnershipSupportRejectsNonDirectory(t *testing.T) {
	detector := NewFilesystemDetector(newTestLogger())

	tmp := t.TempDir()
	file := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if detector.testOwnershipSupport(context.Background(), file) {
		t.Fatalf("expected ownership support test to fail for non-directory path")
	}
}

func TestFilesystemDetectorTestOwnershipSupportSucceedsInTempDir(t *testing.T) {
	detector := NewFilesystemDetector(newTestLogger())
	if ok := detector.testOwnershipSupport(context.Background(), t.TempDir()); !ok {
		t.Fatalf("expected ownership support test to succeed in temp dir")
	}
}

func TestParseFilesystemType_CoversKnownAndUnknownTypes(t *testing.T) {
	cases := []struct {
		in   string
		want FilesystemType
	}{
		{"ext4", FilesystemExt4},
		{"EXT3", FilesystemExt3},
		{"ext2", FilesystemExt2},
		{"xfs", FilesystemXFS},
		{"btrfs", FilesystemBtrfs},
		{"zfs", FilesystemZFS},
		{"jfs", FilesystemJFS},
		{"reiserfs", FilesystemReiserFS},
		{"overlay", FilesystemOverlay},
		{"tmpfs", FilesystemTmpfs},
		{"vfat", FilesystemFAT32},
		{"fat32", FilesystemFAT32},
		{"fat", FilesystemFAT},
		{"fat16", FilesystemFAT},
		{"msdos", FilesystemMSDOS},
		{"MSDOS", FilesystemMSDOS},
		{"exfat", FilesystemExFAT},
		{"ntfs", FilesystemNTFS},
		{"ntfs-3g", FilesystemNTFS},
		{"fuse", FilesystemFUSE},
		{"fuse.sshfs", FilesystemFUSE},
		{"fuse.smbnetfs", FilesystemFUSE},
		{"nfs", FilesystemNFS},
		{"nfs4", FilesystemNFS4},
		{"cifs", FilesystemCIFS},
		{"smb", FilesystemCIFS},
		{"smbfs", FilesystemCIFS},
		{"smb3", FilesystemCIFS},
		{"definitely-unknown", FilesystemUnknown},
	}

	for _, tc := range cases {
		if got := parseFilesystemType(tc.in); got != tc.want {
			t.Fatalf("parseFilesystemType(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}

// An msdos mount has its own type and behaves like fat for every user of the type: no
// ownership, excluded from chown/chmod, and no mode set on the Cloud and Secondary copies.
// vfat keeps its own type with the same behaviour.
func TestMsdosBehavesLikeFAT(t *testing.T) {
	if got := parseFilesystemType("msdos"); got != FilesystemMSDOS || string(got) != "msdos" {
		t.Fatalf("parseFilesystemType(msdos) = %q, want %q", got, "msdos")
	}
	if got := parseFilesystemType("vfat"); got != FilesystemFAT32 || string(got) != "vfat" {
		t.Fatalf("parseFilesystemType(vfat) = %q, want %q", got, "vfat")
	}
	for _, fs := range []FilesystemType{FilesystemMSDOS, FilesystemFAT32} {
		if got, want := fs.hasNoUnixModes(), FilesystemFAT.hasNoUnixModes(); got != want || !got {
			t.Fatalf("%q hasNoUnixModes() = %v, want %v (as fat)", fs, got, want)
		}
		if got, want := fs.ShouldAutoExclude(), FilesystemFAT.ShouldAutoExclude(); got != want || !got {
			t.Fatalf("%q ShouldAutoExclude() = %v, want %v (as fat)", fs, got, want)
		}
		if got, want := fs.SupportsUnixOwnership(), FilesystemFAT.SupportsUnixOwnership(); got != want || got {
			t.Fatalf("%q SupportsUnixOwnership() = %v, want %v (as fat)", fs, got, want)
		}
		if got, want := fs.IsNetworkFilesystem(), FilesystemFAT.IsNetworkFilesystem(); got != want || got {
			t.Fatalf("%q IsNetworkFilesystem() = %v, want %v (as fat)", fs, got, want)
		}
	}
}

func TestUnescapeOctal(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`/mnt/with\\040space`, `/mnt/with\ space`}, // first backslash literal, second escapes octal
		{`/mnt/with\040space`, "/mnt/with space"},
		{`/mnt/with\011tab`, "/mnt/with\ttab"},
		{`/mnt/with\012nl`, "/mnt/with\nnl"},
		{`/mnt/invalid\0xx`, `/mnt/invalid\0xx`},
		{`/mnt/trailing\04`, `/mnt/trailing\04`}, // too short to parse
	}
	for _, tc := range cases {
		if got := unescapeOctal(tc.in); got != tc.want {
			t.Fatalf("unescapeOctal(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}

func TestFilesystemDetectorDetectFilesystem_ErrorsOnMissingPath(t *testing.T) {
	detector := NewFilesystemDetector(newTestLogger())
	_, err := detector.DetectFilesystem(context.Background(), filepath.Join(t.TempDir(), "does-not-exist"))
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "path does not exist") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestFilesystemDetectorDetectFilesystem_SucceedsForTempDir(t *testing.T) {
	detector := NewFilesystemDetector(newTestLogger())
	dir := t.TempDir()
	info, err := detector.DetectFilesystem(context.Background(), dir)
	if err != nil {
		t.Fatalf("DetectFilesystem error: %v", err)
	}
	if info == nil {
		t.Fatalf("expected FilesystemInfo")
	}
	if info.Path != dir {
		t.Fatalf("Path=%q want %q", info.Path, dir)
	}
	if info.MountPoint == "" {
		t.Fatalf("expected non-empty MountPoint")
	}
	if info.Device == "" {
		t.Fatalf("expected non-empty Device")
	}
	if info.SupportsOwnership != info.Type.SupportsUnixOwnership() && !info.Type.IsNetworkFilesystem() {
		t.Fatalf("SupportsOwnership=%v does not match SupportsUnixOwnership=%v for type=%q", info.SupportsOwnership, info.Type.SupportsUnixOwnership(), info.Type)
	}
}

func TestFilesystemDetectorGetMountPoint_PicksProcForProcPaths(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("this test depends on /proc mounts")
	}
	detector := NewFilesystemDetector(newTestLogger())
	fi, err := os.Stat("/proc/self")
	if err != nil {
		t.Fatal(err)
	}
	mp, _, err := detector.getMountPoint(context.Background(), "/proc/self", fi)
	if err != nil {
		t.Fatalf("getMountPoint error: %v", err)
	}
	if mp != "/proc" {
		t.Fatalf("mountPoint=%q want %q", mp, "/proc")
	}
}

func TestFilesystemDetectorGetFilesystemType_ReturnsUnknownForProc(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("this test depends on /proc mounts and statfs")
	}
	detector := NewFilesystemDetector(newTestLogger())
	fsType, device, err := detector.getFilesystemType(context.Background(), "/proc")
	if err != nil {
		t.Fatalf("getFilesystemType error: %v", err)
	}
	if device == "" {
		t.Fatalf("expected non-empty device")
	}
	if fsType != FilesystemUnknown {
		t.Fatalf("fsType=%q want %q", fsType, FilesystemUnknown)
	}
}

func TestFilesystemDetectorGetFilesystemType_ErrorsWhenMountPointMissing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("this test depends on statfs")
	}
	detector := NewFilesystemDetector(newTestLogger())
	_, _, err := detector.getFilesystemType(context.Background(), "/this/does/not/exist")
	if err == nil {
		t.Fatalf("expected error")
	}
}

func TestFilesystemDetectorGetFilesystemType_ErrorsWhenMountPointNotInProcMounts(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("this test depends on /proc mounts and statfs")
	}
	detector := NewFilesystemDetector(newTestLogger())
	_, _, err := detector.getFilesystemType(context.Background(), "/proc/")
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "filesystem type not found") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestFilesystemDetectorDetectFilesystem_UsesInjectedHooksAndCoversNetworkAndAutoExclude(t *testing.T) {
	detector := NewFilesystemDetector(newTestLogger())
	dir := t.TempDir()

	detector.mountPointLookup = func(path string) (string, error) {
		if path != dir {
			t.Fatalf("unexpected path: %q", path)
		}
		return "/mnt", nil
	}
	detector.filesystemTypeLookup = func(ctx context.Context, mountPoint string) (FilesystemType, string, error) {
		if mountPoint != "/mnt" {
			t.Fatalf("unexpected mountPoint: %q", mountPoint)
		}
		// Network filesystem triggers ownership runtime check.
		return FilesystemNFS, "server:/export", nil
	}

	// Cover both branches inside the network ownership check.
	detector.ownershipSupportTest = func(ctx context.Context, path string) bool { return true }
	info, err := detector.DetectFilesystem(context.Background(), dir)
	if err != nil {
		t.Fatalf("DetectFilesystem error: %v", err)
	}
	if !info.IsNetworkFS || info.Type != FilesystemNFS || !info.SupportsOwnership {
		t.Fatalf("unexpected info: %+v", info)
	}

	detector.ownershipSupportTest = func(ctx context.Context, path string) bool { return false }
	info, err = detector.DetectFilesystem(context.Background(), dir)
	if err != nil {
		t.Fatalf("DetectFilesystem error: %v", err)
	}
	if !info.IsNetworkFS || info.Type != FilesystemNFS || info.SupportsOwnership {
		t.Fatalf("unexpected info: %+v", info)
	}

	// Cover auto-exclude branch (no network check needed).
	detector.filesystemTypeLookup = func(ctx context.Context, mountPoint string) (FilesystemType, string, error) {
		return FilesystemFAT32, "/dev/sda1", nil
	}
	detector.ownershipSupportTest = nil
	info, err = detector.DetectFilesystem(context.Background(), dir)
	if err != nil {
		t.Fatalf("DetectFilesystem error: %v", err)
	}
	if info.Type != FilesystemFAT32 {
		t.Fatalf("Type=%q want %q", info.Type, FilesystemFAT32)
	}
}

func TestFilesystemDetectorDetectFilesystem_PropagatesHookErrors(t *testing.T) {
	detector := NewFilesystemDetector(newTestLogger())
	dir := t.TempDir()

	detector.mountPointLookup = func(path string) (string, error) {
		return "", errors.New("mountpoint boom")
	}
	_, err := detector.DetectFilesystem(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "failed to get mount point") {
		t.Fatalf("err=%v; want mount point error", err)
	}

	detector.mountPointLookup = func(path string) (string, error) { return "/mnt", nil }
	detector.filesystemTypeLookup = func(ctx context.Context, mountPoint string) (FilesystemType, string, error) {
		return FilesystemUnknown, "", errors.New("fstype boom")
	}
	_, err = detector.DetectFilesystem(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "failed to detect filesystem type") {
		t.Fatalf("err=%v; want filesystem type error", err)
	}
}

// heldDirOf holds the directory of path the way the permission pass does.
func heldDirOf(t *testing.T, path string) *os.File {
	t.Helper()
	dir, err := safefs.OpenHeldDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("OpenHeldDir: %v", err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	return dir
}

func TestFilesystemDetectorSetPermissionsAt_SkipsWhenOwnershipUnsupported(t *testing.T) {
	detector := NewFilesystemDetector(newTestLogger())
	info := &FilesystemInfo{Type: FilesystemCIFS, SupportsOwnership: false}

	// Should no-op even if the name doesn't exist.
	missing := filepath.Join(t.TempDir(), "missing")
	if err := detector.SetPermissionsAt(context.Background(), heldDirOf(t, missing), "missing", missing, 0, 0, 0o600, info); err != nil {
		t.Fatalf("SetPermissionsAt error: %v", err)
	}
}

// A name that is not in the folder is reported as missing, silently skipped by the caller.
func TestFilesystemDetectorSetPermissionsAt_MissingNameIsReportedAsMissing(t *testing.T) {
	detector := NewFilesystemDetector(newTestLogger())
	info := &FilesystemInfo{Type: FilesystemExt4, SupportsOwnership: true}

	missing := filepath.Join(t.TempDir(), "missing")
	err := detector.SetPermissionsAt(context.Background(), heldDirOf(t, missing), "missing", missing, 0, 0, 0o600, info)
	if !errors.Is(err, errNameMissing) {
		t.Fatalf("err = %v, want errNameMissing", err)
	}
}

// Both failures travel: a file the caller does not own fails the chown and the chmod, and
// neither is dropped.
func TestFilesystemDetectorSetPermissionsAt_ReturnsBothFailures(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can chown and chmod anything")
	}
	foreign := "/etc/hostname"
	if _, err := os.Stat(foreign); err != nil {
		t.Skipf("no %s: %v", foreign, err)
	}
	detector := NewFilesystemDetector(newTestLogger())
	info := &FilesystemInfo{Type: FilesystemExt4, SupportsOwnership: true}

	err := detector.SetPermissionsAt(context.Background(), heldDirOf(t, foreign), "hostname", foreign, 0, 0, 0o600, info)
	var pe *PermissionsError
	if !errors.As(err, &pe) || pe.Owner == nil || pe.Mode == nil {
		t.Fatalf("error = %#v, want a *PermissionsError carrying the chown and the chmod failures", err)
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("error = %v, want it to unwrap to a permission error", err)
	}
}

// A chown that fails is returned too, not only logged at DEBUG, and the chmod still
// runs after it.
func TestFilesystemDetectorSetPermissionsAt_ReturnsTheChownFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can chown to any owner; the failure needs an unprivileged run")
	}
	detector := NewFilesystemDetector(newTestLogger())
	path := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	info := &FilesystemInfo{Type: FilesystemExt4, SupportsOwnership: true}

	err := detector.SetPermissionsAt(context.Background(), heldDirOf(t, path), "file.txt", path, 0, 0, 0o600, info)
	var pe *PermissionsError
	if !errors.As(err, &pe) || pe.Owner == nil || pe.Mode != nil {
		t.Fatalf("error = %#v, want a *PermissionsError with the chown failure only", err)
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("error = %v, want it to unwrap to the chown's permission error", err)
	}
	st, statErr := os.Stat(path)
	if statErr != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the chmod must still run after a failed chown: mode=%v err=%v", st.Mode().Perm(), statErr)
	}
}

func TestFilesystemDetectorSetPermissionsAt_SucceedsForExistingFile(t *testing.T) {
	detector := NewFilesystemDetector(newTestLogger())
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if err := detector.SetPermissionsAt(context.Background(), heldDirOf(t, path), "file.txt", path, os.Getuid(), os.Getgid(), 0o600, nil); err != nil {
		t.Fatalf("SetPermissionsAt error: %v", err)
	}
}

func TestFilesystemDetectorTestOwnershipSupport_FailsWhenDirNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to non-writable dirs; skip for determinism")
	}
	detector := NewFilesystemDetector(newTestLogger())

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if detector.testOwnershipSupport(context.Background(), dir) {
		t.Fatalf("expected ownership support test to fail when directory is not writable")
	}
}

// A mount point must own the path by PATH BOUNDARY, not by string prefix: with
// mounts "/" and "/mnt/nas", BACKUP_PATH=/mnt/nas2 lives on "/", but a bare
// HasPrefix picked "/mnt/nas" - and a dead /mnt/nas then turned into a critical
// StorageError aborting the backup of a perfectly healthy sibling path.
func TestBestMountPointForRespectsPathBoundaries(t *testing.T) {
	lines := []string{
		"rootfs / ext4 rw 0 0",
		"nas /mnt/nas nfs4 rw 0 0",
	}
	cases := map[string]string{
		"/mnt/nas2":    "/",
		"/mnt/nas":     "/mnt/nas",
		"/mnt/nas/sub": "/mnt/nas",
		"/var/backups": "/",
	}
	for path, want := range cases {
		if got := bestMountPointFor(lines, path); got != want {
			t.Errorf("bestMountPointFor(%q) = %q, want %q", path, got, want)
		}
	}
}

// getFilesystemType answered with the FIRST /proc/mounts entry for the mount
// point. Under a systemd automount the autofs placeholder precedes the real
// filesystem at the same path - both lines below are verbatim from the live PVE
// test node - so the backup path resolved to autofs, parseFilesystemType said
// Unknown, the network write-probe never ran (Unknown is not a network FS) and
// SetPermissions silently skipped chown/chmod 0600 on the stored backups. The
// kernel appends mounts in order (verified live with stacked mounts), so the
// LAST matching entry is the filesystem a path actually resolves to.
func TestLastMountEntryWinsOverAutofsPlaceholder(t *testing.T) {
	lines := []string{
		"systemd-1 /proc/sys/fs/binfmt_misc autofs rw,relatime,fd=37,pgrp=1,timeout=0,minproto=5,maxproto=5,direct,pipe_ino=12636 0 0",
		"binfmt_misc /proc/sys/fs/binfmt_misc binfmt_misc rw,nosuid,nodev,noexec,relatime 0 0",
	}
	fsTypeStr, device, ok := lastMountEntryFor(lines, "/proc/sys/fs/binfmt_misc")
	if !ok || fsTypeStr != "binfmt_misc" || device != "binfmt_misc" {
		t.Fatalf("want the real filesystem behind the autofs placeholder, got type=%q device=%q ok=%v", fsTypeStr, device, ok)
	}

	nas := []string{
		"systemd-1 /mnt/nas autofs rw,relatime,fd=41,pgrp=1,timeout=120,minproto=5,maxproto=5,direct 0 0",
		"nas:/export /mnt/nas nfs4 rw,relatime,vers=4.2 0 0",
	}
	fsTypeStr, device, ok = lastMountEntryFor(nas, "/mnt/nas")
	if !ok || fsTypeStr != "nfs4" || device != "nas:/export" {
		t.Fatalf("the triggered nfs4 mount must win over its autofs trigger, got type=%q device=%q ok=%v", fsTypeStr, device, ok)
	}

	if _, _, ok := lastMountEntryFor(nas, "/mnt/other"); ok {
		t.Fatal("an absent mount point must not match")
	}
}

// The detector's ownership findings are DEBUG: the storage blocks print the
// "  Filesystem:" and "  Permissions:" facts themselves.
func TestFilesystemDetectorOwnershipFindingsAreDebug(t *testing.T) {
	for _, tc := range []struct {
		fsType   FilesystemType
		probeOK  bool
		wantLine string
	}{
		{FilesystemNFS, true, "DEBUG    Ownership probe: filesystem nfs supports Unix ownership\n"},
		{FilesystemNFS4, false, "DEBUG    Ownership probe: filesystem nfs4 does NOT support Unix ownership\n"},
		{FilesystemCIFS, false, "DEBUG    Filesystem cifs is incompatible with Unix ownership - will skip chown/chmod\n"},
	} {
		logger := logging.New(types.LogLevelDebug, false)
		buf := &bytes.Buffer{}
		logger.SetOutput(buf)
		dir := t.TempDir()
		detector := NewFilesystemDetector(logger)
		detector.mountPointLookup = func(string) (string, error) { return dir, nil }
		detector.filesystemTypeLookup = func(context.Context, string) (FilesystemType, string, error) { return tc.fsType, "dev", nil }
		detector.ownershipSupportTest = func(context.Context, string) bool { return tc.probeOK }
		if _, err := detector.DetectFilesystem(context.Background(), dir); err != nil {
			t.Fatalf("DetectFilesystem(%s): %v", tc.fsType, err)
		}
		out := stripTimes(buf.String())
		if !strings.Contains(out, tc.wantLine) || strings.Contains(out, "INFO") {
			t.Fatalf("%s: want %q at DEBUG and no INFO line:\n%s", tc.fsType, tc.wantLine, out)
		}
	}
}
