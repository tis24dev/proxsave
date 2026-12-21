package storage

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/types"
)

// resolveRetentionOwners fills in each candidate's Hostname and ServerID from its
// remote manifest so cloud retention can attribute a backup the same way the local
// and secondary locations do.
//
// List() deliberately does NOT do this: attributing costs one `rclone cat` per
// archive. Every caller that must know WHO owns a backup (retention, the statistics,
// the startup counts) comes here, and each manifest is read at most once per run:
// the answer is kept in ownerCache and reused, and dropped for the archives the run
// uploads or deletes.
//
// A manifest that is not there (rclone cat ends with status 3, or prints nothing, or names no
// host) leaves Hostname empty. backupOwnerHost then falls back to the host token the filename
// carries ("<host>-backup-<timestamp>"), so an archive without a manifest keeps rotating
// instead of accumulating; archives the management budget never reached degrade the same
// way. An archive whose name carries no parseable token is left alone rather than deleted on
// a guess, with no exception: a pre-Go "proxmox-backup-*" name attributes through its
// KEY=VALUE sidecar when one is readable, and is claimed by nobody when none is.
//
// Every other failure leaves the archive unattributable, and the name does not stand in for
// it: a manifest that was fetched and does not parse (a payload that opens with a brace and
// is not valid JSON), a cat that ends with any other status or does not start, and the
// budget ending during a cat or before an archive was reached. The first such archive, in listing order, is returned as an
// error and the caller (retention, stats) stops. A cancelled run is not a verdict on the
// manifest and degrades as before.
func (c *CloudStorage) resolveRetentionOwners(ctx context.Context, backups []*types.BackupMetadata) error {
	pending := make([]*types.BackupMetadata, 0, len(backups))
	for _, b := range backups {
		// A pre-filled Hostname is no longer a reason to skip: with two fields to
		// resolve, skipping on one of them would leave the identity empty and
		// silently disable the mechanism on this backend. See the secondary twin.
		if b == nil {
			continue
		}
		if hostname, serverID, ok := c.cachedOwner(b.BackupFile); ok {
			fillOwner(b, hostname, serverID)
			continue
		}
		pending = append(pending, b)
	}
	if len(pending) == 0 {
		return nil
	}

	// The run ctx is cancel-only; every archive costs one `rclone cat` and this
	// function waits on ALL of them, so an unfloored ctx let a single wedged cat
	// hang the unattended run forever. One shared management budget bounds the whole
	// attribution phase: archives left unresolved when it expires keep an empty
	// Hostname and degrade to the filename token, the documented fallback.
	ctx, cancel := c.boundManagementCtx(ctx)
	defer cancel()

	// One round trip per archive, so a large remote is worth parallelising. Bounded by
	// the same CLOUD_PARALLEL_MAX_JOBS the upload path uses, rather than a second knob:
	// both are round trips to the same remote and the operator already tuned that
	// number for it. Each goroutine writes only its own entry, so no lock is needed.
	//
	// NOTE: this deliberately does NOT skip archives whose filename token names another
	// host. The manifest is the authoritative owner and may say the backup is ours even
	// when the filename does not - skipping those would silently stop rotating them.
	workers := min(max(c.parallelJobs, 1), len(pending))

	var wg sync.WaitGroup
	sem := make(chan struct{}, workers)
	failures := make([]error, len(pending))
	for i, b := range pending {
		wg.Go(func() {
			// An archive the budget ended before its manifest was looked up is as unattributable
			// as one whose cat was cut short: the name does not stand in for it. A cancelled run
			// is not a verdict on the manifest and degrades as before.
			notReached := func() {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					failures[i] = &manifestUnusableError{
						text: fmt.Sprintf("manifest %s could not be read: %s", filepath.Base(b.BackupFile+remoteManifestSuffixes[0]), rcloneCause("", ctx.Err())),
						err:  ctx.Err(),
					}
				}
			}
			if ctx.Err() != nil {
				notReached()
				return
			}
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				notReached()
				return
			}
			hostname, serverID, err := c.remoteManifestOwner(ctx, b.BackupFile)
			if err != nil {
				failures[i] = err
				return
			}
			// A read cut short by the management budget is not an answer: it is not
			// kept, so a later caller reads the manifest again.
			if ctx.Err() == nil {
				c.storeOwner(b.BackupFile, hostname, serverID)
			}
			fillOwner(b, hostname, serverID)
		})
	}
	wg.Wait()
	// A manifest that is there and does not parse cannot be attributed, and the file name
	// does not stand in for it: the first one, in listing order, is returned.
	for _, err := range failures {
		if err != nil {
			return err
		}
	}
	return nil
}

// remoteOwner is what one archive's remote manifest says about its writer.
type remoteOwner struct {
	hostname string
	serverID string
}

// fillOwner writes the owner into an entry, only where nothing was resolved yet.
func fillOwner(b *types.BackupMetadata, hostname, serverID string) {
	if strings.TrimSpace(b.Hostname) == "" {
		b.Hostname = hostname
	}
	if strings.TrimSpace(b.ServerID) == "" {
		b.ServerID = serverID
	}
}

// cachedOwner returns what an earlier read of this archive's manifest found.
func (c *CloudStorage) cachedOwner(backupFile string) (hostname, serverID string, ok bool) {
	c.ownerMu.Lock()
	defer c.ownerMu.Unlock()
	owner, ok := c.ownerCache[strings.TrimSpace(backupFile)]
	return owner.hostname, owner.serverID, ok
}

// storeOwner keeps what this archive's manifest says, for the rest of the run.
func (c *CloudStorage) storeOwner(backupFile, hostname, serverID string) {
	c.ownerMu.Lock()
	defer c.ownerMu.Unlock()
	if c.ownerCache == nil {
		c.ownerCache = make(map[string]remoteOwner)
	}
	c.ownerCache[strings.TrimSpace(backupFile)] = remoteOwner{hostname: hostname, serverID: serverID}
}

// forgetOwners drops the cached manifest answers of archives the run is changing.
func (c *CloudStorage) forgetOwners(backupFiles ...string) {
	c.ownerMu.Lock()
	defer c.ownerMu.Unlock()
	for _, name := range backupFiles {
		delete(c.ownerCache, strings.TrimSpace(name))
	}
}

// remoteManifestSuffixes are the sidecar names an archive's manifest can carry,
// newest first. ".metadata" is what the uploader writes next to the archive;
// ".manifest.json" is the completion sidecar the verify step also accepts.
var remoteManifestSuffixes = []string{".metadata", ".manifest.json"}

// rcloneMissingExitCode is the status "rclone cat" ends with for an object or a directory
// that does not exist (measured with rclone v1.76.1; permission denied and an unreachable
// remote end with 1).
const rcloneMissingExitCode = 3

// rcloneManifestMissing reports whether a failed "rclone cat" says the manifest is not there.
func rcloneManifestMissing(err error) bool {
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	return ok && exitErr.ExitCode() == rcloneMissingExitCode
}

// remoteManifestOwner reads the archive's manifest off the remote and returns both
// facts it records about its writer: the host it names and the server identity it
// carries. Both are empty when nothing can be read. Bundles carry the manifest inside
// the tar, which would mean downloading the whole archive, so they are attributed
// only if a sidecar happens to sit beside them.
//
// The two values always come from THE SAME payload, and the suffix loop still stops
// at the first payload that names a host. It never merges a hostname read from
// .metadata with an identity read from .manifest.json: that would fabricate a writer
// no single run ever was, and retention would delete on it. Falling through only when
// a payload names no host preserves exactly the degradation this loop had before.
func (c *CloudStorage) remoteManifestOwner(ctx context.Context, filename string) (hostname, serverID string, err error) {
	rel := strings.TrimSpace(filename)
	if rel == "" {
		return "", "", nil
	}
	for _, suffix := range remoteManifestSuffixes {
		// Take the binary from buildRcloneArgs like every other call site, rather than
		// hardcoding "rclone": args[0] is whatever the backend resolved, and dropping
		// it would make attribution run a different executable than the rest of the
		// cloud path.
		args := append(c.buildRcloneArgs("cat"), c.remotePathFor(rel+suffix))
		out, err := c.exec(ctx, args[0], args[1:]...)
		if err != nil {
			c.logger.Debug("Cloud storage: cannot read manifest %s%s: %v", rel, suffix, err)
			// A manifest that is not there ends rclone with status 3 ("directory not found"):
			// try the next suffix, and the file name decides when none exists. A run that was
			// cancelled is not a verdict on the manifest either. Any other failure (another
			// status, a process that did not start, the budget ending during the cat) leaves
			// the archive unattributable, and the name does not stand in for it.
			if rcloneManifestMissing(err) || errors.Is(ctx.Err(), context.Canceled) {
				continue
			}
			return "", "", &manifestUnusableError{
				text: fmt.Sprintf("manifest %s could not be read: %s", filepath.Base(rel+suffix), rcloneCause(string(out.transcript()), err)),
				err:  err,
			}
		}
		// Both manifest forms are accepted here, through the same key precedence the
		// local and secondary paths reach via backup.LoadManifest. Reading only the
		// JSON form is how a shared remote root ended up with one host deleting
		// another host's pre-Go archive together with the KEY=VALUE sidecar that
		// named its owner.
		host, id, parseErr := backup.OwnerFromManifestBytesStrict(out.stdout)
		if parseErr != nil {
			unusable := unusableManifest(rel+suffix, parseErr)
			var detail *manifestUnusableError
			if errors.As(unusable, &detail) && detail.detail != "" {
				c.logger.Debug("Cloud storage: owner lookup - %s%s: %s", rel, suffix, detail.detail)
			}
			return "", "", unusable
		}
		if host != "" {
			return host, id, nil
		}
		c.logger.Debug("Cloud storage: manifest %s%s names no host", rel, suffix)
	}
	c.logger.Debug("Cloud storage: no readable manifest for %s; retention will not consider it", rel)
	return "", "", nil
}
