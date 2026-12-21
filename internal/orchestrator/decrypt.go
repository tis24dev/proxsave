package orchestrator

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/input"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safeexec"
	"github.com/tis24dev/proxsave/internal/safefs"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

var ErrDecryptAborted = errors.New("decrypt workflow aborted by user")

// ErrDecryptNoBackups is the graceful empty-state: every backup source was
// exhausted (already shown to the user as a "Status:" screen). Callers treat it
// like an abort - a clean exit, NOT a logged ERROR.
var ErrDecryptNoBackups = errors.New("no usable backup sources available")
var titleCaser = cases.Title(language.English)

type decryptSourceType int

const (
	sourceBundle decryptSourceType = iota
	sourceRaw
)

type backupCandidate struct {
	Manifest        *backup.Manifest
	Source          decryptSourceType
	BundlePath      string
	RawArchivePath  string
	RawMetadataPath string
	RawChecksumPath string
	Integrity       *stagedIntegrityExpectation
	DisplayBase     string
	IsRclone        bool
}

type stagedFiles struct {
	ArchivePath  string
	MetadataPath string
	ChecksumPath string
}

type preparedBundle struct {
	ArchivePath    string
	Manifest       backup.Manifest
	Checksum       string
	SourceChecksum string
	cleanup        func()
}

func (p *preparedBundle) Cleanup() {
	if p == nil || p.cleanup == nil {
		return
	}
	p.cleanup()
}

// RunDecryptWorkflowWithDeps executes the decrypt workflow using injected dependencies.
func RunDecryptWorkflowWithDeps(ctx context.Context, deps *Deps, version string) (err error) {
	if deps == nil || deps.Config == nil {
		return fmt.Errorf("configuration not available")
	}
	cfg := deps.Config
	logger := deps.Logger
	if logger == nil {
		logger = logging.GetDefaultLogger()
	}
	done := logging.DebugStart(logger, "decrypt workflow", "version=%s", version)
	defer func() { done(err) }()

	ui := newCLIWorkflowUI(bufio.NewReader(os.Stdin), logger)
	// The CLI already surfaces the bundle path through the logger lines
	// printed during the run; the returned path is for full-screen UIs.
	_, err = runDecryptWorkflowWithUI(ctx, cfg, logger, version, ui)
	return err
}

// RunDecryptWorkflow is the legacy entrypoint that builds default deps.
func RunDecryptWorkflow(ctx context.Context, cfg *config.Config, logger *logging.Logger, version string) error {
	if cfg == nil {
		return fmt.Errorf("configuration not available")
	}
	if logger == nil {
		logger = logging.GetDefaultLogger()
	}
	deps := defaultDeps(logger, cfg.DryRun)
	deps.Config = cfg
	return RunDecryptWorkflowWithDeps(ctx, &deps, version)
}

func promptPathSelection(ctx context.Context, reader *bufio.Reader, options []decryptPathOption) (decryptPathOption, error) {
	for {
		fmt.Println("\nSelect the backup source:")
		for idx, option := range options {
			fmt.Printf("  [%d] %s (%s)\n", idx+1, option.Label, option.Path)
		}
		fmt.Println("  [0] Exit")

		fmt.Print("Choice: ")
		choiceLine, err := input.ReadLineWithIdle(ctx, reader, cliIdleTimeout)
		if err != nil {
			return decryptPathOption{}, err
		}
		trimmed := strings.TrimSpace(choiceLine)
		if trimmed == "0" {
			return decryptPathOption{}, ErrDecryptAborted
		}
		if trimmed == "" {
			continue
		}
		idx, err := parseMenuIndex(trimmed, len(options))
		if err != nil {
			fmt.Println(err)
			continue
		}
		return options[idx], nil
	}
}

// errBundleEntryNotPlain is the cause of a bundle entry that is not a plain regular file.
// A bundle holds three of those, written by ProxSave; a sparse entry (GNU or PAX) or a
// link, device or FIFO is something else, and a sparse one reports a size that no bytes
// of the bundle back.
var errBundleEntryNotPlain = errors.New("not a plain regular file")

// checkBundleEntry refuses a bundle entry that is not a plain regular file.
func checkBundleEntry(hdr *tar.Header) error {
	if hdr.Typeflag != tar.TypeReg {
		return fmt.Errorf("bundle entry %q: %w", hdr.Name, errBundleEntryNotPlain)
	}
	for key := range hdr.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return fmt.Errorf("bundle entry %q: %w", hdr.Name, errBundleEntryNotPlain)
		}
	}
	return nil
}

// isBundleManifestName reports whether a bundle entry is the manifest.
func isBundleManifestName(name string) bool {
	return strings.HasSuffix(name, ".metadata") || strings.HasSuffix(name, ".manifest.json")
}

// readBundleManifestEntry reads the manifest entry of a bundle: its declared size is
// refused above the cap before anything is read, and the read itself stops at the cap.
func readBundleManifestEntry(tr *tar.Reader, hdr *tar.Header) ([]byte, error) {
	if hdr.Size > backup.MaxManifestBytes {
		return nil, fmt.Errorf("manifest entry %q: %w (%d bytes)", hdr.Name, safefs.ErrTooLarge, backup.MaxManifestBytes)
	}
	return safefs.ReadAllCapped(tr, backup.MaxManifestBytes)
}

// openRestoreRegular opens a file of a backup folder (a share another host can write to)
// for reading: regular files only, never followed, never a blocking open, and bounded by
// timeout (FS_IO_TIMEOUT; 0 is unbounded).
func openRestoreRegular(path string, timeout time.Duration) (*os.File, error) {
	open := restoreFS.OpenFile
	return safefs.Run(context.Background(), "open backup file", path, timeout, func() (*os.File, error) {
		return safefs.OpenRegularVia(open, path, os.O_RDONLY, 0)
	})
}

func inspectBundleManifest(bundlePath string) (*backup.Manifest, error) {
	return inspectBundleManifestWithin(bundlePath, 0)
}

func inspectBundleManifestWithin(bundlePath string, timeout time.Duration) (manifest *backup.Manifest, err error) {
	file, err := openRestoreRegular(bundlePath, timeout)
	if err != nil {
		return nil, fmt.Errorf("open bundle: %w", err)
	}
	defer closeIntoErr(&err, file, "close bundle")

	tr := tar.NewReader(file)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read bundle: %w", err)
		}
		if hdr.FileInfo().IsDir() {
			continue
		}
		if err := checkBundleEntry(hdr); err != nil {
			return nil, err
		}
		if isBundleManifestName(hdr.Name) {
			data, err := readBundleManifestEntry(tr, hdr)
			if err != nil {
				return nil, fmt.Errorf("read manifest entry: %w", err)
			}
			var manifest backup.Manifest
			if err := json.Unmarshal(data, &manifest); err != nil {
				return nil, fmt.Errorf("parse manifest: %w", err)
			}
			return &manifest, nil
		}
	}
	return nil, fmt.Errorf("manifest not found inside %s", filepath.Base(bundlePath))
}

// inspectRcloneBundleManifest reads the manifest from a bundle stored on an
// rclone remote by streaming it through "rclone cat" and parsing the tar
// stream until the manifest entry is found.
func inspectRcloneBundleManifest(ctx context.Context, remotePath string, logger *logging.Logger) (manifest *backup.Manifest, err error) {
	done := logging.DebugStart(logger, "inspect rclone bundle manifest", "remote=%s", remotePath)
	defer func() { done(err) }()
	start := time.Now()

	// Use a child context so we can stop rclone once the manifest is found.
	// This avoids a deadlock when the manifest is near the beginning of the tar:
	// if we stop reading stdout early and still Wait(), rclone can block writing
	// the remaining bytes into a full pipe.
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	logging.DebugStep(logger, "inspect rclone bundle manifest", "executing: rclone cat %s", remotePath)
	cmd, err := safeexec.CommandContext(cmdCtx, "rclone", "cat", remotePath)
	if err != nil {
		return nil, fmt.Errorf("prepare rclone cat: %w", err)
	}
	// A stopped rclone whose pipe is still held open must not keep Wait waiting.
	safeexec.ApplyWaitDelay(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open rclone stream: %w", err)
	}
	defer func() { _ = stdout.Close() }()

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start rclone cat: %w", err)
	}

	tr := tar.NewReader(stdout)
	cancelledEarly := false

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			cancel()
			_ = cmd.Wait()
			return nil, fmt.Errorf("read bundle from remote: %w", err)
		}
		if hdr.FileInfo().IsDir() {
			continue
		}
		if err := checkBundleEntry(hdr); err != nil {
			// rclone is stopped before Wait: it would block on a pipe nobody reads.
			cancel()
			_ = cmd.Wait()
			return nil, err
		}
		if isBundleManifestName(hdr.Name) {
			data, err := readBundleManifestEntry(tr, hdr)
			if err != nil {
				cancel()
				_ = cmd.Wait()
				return nil, fmt.Errorf("read manifest entry from remote: %w", err)
			}
			var m backup.Manifest
			if err := json.Unmarshal(data, &m); err != nil {
				cancel()
				_ = cmd.Wait()
				return nil, fmt.Errorf("parse manifest from remote: %w", err)
			}
			manifest = &m
			logging.DebugStep(logger, "inspect rclone bundle manifest", "manifest entry=%s bytes=%d", hdr.Name, len(data))
			cancelledEarly = true
			cancel()
			break
		}
	}

	// We intentionally ignore the error from Wait() if we already have the manifest,
	// because stopping early may cause rclone to see a broken pipe.
	waitErr := cmd.Wait()
	if manifest == nil {
		stderrMsg := strings.TrimSpace(stderr.String())
		if waitErr != nil {
			if stderrMsg != "" {
				return nil, fmt.Errorf("manifest not found inside remote bundle (rclone exited with error): %w (stderr: %s)", waitErr, stderrMsg)
			}
			return nil, fmt.Errorf("manifest not found inside remote bundle (rclone exited with error): %w", waitErr)
		}
		if stderrMsg != "" {
			return nil, fmt.Errorf("manifest not found inside remote bundle %s (stderr: %s)", filepath.Base(remotePath), stderrMsg)
		}
		return nil, fmt.Errorf("manifest not found inside remote bundle %s", filepath.Base(remotePath))
	}
	if waitErr != nil {
		// If we cancelled early, rclone is expected to exit non-zero (broken pipe / killed).
		if cancelledEarly {
			logDebug(logger, "rclone cat %s stopped early after manifest read: %v (elapsed=%s stderr=%q)", remotePath, waitErr, time.Since(start), strings.TrimSpace(stderr.String()))
		} else {
			logDebug(logger, "rclone cat %s completed with non-zero status after manifest read: %v (elapsed=%s stderr=%q)", remotePath, waitErr, time.Since(start), strings.TrimSpace(stderr.String()))
		}
	}

	return manifest, nil
}

// cappedWriter keeps what it is given up to limit bytes; the first write past the cap is
// refused and calls stop, so a source that never ends is not read on.
type cappedWriter struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
	stop     context.CancelFunc
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.limit {
		w.overflow = true
		w.stop()
		return 0, safefs.ErrTooLarge
	}
	return w.buf.Write(p)
}

func (w *cappedWriter) Bytes() []byte { return w.buf.Bytes() }

// inspectRcloneMetadataManifest reads a sidecar metadata file from an rclone
// remote by streaming it through "rclone cat" and parsing it as either the
// JSON manifest format or the legacy KEY=VALUE format.
func inspectRcloneMetadataManifest(ctx context.Context, remoteMetadataPath, remoteArchivePath string, logger *logging.Logger) (manifest *backup.Manifest, err error) {
	done := logging.DebugStart(logger, "inspect rclone metadata manifest", "remote=%s", remoteMetadataPath)
	defer func() { done(err) }()
	logging.DebugStep(logger, "inspect rclone metadata manifest", "executing: rclone cat %s", remoteMetadataPath)

	// A remote object that never ends is read up to the manifest cap, then rclone is stopped.
	catCtx, stopCat := context.WithCancel(ctx)
	defer stopCat()
	cmd, err := safeexec.CommandContext(catCtx, "rclone", "cat", remoteMetadataPath)
	if err != nil {
		return nil, fmt.Errorf("prepare rclone metadata cat: %w", err)
	}
	safeexec.ApplyWaitDelay(cmd)
	// Stdout and stderr are kept apart, the way readRcloneManifestStreaming already
	// does a few lines above. This function parses the bytes, and rclone writes its
	// NOTICE and WARNING lines to stderr while the file content goes to stdout;
	// merged, those lines land in front of the JSON and json.Unmarshal fails on a
	// byte rclone never meant as data.
	//
	// This one is a repair on the invariant, not on a reproduction. Measured on a
	// live node (2026-09-05): `rclone cat` on a real JSON file wrote 0 bytes to
	// stderr with a config present, under a broken locale included; with the config
	// MISSING it wrote 102 bytes ("NOTICE: Config file ... not found - using
	// defaults") and the merged bytes stopped parsing. A missing config also makes a
	// `remote:path` read fail outright, so that exact route exits at the error above
	// instead. Other rclone NOTICEs on a successful cat (deprecations, token
	// refreshes on cloud backends) were not measured.
	//
	// The damage if it is ever reached is the worst of the family, which is why it is
	// repaired anyway: a failed parse does not fail the call, it falls through to the
	// legacy KEY=VALUE branch below and yields a manifest carrying only ArchivePath,
	// with no checksum. The legacy branch itself stays: it is a real older format,
	// and what changes is only that valid JSON no longer reaches it.
	var stderrBuf bytes.Buffer
	stdout := &cappedWriter{limit: backup.MaxManifestBytes, stop: stopCat}
	cmd.Stdout = stdout
	cmd.Stderr = &stderrBuf
	if err := cmd.Run(); err != nil {
		if stdout.overflow {
			return nil, fmt.Errorf("rclone cat %s: output %w (%d bytes)", remoteMetadataPath, safefs.ErrTooLarge, backup.MaxManifestBytes)
		}
		// The reason is on stderr; the error path is a transcript, so both streams are
		// reported here.
		return nil, fmt.Errorf("rclone cat %s failed: %w (output: %s)", remoteMetadataPath, err,
			strings.TrimSpace(stderrBuf.String()+"\n"+string(stdout.Bytes())))
	}
	if noise := strings.TrimSpace(stderrBuf.String()); noise != "" {
		logDebug(logger, "rclone cat %s wrote to stderr while succeeding: %s", remoteMetadataPath, noise)
	}
	data := bytes.TrimSpace(stdout.Bytes())
	if len(data) == 0 {
		return nil, fmt.Errorf("metadata file is empty")
	}

	var parsed backup.Manifest
	jsonErr := json.Unmarshal(data, &parsed)
	if jsonErr == nil {
		manifest = &parsed
		if strings.TrimSpace(manifest.ArchivePath) == "" {
			manifest.ArchivePath = remoteArchivePath
		}
		return manifest, nil
	}
	// A payload that opens with a brace is JSON, as in backup.LoadManifest: a broken one is
	// an error and never a legacy file with empty fields.
	if backup.IsJSONPayload(data) {
		return nil, backup.NewManifestParseError(fmt.Sprintf("failed to parse manifest as JSON (%v)", jsonErr))
	}

	// Legacy KEY=VALUE format (best-effort, without archive stat/checksum).
	legacy := &backup.Manifest{
		ArchivePath: remoteArchivePath,
	}
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])

		switch key {
		case "COMPRESSION_TYPE":
			legacy.CompressionType = value
		case "COMPRESSION_LEVEL":
			if lvl, err := strconv.Atoi(value); err == nil {
				legacy.CompressionLevel = lvl
			}
		case "PROXMOX_TYPE":
			legacy.ProxmoxType = value
		case "BACKUP_TARGETS", "PROXMOX_TARGETS":
			targets := strings.Split(value, ",")
			seenTargets := make(map[string]struct{}, len(legacy.ProxmoxTargets))
			for _, target := range legacy.ProxmoxTargets {
				target = strings.TrimSpace(target)
				if target == "" {
					continue
				}
				seenTargets[target] = struct{}{}
			}
			for _, target := range targets {
				target = strings.TrimSpace(target)
				if target == "" {
					continue
				}
				if _, ok := seenTargets[target]; ok {
					continue
				}
				seenTargets[target] = struct{}{}
				legacy.ProxmoxTargets = append(legacy.ProxmoxTargets, target)
			}
		case "PROXMOX_VERSION":
			legacy.ProxmoxVersion = value
		case "PVE_VERSION":
			legacy.PVEVersion = value
		case "PBS_VERSION":
			legacy.PBSVersion = value
		case "HOSTNAME":
			legacy.Hostname = value
		case "SCRIPT_VERSION":
			legacy.ScriptVersion = value
		case "ENCRYPTION_MODE":
			legacy.EncryptionMode = value
		}
	}
	if strings.TrimSpace(legacy.EncryptionMode) == "" {
		if strings.HasSuffix(remoteArchivePath, ".age") {
			legacy.EncryptionMode = "age"
		} else {
			legacy.EncryptionMode = "plain"
		}
	}
	// Keep CreatedAt stable (zero) rather than guessing.
	legacy.CreatedAt = time.Time{}
	return legacy, nil
}

func promptCandidateSelection(ctx context.Context, reader *bufio.Reader, candidates []*backupCandidate) (*backupCandidate, error) {
	for {
		fmt.Println("\nAvailable backups:")
		for idx, cand := range candidates {
			display := describeBackupCandidate(cand)
			fmt.Printf(
				"  [%d] %s • Host %s • %s • %s • %s\n",
				idx+1,
				display.Created,
				display.Hostname,
				display.Mode,
				display.Tool,
				display.Target,
			)
		}
		fmt.Println("  [0] Exit")

		fmt.Print("Choice: ")
		choiceLine, err := input.ReadLineWithIdle(ctx, reader, cliIdleTimeout)
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(choiceLine)
		if trimmed == "0" {
			return nil, ErrDecryptAborted
		}
		if trimmed == "" {
			continue
		}
		idx, err := parseMenuIndex(trimmed, len(candidates))
		if err != nil {
			fmt.Println(err)
			continue
		}
		return candidates[idx], nil
	}
}

// downloadRcloneBackup downloads a backup bundle from an rclone remote to a local temp file
func downloadRcloneBackup(ctx context.Context, remotePath string, logger *logging.Logger) (tmpPath string, cleanup func(), err error) {
	done := logging.DebugStart(logger, "download rclone backup", "remote=%s", remotePath)
	defer func() { done(err) }()
	// Ensure /tmp/proxsave exists and is a safe, root-owned, non-symlink directory.
	tempRoot := workspaceRoot
	if err := ensureSecureTempRoot(restoreFS, tempRoot); err != nil {
		return "", nil, fmt.Errorf("failed to create temp directory: %w", err)
	}

	// Create temp file for download in /tmp/proxsave/
	tmpFile, err := os.CreateTemp(tempRoot, "proxsave-rclone-*.bundle.tar")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath = tmpFile.Name()
	cleanup = func() {
		logger.Debug("Removing temporary rclone download: %s", tmpPath)
		if err := os.Remove(tmpPath); err != nil && !os.IsNotExist(err) {
			logger.Debug("Failed to remove temporary rclone download %s: %v", tmpPath, err)
		}
	}
	if err := tmpFile.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("close temp file: %w", err)
	}

	logger.Info("Downloading backup from cloud storage: %s", remotePath)
	logging.DebugStep(logger, "download rclone backup", "local temp file=%s", tmpPath)

	// Use rclone copyto to download with progress
	cmd, err := safeexec.CommandContext(ctx, "rclone", "copyto", remotePath, tmpPath, "--progress")
	if err != nil {
		return "", nil, err
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("rclone download failed: %w", err)
	}

	logger.Info("Download complete: %s", filepath.Base(remotePath))
	return tmpPath, cleanup, nil
}

// fsIoTimeoutFromConfig converts FS_IO_TIMEOUT into a per-op safefs budget; <=0
// (unset / explicit opt-out) yields 0 = unbounded (legacy). Used to bound the
// restore/decrypt staging-archive hash and integrity verify.
func fsIoTimeoutFromConfig(cfg *config.Config) time.Duration {
	if cfg == nil || cfg.FsIoTimeoutSeconds <= 0 {
		return 0
	}
	return time.Duration(cfg.FsIoTimeoutSeconds) * time.Second
}

// sanitizeBundleEntryName ensures the tar entry name cannot escape the working directory.
func sanitizeBundleEntryName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", fmt.Errorf("invalid archive entry name %q", name)
	}

	// Normalize Windows-style separators to POSIX style so path.Clean can catch traversal attempts.
	normalized := strings.ReplaceAll(trimmed, "\\", "/")
	cleaned := path.Clean(normalized)
	if cleaned == "" || cleaned == "." {
		return "", fmt.Errorf("invalid archive entry name %q", name)
	}
	if path.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("archive entry escapes workdir: %q", name)
	}

	base := path.Base(cleaned)
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("invalid base name in archive entry %q", name)
	}
	return base, nil
}

func extractBundleToWorkdirWithLogger(bundlePath, workDir string, logger *logging.Logger) (staged stagedFiles, err error) {
	return extractBundleToWorkdirWithinTimeout(bundlePath, workDir, logger, 0)
}

func extractBundleToWorkdirWithinTimeout(bundlePath, workDir string, logger *logging.Logger, timeout time.Duration) (staged stagedFiles, err error) {
	done := logging.DebugStart(logger, "extract bundle", "bundle=%s workdir=%s", bundlePath, workDir)
	defer func() { done(err) }()
	file, err := openRestoreRegular(bundlePath, timeout)
	if err != nil {
		return stagedFiles{}, fmt.Errorf("open bundle: %w", err)
	}
	defer closeIntoErr(&err, file, "close bundle")

	// What the entries declare has to fit in the bundle itself: a sparse entry declares
	// a size that no bytes of the bundle back, and it would be written out in full.
	bundleSize := int64(-1)
	if info, statErr := file.Stat(); statErr == nil {
		bundleSize = info.Size()
	}
	var declared int64

	tr := tar.NewReader(file)
	extracted := 0

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return stagedFiles{}, fmt.Errorf("read bundle: %w", err)
		}
		if hdr.FileInfo().IsDir() {
			continue
		}
		if err := checkBundleEntry(hdr); err != nil {
			return stagedFiles{}, err
		}
		if isBundleManifestName(hdr.Name) && hdr.Size > backup.MaxManifestBytes {
			return stagedFiles{}, fmt.Errorf("manifest entry %q: %w (%d bytes)", hdr.Name, safefs.ErrTooLarge, backup.MaxManifestBytes)
		}
		if strings.HasSuffix(hdr.Name, ".sha256") && hdr.Size > checksumFileReadLimit {
			return stagedFiles{}, fmt.Errorf("checksum entry %q: %w (%d bytes)", hdr.Name, safefs.ErrTooLarge, checksumFileReadLimit)
		}
		declared += hdr.Size
		if bundleSize >= 0 && declared > bundleSize {
			return stagedFiles{}, fmt.Errorf("bundle entries declare %d bytes, more than the %d the bundle holds", declared, bundleSize)
		}

		safeName, err := sanitizeBundleEntryName(hdr.Name)
		if err != nil {
			return stagedFiles{}, fmt.Errorf("unsafe entry name %q in bundle: %w", hdr.Name, err)
		}

		target := filepath.Join(workDir, safeName)
		rel, err := filepath.Rel(workDir, target)
		if err != nil {
			return stagedFiles{}, fmt.Errorf("resolve %s: %w", hdr.Name, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return stagedFiles{}, fmt.Errorf("archive entry escapes workdir: %q", hdr.Name)
		}
		// Redundant prefix containment check: sanitizeBundleEntryName already
		// reduces the entry to a base name and the filepath.Rel test above
		// rejects escapes, but a prefix test is the form static analysers
		// (CodeQL go/zipslip) recognise as a traversal barrier.
		if !strings.HasPrefix(target, restoreRootPrefix(filepath.Clean(workDir))) {
			return stagedFiles{}, fmt.Errorf("archive entry escapes workdir: %q", hdr.Name)
		}
		out, err := restoreFS.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
		if err != nil {
			return stagedFiles{}, fmt.Errorf("extract %s: %w", hdr.Name, err)
		}
		// Copy exactly the entry's declared size: bounds the write (gosec G110),
		// and a short read on a truncated/corrupt bundle becomes an explicit error.
		if _, err := io.CopyN(out, tr, hdr.Size); err != nil {
			if closeErr := out.Close(); closeErr != nil {
				return stagedFiles{}, fmt.Errorf("write %s: %w (close: %v)", hdr.Name, err, closeErr)
			}
			return stagedFiles{}, fmt.Errorf("write %s: %w", hdr.Name, err)
		}
		if err := out.Close(); err != nil {
			return stagedFiles{}, fmt.Errorf("close extracted %s: %w", hdr.Name, err)
		}
		extracted++

		switch {
		case strings.HasSuffix(target, ".metadata"):
			staged.MetadataPath = target
			logging.DebugStep(logger, "extract bundle", "found metadata=%s", filepath.Base(target))
		case strings.HasSuffix(target, ".sha256"):
			staged.ChecksumPath = target
			logging.DebugStep(logger, "extract bundle", "found checksum=%s", filepath.Base(target))
		default:
			staged.ArchivePath = target
			logging.DebugStep(logger, "extract bundle", "found archive=%s", filepath.Base(target))
		}
	}

	if staged.ArchivePath == "" || staged.MetadataPath == "" || staged.ChecksumPath == "" {
		return stagedFiles{}, fmt.Errorf("bundle missing required files")
	}
	logging.DebugStep(logger, "extract bundle", "entries_extracted=%d", extracted)
	return staged, nil
}

func baseNameFromRemoteRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	parts := strings.SplitN(ref, ":", 2)
	if len(parts) != 2 {
		return filepath.Base(ref)
	}
	rel := strings.Trim(parts[1], "/")
	if rel == "" {
		return ""
	}
	return path.Base(rel)
}

func rcloneCopyTo(ctx context.Context, remotePath, localPath string, showProgress bool) error {
	args := []string{"copyto", remotePath, localPath}
	if showProgress {
		args = append(args, "--progress")
	}
	cmd, err := safeexec.CommandContext(ctx, "rclone", args...)
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// boundedSourceStat stats a path on the backup source (BACKUP_PATH or SECONDARY_PATH, which
// may be a dead network mount) bounded by timeout; timeout <= 0 stats inline.
func boundedSourceStat(ctx context.Context, path string, timeout time.Duration) (os.FileInfo, error) {
	// restoreFS is read here, not in the worker, which can outlive a timeout.
	fs := restoreFS
	return safefs.Run(ctx, "stat", path, timeout, func() (os.FileInfo, error) {
		return fs.Stat(path)
	})
}

// sourceStatAborted reports a stat that did not answer (timeout or cancelled context). Any
// other stat error is left to the copy that follows, which reports it with its own cause.
func sourceStatAborted(err error) bool {
	return errors.Is(err, safefs.ErrTimeout) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func copyRawArtifactsToWorkdirWithLogger(ctx context.Context, cand *backupCandidate, workDir string, logger *logging.Logger, timeout time.Duration) (staged stagedFiles, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cand == nil {
		return stagedFiles{}, fmt.Errorf("candidate is nil")
	}

	done := logging.DebugStart(logger, "stage raw artifacts", "archive=%s workdir=%s rclone=%v", cand.RawArchivePath, workDir, cand.IsRclone)
	defer func() { done(err) }()

	archiveBase := filepath.Base(cand.RawArchivePath)
	metaBase := filepath.Base(cand.RawMetadataPath)
	sumBase := ""
	if cand.IsRclone {
		archiveBase = baseNameFromRemoteRef(cand.RawArchivePath)
		metaBase = baseNameFromRemoteRef(cand.RawMetadataPath)
		if cand.RawChecksumPath != "" {
			sumBase = baseNameFromRemoteRef(cand.RawChecksumPath)
		}
	} else if cand.RawChecksumPath != "" {
		sumBase = filepath.Base(cand.RawChecksumPath)
	}
	if archiveBase == "" || metaBase == "" {
		return stagedFiles{}, fmt.Errorf("invalid raw candidate paths")
	}

	archiveDest := filepath.Join(workDir, archiveBase)
	metadataDest := filepath.Join(workDir, metaBase)
	checksumDest := ""
	if sumBase != "" {
		checksumDest = filepath.Join(workDir, sumBase)
	}

	if cand.IsRclone {
		logging.DebugStep(logger, "stage raw artifacts", "download archive to %s", archiveDest)
		if err := rcloneCopyTo(ctx, cand.RawArchivePath, archiveDest, true); err != nil {
			return stagedFiles{}, fmt.Errorf("rclone download archive: %w", err)
		}
		logging.DebugStep(logger, "stage raw artifacts", "download metadata to %s", metadataDest)
		if err := rcloneCopyTo(ctx, cand.RawMetadataPath, metadataDest, false); err != nil {
			return stagedFiles{}, fmt.Errorf("rclone download metadata: %w", err)
		}
		if info, statErr := restoreFS.Stat(metadataDest); statErr == nil && info.Size() > backup.MaxManifestBytes {
			_ = restoreFS.Remove(metadataDest)
			return stagedFiles{}, fmt.Errorf("rclone download metadata: %w (%d bytes)", safefs.ErrTooLarge, backup.MaxManifestBytes)
		}
		if cand.RawChecksumPath != "" && checksumDest != "" {
			logging.DebugStep(logger, "stage raw artifacts", "download checksum to %s", checksumDest)
			if err := rcloneCopyTo(ctx, cand.RawChecksumPath, checksumDest, false); err != nil {
				logWarning(logger, "Failed to download checksum %s: %v", cand.RawChecksumPath, err)
				checksumDest = ""
			} else if info, statErr := restoreFS.Stat(checksumDest); statErr == nil && info.Size() > checksumFileReadLimit {
				_ = restoreFS.Remove(checksumDest)
				logWarning(logger, "Failed to download checksum %s: %v", cand.RawChecksumPath, fmt.Errorf("%w (%d bytes)", safefs.ErrTooLarge, checksumFileReadLimit))
				checksumDest = ""
			}
		}
	} else {
		logging.DebugStep(logger, "stage raw artifacts", "copy archive to %s", archiveDest)
		if err := copyFileBounded(ctx, restoreFS, cand.RawArchivePath, archiveDest, timeout); err != nil {
			return stagedFiles{}, fmt.Errorf("copy archive: %w", err)
		}
		logging.DebugStep(logger, "stage raw artifacts", "copy metadata to %s", metadataDest)
		info, statErr := boundedSourceStat(ctx, cand.RawMetadataPath, timeout)
		if sourceStatAborted(statErr) {
			return stagedFiles{}, fmt.Errorf("copy metadata: %w", statErr)
		}
		if statErr == nil && info.Size() > backup.MaxManifestBytes {
			return stagedFiles{}, fmt.Errorf("copy metadata: %w (%d bytes)", safefs.ErrTooLarge, backup.MaxManifestBytes)
		}
		if err := copyFileBounded(ctx, restoreFS, cand.RawMetadataPath, metadataDest, timeout); err != nil {
			return stagedFiles{}, fmt.Errorf("copy metadata: %w", err)
		}
		if cand.RawChecksumPath != "" && checksumDest != "" {
			logging.DebugStep(logger, "stage raw artifacts", "copy checksum to %s", checksumDest)
			var err error
			info, statErr := boundedSourceStat(ctx, cand.RawChecksumPath, timeout)
			if sourceStatAborted(statErr) {
				err = statErr
			} else if statErr == nil && info.Size() > checksumFileReadLimit {
				err = fmt.Errorf("%w (%d bytes)", safefs.ErrTooLarge, checksumFileReadLimit)
			} else {
				err = copyFileBounded(ctx, restoreFS, cand.RawChecksumPath, checksumDest, timeout)
			}
			if err != nil {
				logWarning(logger, "Failed to copy checksum %s: %v", cand.RawChecksumPath, err)
				checksumDest = ""
			}
		}
	}

	return stagedFiles{
		ArchivePath:  archiveDest,
		MetadataPath: metadataDest,
		ChecksumPath: checksumDest,
	}, nil
}

// parseIdentityInputWithSalts parses a private key directly, or treats the input
// as a passphrase and derives the candidate identities. extraSalts carries the
// per-installation salt read from the archive manifest so passphrase decryption
// works on any host; the fixed v1/legacy salts are always appended as fallback.
func parseIdentityInputWithSalts(input string, extraSalts []string) ([]age.Identity, error) {
	if strings.HasPrefix(strings.ToUpper(input), "AGE-SECRET-KEY-") {
		id, err := age.ParseX25519Identity(strings.ToUpper(input))
		if err != nil {
			return nil, err
		}
		return []age.Identity{id}, nil
	}
	return deriveDeterministicIdentitiesFromPassphraseWithExtraSalts(input, extraSalts)
}

// manifestPassphraseSalts returns the per-installation salt recorded in a
// manifest (if any), to be tried first when deriving identities from a passphrase.
func manifestPassphraseSalts(m *backup.Manifest) []string {
	if m == nil {
		return nil
	}
	if salt := strings.TrimSpace(m.PassphraseSalt); salt != "" {
		return []string{salt}
	}
	return nil
}

func decryptWithIdentity(src, dst string, identities ...age.Identity) (err error) {
	in, err := restoreFS.Open(src)
	if err != nil {
		return fmt.Errorf("open encrypted archive: %w", err)
	}
	defer closeIntoErr(&err, in, "close encrypted archive")

	out, err := restoreFS.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("create decrypted archive: %w", err)
	}
	defer closeIntoErr(&err, out, "close decrypted archive")

	reader, err := age.Decrypt(in, identities...)
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, reader); err != nil {
		return fmt.Errorf("write decrypted archive: %w", err)
	}
	return nil
}

func parseMenuIndex(input string, max int) (int, error) {
	idx, err := strconv.Atoi(input)
	if err != nil || idx < 1 || idx > max {
		return 0, fmt.Errorf("please enter a value between 1 and %d", max)
	}
	return idx - 1, nil
}

func formatTargets(manifest *backup.Manifest) string {
	if len(manifest.ProxmoxTargets) > 0 {
		return strings.Join(manifest.ProxmoxTargets, "+")
	}
	if manifest.ProxmoxType != "" {
		return manifest.ProxmoxType
	}
	return "unknown target"
}

func statusFromManifest(manifest *backup.Manifest) string {
	mode := strings.TrimSpace(manifest.EncryptionMode)
	if strings.EqualFold(mode, "age") {
		return "encrypted"
	}
	return "plain"
}

func moveFileSafe(src, dst string) error {
	if err := restoreFS.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyFile(restoreFS, src, dst); err != nil {
		return err
	}
	return restoreFS.Remove(src)
}

func formatClusterMode(value string) string {
	mode := strings.ToLower(strings.TrimSpace(value))
	switch mode {
	case "cluster", "standalone":
		return mode
	default:
		return ""
	}
}
