package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
)

// openGate lets a test hold the open of a copy source. osOpen is wrapped once, here, so no
// test has to swap it while an abandoned open is still running.
var openGate atomic.Pointer[chan struct{}]

func init() {
	inner := osOpen
	osOpen = func(name string) (*os.File, error) {
		if gate := openGate.Load(); gate != nil {
			<-*gate
		}
		return inner(name)
	}
}

// The open of a copy source can wait for a lease to break (safefs.OpenRegularVia): that
// wait is bounded by FS_IO_TIMEOUT and by the context, like every other probe.
func TestSafeCopyFileBoundsTheOpenByFSIOTimeoutAndContext(t *testing.T) {
	setup := func(t *testing.T, timeoutSec int) (nofollowEnv, string) {
		e := newNofollowEnv(t)
		e.c.config.FsIoTimeoutSeconds = timeoutSec
		src := filepath.Join(e.src, "a.log")
		e.write(t, src, "data\n", 0o644)
		release := make(chan struct{})
		openGate.Store(&release)
		t.Cleanup(func() { openGate.Store(nil); close(release) })
		return e, src
	}

	t.Run("timeout", func(t *testing.T) {
		e, src := setup(t, 1)
		start := time.Now()
		err := e.c.safeCopyFile(context.Background(), src, filepath.Join(e.staging, "a.log"), "lease")
		if !errors.Is(err, safefs.ErrTimeout) {
			t.Fatalf("err = %v, want a timeout", err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("returned after %s", d)
		}
	})

	t.Run("context", func(t *testing.T) {
		e, src := setup(t, 60)
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(200 * time.Millisecond); cancel() }()
		start := time.Now()
		err := e.c.safeCopyFile(ctx, src, filepath.Join(e.staging, "a.log"), "lease")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("returned after %s", d)
		}
	})
}
