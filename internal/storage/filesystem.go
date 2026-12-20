package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/pkg/utils"
)

// FilesystemDetector provides methods to detect and validate filesystem types
type FilesystemDetector struct {
	logger *logging.Logger

	// ioTimeout bounds each raw filesystem syscall the detector performs (the
	// initial existence stat, the statfs on the mount point, and the ownership
	// probe). Zero means unbounded (legacy behaviour); callers that may
	// touch dead/stale network mounts should opt in via WithIOTimeout.
	ioTimeout time.Duration

	// dryRun, when true, suppresses the ownership write-probe (testOwnershipSupport
	// creates/chowns/chmods a temp file). A dry run must not mutate the filesystem,
	// so detection falls back to the type-based default.
	dryRun bool

	// probeUID/probeGID are the owner the ownership probe chowns its file to, when
	// probeOwnerSet: the owner the run gives the backup files (BackupOwnerProbe).
	// Unset, the probe chowns to the user running ProxSave. probeMode is the mode it
	// chmods the file to and reads back: the mode the backup files get, 0600
	// (backup.ArtifactFilePerm) unless WithProbeOwner sets another.
	probeOwnerSet      bool
	probeUID, probeGID int
	probeMode          os.FileMode

	// Test hooks (nil in production).
	mountPointLookup     func(path string) (string, error)
	filesystemTypeLookup func(ctx context.Context, mountPoint string) (FilesystemType, string, error)
	ownershipSupportTest func(ctx context.Context, path string) bool
}

// DetectorOption configures a FilesystemDetector at construction time.
type DetectorOption func(*FilesystemDetector)

// WithIOTimeout bounds every blocking filesystem syscall the detector performs
// with the supplied per-operation timeout. A non-positive value keeps the legacy
// unbounded behaviour. Use it on user-configured storage paths that may be
// dead/stale network mounts, where a raw syscall would otherwise block forever
// in uninterruptible (D) state.
func WithIOTimeout(timeout time.Duration) DetectorOption {
	return func(d *FilesystemDetector) {
		if timeout < 0 {
			timeout = 0
		}
		d.ioTimeout = timeout
	}
}

// WithDryRun suppresses the detector's ownership write-probe so a dry run performs
// no filesystem mutations; SupportsOwnership then falls back to the filesystem
// type's default.
func WithDryRun(dryRun bool) DetectorOption {
	return func(d *FilesystemDetector) {
		d.dryRun = dryRun
	}
}

// WithProbeOwner makes the ownership probe chown its file to uid:gid and chmod it to
// mode, and read both back, instead of the user running ProxSave and 0600. A chown to
// oneself is a no-op most filesystems accept, and a mount can force one mode on every
// file; the owner and mode the backup files get are the ones to prove.
func WithProbeOwner(uid, gid int, mode os.FileMode) DetectorOption {
	return func(d *FilesystemDetector) {
		d.probeOwnerSet = true
		d.probeUID, d.probeGID = uid, gid
		d.probeMode = mode.Perm()
	}
}

// NewFilesystemDetector creates a new filesystem detector. With no options the
// detector is unbounded (legacy behaviour); pass WithIOTimeout to bound syscalls.
func NewFilesystemDetector(logger *logging.Logger, opts ...DetectorOption) *FilesystemDetector {
	d := &FilesystemDetector{
		logger:    logger,
		probeMode: backup.ArtifactFilePerm,
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// DetectFilesystem detects the filesystem type for a given path
// This function logs the detected filesystem type in real-time
func (d *FilesystemDetector) DetectFilesystem(ctx context.Context, path string) (*FilesystemInfo, error) {
	// Ensure path exists. Bounded so a dead/stale mount does not wedge here.
	pathInfo, err := safefs.Stat(ctx, path, d.ioTimeout)
	if err != nil {
		return nil, fmt.Errorf("path does not exist: %s: %w", path, err)
	}

	// Get mount point for this path
	var mountPoint, linkTarget string
	if d.mountPointLookup != nil {
		mountPoint, err = d.mountPointLookup(path)
	} else {
		mountPoint, linkTarget, err = d.getMountPoint(ctx, path, pathInfo)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get mount point for %s: %w", path, err)
	}

	// Get filesystem type using df command
	var fsType FilesystemType
	var device string
	if d.filesystemTypeLookup != nil {
		fsType, device, err = d.filesystemTypeLookup(ctx, mountPoint)
	} else {
		fsType, device, err = d.getFilesystemType(ctx, mountPoint)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to detect filesystem type for %s: %w", path, err)
	}

	info := &FilesystemInfo{
		Path:              path,
		Type:              fsType,
		SupportsOwnership: fsType.SupportsUnixOwnership(),
		IsNetworkFS:       fsType.IsNetworkFilesystem(),
		MountPoint:        mountPoint,
		Device:            device,
		LinkTarget:        linkTarget,
	}

	// Log the detected filesystem in real-time (live output)
	d.logFilesystemInfo(info)

	// Network filesystems and FUSE take ownership or not depending on the server or
	// the daemon, so a write-probe decides. The probe writes a temp file, so it is
	// skipped in dry-run (which must not mutate the filesystem); SupportsOwnership
	// keeps the type-based default.
	if fsType.NeedsOwnershipProbe() {
		if d.dryRun {
			d.logger.Debug("DRY RUN: skipping ownership write-probe for %s (%s); assuming type default (%v)", path, fsType, info.SupportsOwnership)
		} else {
			testFn := d.testOwnershipSupport
			if d.ownershipSupportTest != nil {
				testFn = d.ownershipSupportTest
			}
			supportsOwnership := testFn(ctx, path)
			info.SupportsOwnership = supportsOwnership
			if supportsOwnership {
				d.logger.Debug("Ownership probe: filesystem %s supports Unix ownership", fsType)
			} else {
				d.logger.Debug("Ownership probe: filesystem %s does NOT support Unix ownership", fsType)
			}
		}
	}

	// Auto-exclude incompatible filesystems
	if fsType.ShouldAutoExclude() {
		d.logger.Debug("Filesystem %s is incompatible with Unix ownership - will skip chown/chmod", fsType)
	}

	return info, nil
}

// logFilesystemInfo logs filesystem information in real-time next to the path
func (d *FilesystemDetector) logFilesystemInfo(info *FilesystemInfo) {
	ownership := "no ownership"
	if info.SupportsOwnership {
		ownership = "supports ownership"
	}

	network := ""
	if info.IsNetworkFS {
		network = " [network]"
	}

	link := ""
	if info.LinkTarget != "" {
		link = " [link to: " + info.LinkTarget + "]"
	}

	// Log in format: "Path: /path/to/backup -> Filesystem: ext4 (supports ownership)" (debug-level, detailed summary printed elsewhere)
	d.logger.Debug("Path: %s -> Filesystem: %s (%s)%s [mount: %s]%s",
		info.Path,
		info.Type,
		ownership,
		network,
		info.MountPoint,
		link,
	)
}

// getMountPoint finds the mount point that holds path, and where path resolves when a
// symlink is on the way ("" when none is). The mount is found by device: the st_dev of
// path (the stat follows links) against /proc/self/mountinfo. Matching the path string
// against /proc/mounts gave a BACKUP_PATH that is a link into an NFS share the type of
// the filesystem holding the link: ext4 with ownership, so the security check tried to
// chown the root_squash share and the run stopped with exit 14. A device no mountinfo
// entry carries (btrfs subvolumes report their own) falls back to the deepest mount
// whose path holds the resolved path.
func (d *FilesystemDetector) getMountPoint(ctx context.Context, path string, pathInfo os.FileInfo) (mountPoint, linkTarget string, err error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	resolved, rerr := safefs.Run(ctx, "resolve symlinks", absPath, d.ioTimeout, func() (string, error) {
		return filepath.EvalSymlinks(absPath)
	})
	if rerr != nil {
		d.logger.Debug("Filesystem detection: cannot resolve %s: %v; matching it as written", absPath, rerr)
		resolved = absPath
	}
	if resolved != absPath {
		linkTarget = resolved
	}

	if st, ok := pathInfo.Sys().(*syscall.Stat_t); ok {
		if data, merr := os.ReadFile("/proc/self/mountinfo"); merr == nil {
			devID := deviceID(uint64(st.Dev))
			if mp, found := mountPointForDevice(strings.Split(string(data), "\n"), devID, resolved); found {
				d.logger.Debug("Filesystem detection: %s is on device %s, mounted at %s", path, devID, mp)
				return mp, linkTarget, nil
			}
			d.logger.Debug("Filesystem detection: no mountinfo entry for device %s of %s; matching %s by path", devID, path, resolved)
		} else {
			d.logger.Debug("Filesystem detection: cannot read /proc/self/mountinfo: %v; matching %s by path", merr, resolved)
		}
	}

	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return "", "", err
	}
	return bestMountPointFor(strings.Split(string(data), "\n"), resolved), linkTarget, nil
}

// deviceID renders a device number as mountinfo's "major:minor", with glibc's
// major()/minor() split of the Linux dev_t.
func deviceID(dev uint64) string {
	major := (dev>>8)&0xfff | (dev>>32)&^uint64(0xfff)
	minor := dev&0xff | (dev>>12)&^uint64(0xff)
	return fmt.Sprintf("%d:%d", major, minor)
}

// mountPointForDevice picks, among the /proc/self/mountinfo lines of device devID, the
// deepest mount point that holds resolved; when none does (a bind mount reached through
// another path), the last entry of the device. found is false when no line has devID.
func mountPointForDevice(lines []string, devID, resolved string) (mountPoint string, found bool) {
	best, last := "", ""
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[2] != devID {
			continue
		}
		mp := unescapeOctal(fields[4])
		last = mp
		if (mp == "/" || resolved == mp || strings.HasPrefix(resolved, mp+"/")) && len(mp) > len(best) {
			best = mp
		}
	}
	if best != "" {
		return best, true
	}
	return last, last != ""
}

// bestMountPointFor picks the deepest mount point owning absPath from /proc/mounts
// lines, defaulting to "/".
func bestMountPointFor(lines []string, absPath string) string {
	bestMatch := "/"
	bestMatchLen := 0

	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}

		mountPoint := fields[1]
		// Unescape octal sequences like \040 (space)
		mountPoint = unescapeOctal(mountPoint)

		// Under this mount point by PATH BOUNDARY: a bare prefix check let a
		// sibling mount whose path is a string prefix win (/mnt/nas vs /mnt/nas2),
		// and a dead sibling then aborted the backup of a healthy path.
		if mountPoint == "/" || absPath == mountPoint || strings.HasPrefix(absPath, mountPoint+"/") {
			if len(mountPoint) > bestMatchLen {
				bestMatch = mountPoint
				bestMatchLen = len(mountPoint)
			}
		}
	}

	return bestMatch
}

// getFilesystemType gets the filesystem type for a mount point using df
func (d *FilesystemDetector) getFilesystemType(ctx context.Context, mountPoint string) (FilesystemType, string, error) {
	// Use statfs to confirm the mount point is reachable. Bounded so a dead/stale
	// mount does not wedge here in an uninterruptible syscall.
	if _, err := safefs.Statfs(ctx, mountPoint, d.ioTimeout); err != nil {
		return FilesystemUnknown, "", err
	}

	// Read /proc/mounts to get the actual filesystem type string
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return FilesystemUnknown, "", err
	}

	if fsTypeStr, device, ok := lastMountEntryFor(strings.Split(string(data), "\n"), mountPoint); ok {
		return parseFilesystemType(fsTypeStr), device, nil
	}

	return FilesystemUnknown, "", fmt.Errorf("filesystem type not found in /proc/mounts")
}

// lastMountEntryFor returns the type and device of the LAST /proc/mounts entry for
// mountPoint. The kernel appends mounts in order, so with stacked entries the last
// one is the filesystem a path actually resolves to - under a systemd automount the
// autofs placeholder comes first and the triggered real filesystem after it, and
// answering with the first entry made the backup path look like an Unknown autofs:
// no network ownership probe, chown/chmod on stored backups silently skipped.
func lastMountEntryFor(lines []string, mountPoint string) (fsTypeStr, device string, ok bool) {
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if unescapeOctal(fields[1]) == mountPoint {
			fsTypeStr, device, ok = fields[2], fields[0], true
		}
	}
	return fsTypeStr, device, ok
}

// testOwnershipSupport tests if a filesystem actually supports Unix ownership.
// This is necessary for network filesystems (NFS/CIFS/Ceph) and FUSE, which may or
// may not support it. The probe file is chowned to the owner the backup files get
// (WithProbeOwner, else the running user), chmodded 0600, and both are read back.
func (d *FilesystemDetector) testOwnershipSupport(ctx context.Context, path string) bool {
	// The probe creates a temp file and exercises chown/chmod/stat on it. On a
	// dead/stale network mount any of these can block in an uninterruptible
	// syscall, so the whole sequence is bounded as a single unit; on timeout the
	// worker goroutine is abandoned and we conservatively report "no ownership".
	ok, err := safefs.Run(ctx, "ownership-probe", path, d.ioTimeout, func() (bool, error) {
		// Confine every probe op to `path` via os.Root: the create-by-name carries
		// no tainted absolute path, so this is structurally free of gosec G304 (file
		// inclusion via a variable) without a #nosec, and the probe file can never
		// escape the directory under test.
		root, rerr := os.OpenRoot(path)
		if rerr != nil {
			d.logger.Debug("Cannot open root for ownership check: %v", rerr)
			return false, nil
		}
		defer func() { _ = root.Close() }()

		name := ".ownership_test_" + utils.GenerateRandomString(8)

		// Create the test file
		f, cerr := root.Create(name)
		if cerr != nil {
			d.logger.Debug("Cannot create test file for ownership check: %v", cerr)
			return false, nil
		}
		defer func() { _ = root.Remove(name) }()

		if cerr := f.Close(); cerr != nil {
			d.logger.Debug("Cannot close test file for ownership check: %v", cerr)
			return false, nil
		}

		uid, gid := os.Getuid(), os.Getgid()
		if d.probeOwnerSet {
			uid, gid = d.probeUID, d.probeGID
		}
		mode := d.probeMode
		d.logger.Debug("Ownership probe on %s: chown %d:%d, chmod %04o", path, uid, gid, mode)

		if cerr := root.Chown(name, uid, gid); cerr != nil {
			d.logger.Debug("Chown test failed: %v", cerr)
			return false, nil
		}

		// Try to change permissions
		if cerr := root.Chmod(name, mode); cerr != nil {
			d.logger.Debug("Chmod test failed: %v", cerr)
			return false, nil
		}

		// Verify the changes took effect
		stat, serr := root.Stat(name)
		if serr != nil {
			return false, nil
		}

		ok, why := probeTookEffect(stat, uid, gid, mode)
		if !ok {
			d.logger.Debug("Ownership probe on %s: %s", path, why)
		}
		return ok, nil
	})
	if err != nil {
		d.logger.Debug("Ownership probe on %s did not complete: %v", path, err)
		return false
	}
	return ok
}

// probeTookEffect reports whether the probe file reads back with the owner it was
// chowned to and the mode it was chmodded to, and what differs when it does not. A
// filesystem that accepts chown or chmod and ignores it (the call succeeds, nothing
// changes), or a mount that forces another mode, fails.
func probeTookEffect(stat os.FileInfo, uid, gid int, mode os.FileMode) (bool, string) {
	if perm := stat.Mode().Perm(); perm != mode.Perm() {
		return false, fmt.Sprintf("mode not applied: expected %04o, got %04o", mode.Perm(), perm)
	}
	st, ok := stat.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return false, "owner cannot be read back"
	}
	if int64(st.Uid) != int64(uid) || int64(st.Gid) != int64(gid) {
		return false, fmt.Sprintf("owner not applied: expected %d:%d, got %d:%d", uid, gid, st.Uid, st.Gid)
	}
	return true, ""
}

// parseFilesystemType converts a filesystem type string to FilesystemType
func parseFilesystemType(fsTypeStr string) FilesystemType {
	fsTypeStr = strings.ToLower(fsTypeStr)
	// CephFS had no case: the kernel client ("ceph") fell to unknown and ceph-fuse to
	// the FUSE rule, both "no ownership", so backup permissions were never applied on a
	// common PVE destination that takes POSIX ownership.
	switch fsTypeStr {
	case "ceph", "fuse.ceph-fuse", "fuse.ceph":
		return FilesystemCeph
	}
	if strings.HasPrefix(fsTypeStr, "fuse.") {
		return FilesystemFUSE
	}

	switch fsTypeStr {
	case "ext4":
		return FilesystemExt4
	case "ext3":
		return FilesystemExt3
	case "ext2":
		return FilesystemExt2
	case "xfs":
		return FilesystemXFS
	case "btrfs":
		return FilesystemBtrfs
	case "zfs":
		return FilesystemZFS
	case "jfs":
		return FilesystemJFS
	case "reiserfs":
		return FilesystemReiserFS
	case "overlay":
		return FilesystemOverlay
	case "tmpfs":
		return FilesystemTmpfs
	case "vfat", "fat32":
		return FilesystemFAT32
	case "fat", "fat16":
		return FilesystemFAT
	case "msdos":
		return FilesystemMSDOS
	case "exfat":
		return FilesystemExFAT
	case "ntfs", "ntfs-3g":
		return FilesystemNTFS
	case "fuse":
		return FilesystemFUSE
	case "nfs":
		return FilesystemNFS
	case "nfs4":
		return FilesystemNFS4
	case "cifs", "smb", "smbfs", "smb2", "smb3":
		return FilesystemCIFS
	default:
		return FilesystemUnknown
	}
}

// unescapeOctal unescapes octal sequences in mount point strings
// /proc/mounts represents spaces as \040, etc.
func unescapeOctal(s string) string {
	var result strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '\\' && i+3 < len(s) {
			// Try to parse octal sequence (exactly 3 octal digits)
			octal := s[i+1 : i+4]
			valid := true
			for j := range 3 {
				if octal[j] < '0' || octal[j] > '7' {
					valid = false
					break
				}
			}
			if valid {
				val, err := strconv.ParseUint(octal, 8, 8)
				if err == nil {
					result.WriteByte(byte(val))
					i += 4
					continue
				}
			}
		}
		result.WriteByte(s[i])
		i++
	}
	return result.String()
}

// PermissionsError is what SetPermissions could not apply to one file: the owner
// (chown), the mode (chmod), or both. A nil field is an operation that succeeded. The
// storage blocks print one fact per failed operation, in the order they run
// ("  Owner failed: ...", then "  Permissions failed: ...").
type PermissionsError struct {
	Owner error
	Mode  error
}

func (e *PermissionsError) Error() string {
	var parts []string
	for _, err := range []error{e.Owner, e.Mode} {
		if err != nil {
			parts = append(parts, err.Error())
		}
	}
	return strings.Join(parts, "; ")
}

func (e *PermissionsError) Unwrap() []error {
	var errs []error
	for _, err := range []error{e.Owner, e.Mode} {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// SetPermissions sets file permissions and ownership, respecting filesystem
// capabilities. A failed chown no longer stops the chmod, and neither is dropped: the
// result is a *PermissionsError carrying each operation that failed, nil when both
// succeeded.
func (d *FilesystemDetector) SetPermissions(ctx context.Context, path string, uid, gid int, mode os.FileMode, fsInfo *FilesystemInfo) error {
	// If filesystem doesn't support ownership, skip
	if fsInfo != nil && !fsInfo.SupportsOwnership {
		d.logger.Debug("Skipping chown/chmod for %s (filesystem %s doesn't support ownership)", path, fsInfo.Type)
		return nil
	}

	var failed PermissionsError

	// Try to set ownership (bounded against a dead/stale mount).
	if _, err := safefs.Run(ctx, "setperm-chown", path, d.ioTimeout, func() (struct{}, error) {
		return struct{}{}, os.Chown(path, uid, gid)
	}); err != nil {
		d.logger.Debug("Failed to set ownership for %s (filesystem %s): %v", path, fsTypeLabel(fsInfo), err)
		// Continue with chmod: the mode is worth setting even when the owner is not.
		failed.Owner = err
	}

	// Try to set permissions (bounded against a dead/stale mount).
	if err := safefs.Chmod(ctx, path, mode, d.ioTimeout); err != nil {
		d.logger.Debug("Failed to set permissions for %s (filesystem %s): %v", path, fsTypeLabel(fsInfo), err)
		failed.Mode = err
	}

	if failed.Owner == nil && failed.Mode == nil {
		return nil
	}
	return &failed
}

// errNameMissing is what SetPermissionsAt returns for a name that is not in the folder, or
// that could not be read (already said in DEBUG): the caller leaves it alone without a
// word, as a candidate of the backup set that was never written.
var errNameMissing = errors.New("name not in the folder")

// heldChown is the chown of a held file; a seam so a test can make it hang like a dead mount.
var heldChown = safefs.ChownHeld

// SetPermissionsAt is SetPermissions for a name inside dir, a folder the caller holds open
// with O_PATH, on a destination another host may write to: the name is held with O_PATH and
// O_NOFOLLOW under dir, must be a regular file, and the owner and the mode are set on that
// inode through /proc/self/fd. No read permission is needed on the folder or on the file,
// as the stat of the old pass needed none, and a symlink planted at the name is never
// followed. A name that is not a regular file comes back as a *PermissionsError whose Mode
// is safefs.ErrNotRegular (one fact line, nothing changed); a name that is not in the
// folder, or cannot be reached, as errNameMissing. A failed chown does not stop the chmod,
// and both are reported, as in SetPermissions. path only names the file in errors and in
// DEBUG lines.
func (d *FilesystemDetector) SetPermissionsAt(ctx context.Context, dir *os.File, name, path string, uid, gid int, mode os.FileMode, fsInfo *FilesystemInfo) error {
	if fsInfo != nil && !fsInfo.SupportsOwnership {
		d.logger.Debug("Skipping chown/chmod for %s (filesystem %s doesn't support ownership)", path, fsInfo.Type)
		return nil
	}

	f, err := safefs.Run(ctx, "setperm-open", path, d.ioTimeout, func() (*os.File, error) {
		return safefs.OpenHeldRegular(dir, name, path)
	})
	switch {
	case errors.Is(err, os.ErrNotExist):
		return errNameMissing
	case errors.Is(err, safefs.ErrNotRegular):
		d.logger.Debug("Not setting the permissions of %s: %v", path, err)
		return &PermissionsError{Mode: err}
	case err != nil:
		// As the stat before it did: a name that cannot be reached is skipped, in DEBUG.
		d.logger.Debug("Backup files: skipping %s: %v", filepath.Base(path), err)
		if safefs.IsAbandoned(err) {
			// Still skipped, but the caller must know a worker may use dir later.
			return fmt.Errorf("%w: %w", errNameMissing, err)
		}
		return errNameMissing
	}

	var failed PermissionsError
	_, chownErr := safefs.Run(ctx, "setperm-chown", path, d.ioTimeout, func() (struct{}, error) {
		return struct{}{}, heldChown(f, path, uid, gid)
	})
	if chownErr != nil {
		d.logger.Debug("Failed to set ownership for %s (filesystem %s): %v", path, fsTypeLabel(fsInfo), chownErr)
		// Continue with chmod: the mode is worth setting even when the owner is not.
		failed.Owner = chownErr
	}
	_, chmodErr := safefs.Run(ctx, "setperm-chmod", path, d.ioTimeout, func() (struct{}, error) {
		return struct{}{}, safefs.ChmodHeld(f, path, mode)
	})
	if chmodErr != nil {
		d.logger.Debug("Failed to set permissions for %s (filesystem %s): %v", path, fsTypeLabel(fsInfo), chmodErr)
		failed.Mode = chmodErr
	}
	// A worker that was abandoned may still run against /proc/self/fd/<n>: closing now
	// would free that number for another open. Its closure keeps f reachable instead, and
	// the finalizer closes it after the worker is done.
	if !safefs.IsAbandoned(chownErr) && !safefs.IsAbandoned(chmodErr) {
		_, _ = safefs.Run(ctx, "setperm-close", path, d.ioTimeout, func() (struct{}, error) {
			return struct{}{}, f.Close()
		})
	}
	if failed.Owner == nil && failed.Mode == nil {
		return nil
	}
	return &failed
}

// fsTypeLabel is the filesystem type a DEBUG line names, "unknown" without a detection.
func fsTypeLabel(fsInfo *FilesystemInfo) string {
	if fsInfo == nil || fsInfo.Type == "" {
		return "unknown"
	}
	return string(fsInfo.Type)
}
