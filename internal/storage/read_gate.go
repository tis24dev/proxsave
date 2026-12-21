package storage

import (
	"errors"
	"os"
	"sync"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/safefs"
)

// loadSidecarManifest reads a .metadata sidecar of a listed archive; a variable so a
// test can make the read hang.
var loadSidecarManifest = backup.LoadManifest

// readBundleManifest reads the manifest inside a listed bundle; a variable so a test can
// make the read hang.
var readBundleManifest = manifestFromBundle

// errReadsStopped is why a manifest was not read: an earlier read of this location was
// abandoned in the run.
var errReadsStopped = errors.New("an earlier read of this location was abandoned")

// readGate keeps the best-effort manifest reads of ONE location from piling up. A read
// the bound abandons leaves its worker parked on a slot of the process-wide limiter the
// primary path's checks need, until the kernel call returns, which on a dead share can
// be never. After the first abandoned read the location is not read again in the run
// (which also means a path that hung once is not tried again), so a location holds at
// most one slot. The zero value is open, and so is a nil gate.
type readGate struct {
	mu      sync.Mutex
	stopped bool
	// listErr is the abandoned archive stat that stopped the listing of this
	// location. It is a state of its own: a hung sidecar closes the manifest gate
	// above, never this one, because a sidecar read does not park a stat of the
	// listing.
	listErr error
}

// open reports whether this location may still be read.
func (g *readGate) open() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.stopped
}

// note closes the gate when err is a read abandoned by its time bound. A cancelled
// context is the run ending, not a share that stopped answering.
func (g *readGate) note(err error) {
	if g == nil || err == nil || !errors.Is(err, safefs.ErrTimeout) {
		return
	}
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()
}

// noteListing records err as the reason the listing of this location stopped, when
// err is a stat abandoned by its time bound. The first one is kept. A cancelled context
// is the run ending, not a path that stopped answering, and the listing checks it itself.
func (g *readGate) noteListing(err error) {
	if g == nil || err == nil || !errors.Is(err, safefs.ErrTimeout) {
		return
	}
	g.mu.Lock()
	if g.listErr == nil {
		g.listErr = err
	}
	g.mu.Unlock()
}

// listingStopped returns the error that stopped the listing of this location, nil
// while it may still run. A listing that returns it does not stat the archives again,
// so one dead path holds at most one worker of the shared limiter, as the manifest
// gate does for the reads.
func (g *readGate) listingStopped() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.listErr
}

// plantedBackupName reports whether a listed entry of a backup location is something no
// backup is: a FIFO, a device or a socket (a symlink is judged by what it leads to,
// because the listing stats it). A directory is not in this set: it cannot block a read,
// and retention already treats one under an archive name as an archive it cannot remove.
func plantedBackupName(mode os.FileMode) bool {
	return !mode.IsRegular() && !mode.IsDir()
}
