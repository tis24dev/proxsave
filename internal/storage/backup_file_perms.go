package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
)

// backupSetGlobs are the base-name patterns the local and secondary List glob for:
// an archive or bundle in either naming, plus its sidecars.
var backupSetGlobs = []string{
	"proxmox-backup-*.tar.*", // Legacy Bash naming
	"*-backup-*.tar*",        // Go pipeline naming (bundle and sidecars included)
}

// IsBackupSetFile reports whether name (a base name) is a file of a backup set: an
// archive or bundle, or one of its .sha256/.metadata/.manifest.json sidecars, matched
// with the same patterns List uses. In-flight temp and .partial files are not.
func IsBackupSetFile(name string) bool {
	if isBackupTempArtifact(name) {
		return false
	}
	for _, pattern := range backupSetGlobs {
		if ok, _ := filepath.Match(pattern, name); ok {
			return true
		}
	}
	return false
}

// ResolveBackupOwner returns the uid and gid of BACKUP_USER and BACKUP_GROUP. It is a
// copy of resolveUserGroupIDs in package main, which the permissions pass at startup
// uses; the storage backends need the same answer for the files of the current run.
// A test in package main pins the two to the same results.
func ResolveBackupOwner(userName, groupName string) (int, int, error) {
	u, err := user.Lookup(userName)
	if err != nil {
		return 0, 0, fmt.Errorf("cannot lookup user %s: %w", userName, err)
	}
	g, err := user.LookupGroup(groupName)
	if err != nil {
		return 0, 0, fmt.Errorf("cannot lookup group %s: %w", groupName, err)
	}

	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid uid for user %s: %w", userName, err)
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid gid for group %s: %w", groupName, err)
	}
	return uid, gid, nil
}

// BackupOwnerProbe is the detector option that makes the ownership probe prove the
// owner and mode the backup files of this run get: BACKUP_USER and BACKUP_GROUP with
// backup.SharedArtifactFilePerm when SET_BACKUP_PERMISSIONS=true resolves them (the
// conditions of backupFileOwnership). In every other case the files stay root:root
// backup.ArtifactFilePerm, and that is what the probe proves, whoever runs ProxSave.
func BackupOwnerProbe(cfg *config.Config) DetectorOption {
	rootOnly := WithProbeOwner(0, 0, backup.ArtifactFilePerm)
	if cfg == nil || !cfg.SetBackupPermissions {
		return rootOnly
	}
	backupUser := strings.TrimSpace(cfg.BackupUser)
	backupGroup := strings.TrimSpace(cfg.BackupGroup)
	if backupUser == "" || backupGroup == "" {
		return rootOnly
	}
	uid, gid, err := ResolveBackupOwner(backupUser, backupGroup)
	if err != nil {
		return rootOnly
	}
	return WithProbeOwner(uid, gid, backup.SharedArtifactFilePerm)
}

// backupFileOwnership returns the owner and mode the files of a backup set get on a
// local or secondary destination. Default: root:root and backup.ArtifactFilePerm.
// With SET_BACKUP_PERMISSIONS=true and both BACKUP_USER and BACKUP_GROUP set and
// resolvable: that user and group and backup.SharedArtifactFilePerm. Anything else
// keeps the default; the permissions pass at startup already warns about an empty or
// unresolvable name.
// backupFileOwnershipLabel is what backupFileOwnership applies, as a fact line shows
// it: the mode in octal and the owner and group by name ("0600", "root", "root" by
// default, BACKUP_USER and BACKUP_GROUP when SET_BACKUP_PERMISSIONS resolves them).
func backupFileOwnershipLabel(cfg *config.Config, logger *logging.Logger) (mode, owner, group string) {
	uid, gid, perm := backupFileOwnership(cfg, logger)
	owner, group = "root", "root"
	if (uid != 0 || gid != 0) && cfg != nil {
		owner, group = strings.TrimSpace(cfg.BackupUser), strings.TrimSpace(cfg.BackupGroup)
	}
	return fmt.Sprintf("%04o", perm.Perm()), owner, group
}

func backupFileOwnership(cfg *config.Config, logger *logging.Logger) (int, int, os.FileMode) {
	if cfg == nil || !cfg.SetBackupPermissions {
		return 0, 0, backup.ArtifactFilePerm
	}
	backupUser := strings.TrimSpace(cfg.BackupUser)
	backupGroup := strings.TrimSpace(cfg.BackupGroup)
	if backupUser == "" || backupGroup == "" {
		logger.Debug("Backup files: SET_BACKUP_PERMISSIONS=true but BACKUP_USER/BACKUP_GROUP is empty; keeping root:root %o", backup.ArtifactFilePerm)
		return 0, 0, backup.ArtifactFilePerm
	}
	uid, gid, err := ResolveBackupOwner(backupUser, backupGroup)
	if err != nil {
		logger.Debug("Backup files: %v; keeping root:root %o", err, backup.ArtifactFilePerm)
		return 0, 0, backup.ArtifactFilePerm
	}
	return uid, gid, backup.SharedArtifactFilePerm
}

// backupSetDirHeld is a test hook called once the destination folder is held, before any
// name is opened under it.
var backupSetDirHeld = func() {}

// setBackupSetPermissions gives every file of the backup set backupFile belongs to
// (the bundle, or the archive and its sidecars) that exists next to it the owner and
// mode backupFileOwnership returns. warn reports a file whose owner or mode could not
// be set; the error is the *PermissionsError SetPermissions returned.
func setBackupSetPermissions(ctx context.Context, cfg *config.Config, logger *logging.Logger, d *FilesystemDetector, fsInfo *FilesystemInfo, backupFile string, warn func(path string, err error)) {
	uid, gid, mode := backupFileOwnership(cfg, logger)
	logger.Debug("Backup files: owner %d:%d, mode %o for the files of %s", uid, gid, mode, filepath.Base(backupFile))
	timeout := fsIoTimeout(cfg)
	// The destination may be on a share another host writes: the folder is held with O_PATH
	// and every name is held under it without following a symlink (see SetPermissionsAt).
	dirPath := filepath.Dir(normalizeBundleBasePath(backupFile))
	dir, err := safefs.Run(ctx, "setperm-opendir", dirPath, timeout, func() (*os.File, error) {
		return safefs.OpenHeldDir(dirPath)
	})
	if err != nil {
		logger.Debug("Backup files: cannot open %s to set permissions: %v", dirPath, err)
		return
	}
	backupSetDirHeld()
	abandoned := false
	for _, path := range buildBackupCandidatePaths(backupFile, true) {
		err := d.SetPermissionsAt(ctx, dir, filepath.Base(path), path, uid, gid, mode, fsInfo)
		if safefs.IsAbandoned(err) {
			abandoned = true
		}
		switch {
		case err == nil:
		case errors.Is(err, errNameMissing):
		default:
			warn(path, err)
		}
	}
	// A timed out worker may still openat on the folder: keep it open then; the finalizer
	// closes it once that worker is done.
	if !abandoned {
		_ = dir.Close()
	}
}

// logPermissionsFailure prints the facts for one file whose owner or mode could not be
// set, one line per failed operation in the order they run: "  Owner failed: <file>:
// <cause>" for the chown, "  Permissions failed: <file>: <cause>" for the chmod.
func logPermissionsFailure(logger *logging.Logger, path string, err error) {
	name := filepath.Base(path)
	var pe *PermissionsError
	if !errors.As(err, &pe) || pe == nil {
		logger.Info("  Permissions failed: %s: %s", name, safefs.SystemErrorText(err))
		return
	}
	if pe.Owner != nil {
		logger.Info("  Owner failed: %s: %s", name, safefs.SystemErrorText(pe.Owner))
	}
	if pe.Mode != nil {
		logger.Info("  Permissions failed: %s: %s", name, safefs.SystemErrorText(pe.Mode))
	}
}
