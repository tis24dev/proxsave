package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/logging"
)

type archiveDecryptFunc func(ctx context.Context, encryptedPath, outputPath, displayName string) error

func createUniquePreparedArchivePath(workDir, baseName string) (string, error) {
	pattern := strings.TrimSpace(baseName)
	pattern = cmp.Or(pattern, "archive")
	tempFile, err := restoreFS.CreateTemp(workDir, pattern+".decrypted-*")
	if err != nil {
		return "", fmt.Errorf("create archive output path: %w", err)
	}
	path := tempFile.Name()
	if err := tempFile.Close(); err != nil {
		return "", fmt.Errorf("close archive output path: %w", err)
	}
	return path, nil
}

func resolvePreparedArchivePath(workDir, stagedArchivePath, currentEncryption string) (string, error) {
	archiveBase := filepath.Base(stagedArchivePath)
	if archiveBase == "." || archiveBase == string(filepath.Separator) || strings.TrimSpace(archiveBase) == "" {
		return "", fmt.Errorf("invalid staged archive path %s", stagedArchivePath)
	}

	if currentEncryption == "age" {
		if !strings.HasSuffix(archiveBase, ".age") {
			return "", fmt.Errorf("encrypted archive %s is missing .age suffix", stagedArchivePath)
		}

		plainArchiveName := strings.TrimSuffix(archiveBase, ".age")
		if strings.TrimSpace(plainArchiveName) == "" {
			return createUniquePreparedArchivePath(workDir, archiveBase)
		}

		plainArchivePath := filepath.Join(workDir, plainArchiveName)
		if plainArchivePath == stagedArchivePath {
			return createUniquePreparedArchivePath(workDir, plainArchiveName)
		}
		return plainArchivePath, nil
	}

	if strings.HasSuffix(archiveBase, ".age") {
		mode := currentEncryption
		mode = cmp.Or(mode, "plain")
		return "", fmt.Errorf("archive %s has .age suffix but encryption mode is %s", stagedArchivePath, mode)
	}

	return filepath.Join(workDir, archiveBase), nil
}

func preparePlainBundleCommon(ctx context.Context, cand *backupCandidate, version string, logger *logging.Logger, decryptArchive archiveDecryptFunc, timeout time.Duration) (bundle *preparedBundle, err error) {
	if cand == nil || cand.Manifest == nil {
		return nil, fmt.Errorf("invalid backup candidate")
	}
	if logger == nil {
		logger = logging.GetDefaultLogger()
	}

	var rcloneCleanup func()
	if cand.IsRclone && cand.Source == sourceBundle {
		logger.Debug("Detected rclone backup, downloading...")
		localPath, cleanup, err := downloadRcloneBackup(ctx, cand.BundlePath, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to download rclone backup: %w", err)
		}
		rcloneCleanup = cleanup
		cand.BundlePath = localPath
	}

	tempRoot := workspaceRoot
	if err := ensureSecureTempRoot(restoreFS, tempRoot); err != nil {
		if rcloneCleanup != nil {
			rcloneCleanup()
		}
		return nil, fmt.Errorf("create temp root: %w", err)
	}

	workDir, err := restoreFS.MkdirTemp(tempRoot, "proxmox-decrypt-*")
	if err != nil {
		if rcloneCleanup != nil {
			rcloneCleanup()
		}
		return nil, fmt.Errorf("create temp dir: %w", err)
	}

	cleanup := func() {
		_ = restoreFS.RemoveAll(workDir)
		if rcloneCleanup != nil {
			rcloneCleanup()
		}
	}

	var staged stagedFiles
	switch cand.Source {
	case sourceBundle:
		logger.Info("Extracting bundle %s", filepath.Base(cand.BundlePath))
		staged, err = extractBundleToWorkdirWithinTimeout(cand.BundlePath, workDir, logger, timeout)
	case sourceRaw:
		logger.Info("Staging raw artifacts for %s", filepath.Base(cand.RawArchivePath))
		staged, err = copyRawArtifactsToWorkdirWithLogger(ctx, cand, workDir, logger, timeout)
	default:
		err = fmt.Errorf("unsupported candidate source")
	}
	if err != nil {
		cleanup()
		return nil, err
	}

	sourceChecksum, err := verifyStagedArchiveIntegrity(ctx, logger, staged, cand, timeout)
	if err != nil {
		cleanup()
		return nil, err
	}

	manifestCopy := *cand.Manifest
	currentEncryption := strings.ToLower(strings.TrimSpace(manifestCopy.EncryptionMode))
	logger.Info("Preparing archive %s for decryption (mode: %s)", manifestCopy.ArchivePath, statusFromManifest(&manifestCopy))

	plainArchivePath, err := resolvePreparedArchivePath(workDir, staged.ArchivePath, currentEncryption)
	if err != nil {
		cleanup()
		return nil, err
	}

	if currentEncryption == "age" {
		if decryptArchive == nil {
			cleanup()
			return nil, fmt.Errorf("decrypt function not available")
		}
		displayName := cand.DisplayBase
		if strings.TrimSpace(displayName) == "" {
			displayName = filepath.Base(manifestCopy.ArchivePath)
		}
		if err := decryptArchive(ctx, staged.ArchivePath, plainArchivePath, displayName); err != nil {
			cleanup()
			return nil, err
		}
	} else if staged.ArchivePath != plainArchivePath {
		if err := copyFile(restoreFS, staged.ArchivePath, plainArchivePath); err != nil {
			cleanup()
			return nil, fmt.Errorf("copy archive: %w", err)
		}
	}

	archiveInfo, err := restoreFS.Stat(plainArchivePath)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("stat decrypted archive: %w", err)
	}

	plainChecksum, err := backup.GenerateChecksumBounded(ctx, logger, plainArchivePath, timeout)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("generate checksum: %w", err)
	}

	manifestCopy.ArchivePath = plainArchivePath
	manifestCopy.ArchiveSize = archiveInfo.Size()
	manifestCopy.SHA256 = plainChecksum
	manifestCopy.EncryptionMode = "none"
	if version != "" {
		manifestCopy.ScriptVersion = version
	}

	return &preparedBundle{
		ArchivePath:    plainArchivePath,
		Manifest:       manifestCopy,
		Checksum:       plainChecksum,
		SourceChecksum: sourceChecksum,
		cleanup:        cleanup,
	}, nil
}
