package backup

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
)

// Manifest represents backup archive metadata with checksums
type Manifest struct {
	ArchivePath      string    `json:"archive_path"`
	ArchiveSize      int64     `json:"archive_size"`
	SHA256           string    `json:"sha256"`
	CreatedAt        time.Time `json:"created_at"`
	CompressionType  string    `json:"compression_type"`
	CompressionLevel int       `json:"compression_level"`
	CompressionMode  string    `json:"compression_mode,omitempty"`
	ProxmoxType      string    `json:"proxmox_type"`
	ProxmoxTargets   []string  `json:"proxmox_targets,omitempty"`
	// IncompleteTargets names a role this archive was supposed to carry and does
	// not, because its collection aborted while the run carried on. Absent on a
	// whole archive. This is the sidecar, the record restore actually reads, so the
	// gap has to be here: the collection manifest is an ExportOnly diagnostic that
	// restore never opens, and a half-empty dual archive recorded only there would
	// pass the compatibility check as a whole one.
	IncompleteTargets []string `json:"incomplete_targets,omitempty"`
	ProxmoxVersion    string   `json:"proxmox_version,omitempty"`
	PVEVersion        string   `json:"pve_version,omitempty"`
	PBSVersion        string   `json:"pbs_version,omitempty"`
	Hostname          string   `json:"hostname"`
	// ServerID is the server identity of the machine that wrote the archive, the
	// same 16-digit value the identity file persists. Retention uses it to confirm
	// that an archive naming a spelling of this host's name really is this host's
	// own work, across a hostname change it can no longer resolve.
	//
	// omitempty is load bearing: no archive written before this field existed
	// carries the key, and an empty value must keep producing byte-identical
	// manifest JSON so nothing downstream sees a manifest change where there is no
	// server identity to record.
	ServerID       string `json:"server_id,omitempty"`
	ScriptVersion  string `json:"script_version,omitempty"`
	EncryptionMode string `json:"encryption_mode,omitempty"`
	ClusterMode    string `json:"cluster_mode,omitempty"`
	// PassphraseSalt is the per-installation random salt used to derive a
	// passphrase-based AGE recipient. It is a public value embedded so the
	// archive stays decryptable from the passphrase alone on any host. Empty
	// for X25519/SSH recipients and for legacy archives (which used a fixed salt).
	PassphraseSalt string `json:"passphrase_salt,omitempty"`
}

// MaxManifestBytes caps a manifest read from a place another host can write to: a
// sidecar, the manifest member of a bundle, the output of "rclone cat". A real one is
// about 650 bytes, and the largest the fields allow (4 KiB archive path, 253 byte host
// name, 16 targets and 16 incomplete-target reasons of 512 bytes) is about 14 KiB, so
// the cap is 1 MiB, far above both.
const MaxManifestBytes = 1 << 20

// maxChecksumFileBytes caps a legacy .sha256 file: one hex digest and a file name.
const maxChecksumFileBytes = 4 << 10

// ErrManifestTooLarge is the cause of a manifest or checksum file above its cap.
var ErrManifestTooLarge = safefs.ErrTooLarge

// NormalizeChecksum validates and normalizes a SHA256 checksum string.
func NormalizeChecksum(value string) (string, error) {
	checksum := strings.ToLower(strings.TrimSpace(value))
	if checksum == "" {
		return "", fmt.Errorf("checksum is empty")
	}
	if len(checksum) != sha256.Size*2 {
		return "", fmt.Errorf("checksum must be %d hex characters, got %d", sha256.Size*2, len(checksum))
	}
	if _, err := hex.DecodeString(checksum); err != nil {
		return "", fmt.Errorf("checksum is not valid hex: %w", err)
	}
	return checksum, nil
}

// ParseChecksumData extracts a SHA256 checksum from checksum file contents.
func ParseChecksumData(data []byte) (string, error) {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return "", fmt.Errorf("checksum file is empty")
	}
	return NormalizeChecksum(fields[0])
}

// checksumOpen is the file-open seam for the checksum path; tests inject
// blocking/slow/counting doubles. *os.File satisfies io.ReadCloser.
var checksumOpen = func(ctx context.Context, path string, timeout time.Duration) (io.ReadCloser, error) {
	return safefs.Open(ctx, path, timeout)
}

// GenerateChecksumBounded calculates the SHA256 checksum of a file with a
// per-chunk no-progress (stall) budget on the open, every read+hash chunk, and
// the close, so a dead/stale mount cannot wedge any of them in an
// uninterruptible (D-state) syscall. The budget re-arms on every chunk that
// makes progress, so a healthy large file over a slow-but-alive link still
// hashes in full. timeout<=0 disables bounding (a plain synchronous read loop,
// identical to the legacy behaviour).
// On a stalled read the safefs.CopyBounded worker is abandoned while still
// holding the fd, so the close is skipped and the *os.File finalizer reclaims the
// fd once the wedged kernel call returns.
func GenerateChecksumBounded(ctx context.Context, logger *logging.Logger, filePath string, timeout time.Duration) (checksum string, err error) {
	logger.Debug("Generating SHA256 checksum for: %s", filePath)

	// Never open on an already-cancelled context (nothing to leak), and preserve
	// the unwrapped context error identity callers assert on.
	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}

	file, err := checksumOpen(ctx, filePath, timeout)
	if err != nil {
		return "", fmt.Errorf("failed to open file: %w", err)
	}
	defer func() {
		// A worker abandoned mid-read may still hold this fd: do not close it
		// (the close could itself re-wedge on a dead mount). Drop the reference
		// and let the os.File finalizer reclaim the fd once the call returns.
		if file == nil || safefs.IsAbandoned(err) {
			return
		}
		// A close that is itself abandoned (ctx cancel / timeout short-circuits
		// safefs.Run before Close runs) must not clobber an already-computed
		// checksum: the hash succeeded, the fd is reclaimed by the finalizer.
		if _, closeErr := safefs.Run(ctx, "close checksum source file", filePath, timeout, func() (struct{}, error) {
			return struct{}{}, file.Close()
		}); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) && !safefs.IsAbandoned(closeErr) && err == nil {
			err = fmt.Errorf("close checksum source file: %w", closeErr)
		}
	}()

	hash := sha256.New() // fresh per call; never pooled/shared (abandon-safe as CopyBounded dst)
	// bufSize 0 inherits safefs.CopyBounded's 1 MiB default (the stall floor is
	// then a few tens of KB/s, harmless for a healthy mount). crypto/sha256.Write
	// is in-memory and never blocks, so only the file read side can wedge.
	if _, err = safefs.CopyBounded(ctx, hash, file, 0, timeout, "read checksum source file", filePath); err != nil {
		if safefs.IsAbandoned(err) {
			return "", err // ErrTimeout / context.Canceled verbatim (close skipped above)
		}
		return "", fmt.Errorf("failed to read file: %w", err)
	}

	checksum = hex.EncodeToString(hash.Sum(nil))
	logger.Debug("Generated checksum: %s", checksum)
	return checksum, nil
}

// CreateManifest creates a manifest file with archive metadata and checksum
func CreateManifest(ctx context.Context, logger *logging.Logger, manifest *Manifest, outputPath string) error {
	logger.Debug("Creating manifest file: %s", outputPath)

	// Ensure output directory exists
	if err := os.MkdirAll(filepath.Dir(outputPath), 0750); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}

	// Marshal manifest to JSON with indentation
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}

	// Write manifest file (owner-only; the integrity manifest is verified by
	// proxsave itself, it carries no group/world reader).
	// Through an exclusive temp renamed over outputPath: outputPath may be on a share
	// another host writes, and a symlink planted at its name must be replaced, never
	// followed.
	if err := safefs.WriteFileReplacing(nil, outputPath, data, 0o600); err != nil {
		return fmt.Errorf("failed to write manifest file: %w", err)
	}

	logger.Debug("Manifest created successfully")
	return nil
}

// VerifyChecksumBounded verifies a file against a manifest's checksum with a
// per-chunk FS I/O stall budget (see GenerateChecksumBounded).
func VerifyChecksumBounded(ctx context.Context, logger *logging.Logger, filePath, expectedChecksum string, timeout time.Duration) (bool, error) {
	logger.Debug("Verifying checksum for: %s", filePath)

	normalizedExpected, err := NormalizeChecksum(expectedChecksum)
	if err != nil {
		return false, fmt.Errorf("invalid expected checksum: %w", err)
	}

	actualChecksum, err := GenerateChecksumBounded(ctx, logger, filePath, timeout)
	if err != nil {
		return false, fmt.Errorf("failed to generate checksum: %w", err)
	}

	matches := actualChecksum == normalizedExpected
	if matches {
		logger.Debug("Checksum verification passed")
	} else {
		logger.Warning("Checksum mismatch! Expected: %s, Got: %s", normalizedExpected, actualChecksum)
	}

	return matches, nil
}

// LoadManifest loads a manifest from a JSON file
func LoadManifest(manifestPath string) (*Manifest, error) {
	// Sidecars sit on a share other hosts write to: no symlink, no FIFO, no size above
	// the cap, read through the same open every other share read uses.
	data, err := safefs.ReadRegularCapped(manifestPath, MaxManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read manifest file: %w", err)
	}

	var manifest Manifest
	unmarshalErr := json.Unmarshal(data, &manifest)
	if unmarshalErr == nil {
		return &manifest, nil
	}

	// A payload that opens with "{" is JSON, and a broken one stays an error: the legacy
	// KEY=VALUE reader would take a truncated JSON file for a metadata file that names
	// nobody. Real legacy metadata files start with a KEY=VALUE line or a comment.
	if IsJSONPayload(data) {
		return nil, &ManifestParseError{detail: fmt.Sprintf("failed to parse manifest as JSON (%v)", unmarshalErr)}
	}

	legacyManifest, legacyErr := loadLegacyManifest(manifestPath, data)
	if legacyErr == nil {
		return legacyManifest, nil
	}

	return nil, &ManifestParseError{detail: fmt.Sprintf(
		"failed to parse manifest as JSON (%v) and legacy metadata (%v)",
		unmarshalErr,
		legacyErr,
	)}
}

// ManifestParseError is a manifest that was read but is neither valid JSON nor a legacy
// metadata file. Its text is the parser's own detail.
type ManifestParseError struct{ detail string }

func (e *ManifestParseError) Error() string { return e.detail }

// NewManifestParseError is a manifest payload that was read from somewhere other than a
// sidecar (an entry of a bundle, say) and could not be parsed; detail is the parser's words.
func NewManifestParseError(detail string) *ManifestParseError {
	return &ManifestParseError{detail: detail}
}

// OwnerFromManifestBytesStrict returns both facts a manifest payload records about the
// machine that wrote the archive: the host it names and the server identity it carries.
// Both come from THE SAME payload, which is the point of returning them together rather
// than reading the manifest twice: on a location several hosts share, a hostname taken
// from one sidecar and an identity taken from another would describe a writer that never
// existed, and retention would be deciding a deletion on it.
//
// Either result may be "", independently, and "" always means "the payload does not say".
// It is never a match. The KEY=VALUE legacy form can only yield a hostname, because the
// pre-Go pipeline never wrote a server identity.
//
// The error tells "the payload names nobody" from "the payload is broken". A payload whose first non-space byte is
// a brace is JSON only, as in LoadManifest: a JSON error is returned (a *ManifestParseError)
// and the legacy reader is never tried on it. A legacy payload the scanner cannot read
// (a line above the scanner limit) is a *ManifestParseError too.
func OwnerFromManifestBytesStrict(data []byte) (hostname, serverID string, err error) {
	var manifest Manifest
	jsonErr := json.Unmarshal(data, &manifest)
	if jsonErr == nil {
		return strings.TrimSpace(manifest.Hostname), strings.TrimSpace(manifest.ServerID), nil
	}
	if IsJSONPayload(data) {
		return "", "", &ManifestParseError{detail: fmt.Sprintf("failed to parse manifest as JSON (%v)", jsonErr)}
	}

	var legacy Manifest
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	if err := parseLegacyMetadata(scanner, &legacy); err != nil {
		// A legacy payload that cannot be read is unusable, not empty: it is worded as
		// LoadManifest words it (the JSON error and the legacy one), so every path agrees.
		return "", "", &ManifestParseError{detail: fmt.Sprintf(
			"failed to parse manifest as JSON (%v) and legacy metadata (parse legacy metadata: %v)",
			jsonErr,
			err,
		)}
	}
	return strings.TrimSpace(legacy.Hostname), "", nil
}

// IsJSONPayload reports whether a manifest payload is JSON by its first non-space byte.
// Real legacy metadata files start with a KEY=VALUE line or a comment, never a brace.
func IsJSONPayload(data []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(data, " \t\r\n"), []byte("{"))
}

// loadLegacyManifest attempts to parse legacy Bash metadata files (KEY=VALUE format).
func loadLegacyManifest(manifestPath string, data []byte) (*Manifest, error) {
	// Legacy metadata exists only as sidecar files (*.tar.*.metadata)
	if !strings.HasSuffix(manifestPath, ".metadata") {
		return nil, fmt.Errorf("not a legacy metadata file")
	}

	archivePath := strings.TrimSuffix(manifestPath, ".metadata")
	info, err := os.Stat(archivePath)
	if err != nil {
		return nil, fmt.Errorf("cannot stat archive %s: %w", archivePath, err)
	}

	legacy := &Manifest{
		ArchivePath: archivePath,
		ArchiveSize: info.Size(),
		CreatedAt:   info.ModTime(),
	}

	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	if err := parseLegacyMetadata(scanner, legacy); err != nil {
		return nil, fmt.Errorf("parse legacy metadata: %w", err)
	}

	loadLegacyChecksum(archivePath, legacy)
	inferEncryptionMode(archivePath, legacy)

	return legacy, nil
}

func parseLegacyMetadata(scanner *bufio.Scanner, legacy *Manifest) error {
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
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
				if target != "" {
					if _, ok := seenTargets[target]; ok {
						continue
					}
					seenTargets[target] = struct{}{}
					legacy.ProxmoxTargets = append(legacy.ProxmoxTargets, target)
				}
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
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan legacy metadata: %w", err)
	}
	return nil
}

func loadLegacyChecksum(archivePath string, legacy *Manifest) {
	// Attempt to load checksum from legacy .sha256 file
	if shaData, err := safefs.ReadRegularCapped(archivePath+".sha256", maxChecksumFileBytes); err == nil {
		if checksum, parseErr := ParseChecksumData(shaData); parseErr == nil {
			legacy.SHA256 = checksum
		}
	}
}

func inferEncryptionMode(archivePath string, legacy *Manifest) {
	// Fallback: infer encryption from file extension if not specified in metadata
	if legacy.EncryptionMode == "" {
		// Get the actual archive path (remove .metadata suffix)
		actualArchivePath := strings.TrimSuffix(archivePath, ".metadata")
		if strings.HasSuffix(actualArchivePath, ".age") {
			legacy.EncryptionMode = "age"
		} else {
			legacy.EncryptionMode = "plain"
		}
	}
}
