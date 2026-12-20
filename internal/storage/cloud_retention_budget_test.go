package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

type budgetEnv struct {
	cs      *CloudStorage
	logs    *bytes.Buffer
	mu      sync.Mutex
	deleted []string
	sleeps  []time.Duration
}

// newBudgetEnv is a cloud destination holding n bundles of node, oldest 20241101, whose
// deletefile takes perDelete (and stops when its context is done).
func newBudgetEnv(t *testing.T, cfg *config.Config, n int, perDelete time.Duration) *budgetEnv {
	t.Helper()
	cfg.CloudEnabled, cfg.CloudRemote, cfg.BundleAssociatedFiles = true, "remote", true
	logs := &bytes.Buffer{}
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(logs)
	cs, err := NewCloudStorage(cfg, logger, "")
	if err != nil {
		t.Fatal(err)
	}
	cs.hostname, cs.hostAliases = "node", nil
	e := &budgetEnv{cs: cs, logs: logs}
	var listing strings.Builder
	for i := n; i >= 1; i-- {
		fmt.Fprintf(&listing, "4 2024-11-%02d 01:00:00 node-backup-202411%02d-010000.tar.zst.bundle.tar\n", i, i)
	}
	cs.sleep = func(d time.Duration) {
		e.mu.Lock()
		e.sleeps = append(e.sleeps, d)
		e.mu.Unlock()
		time.Sleep(min(d, 1500*time.Millisecond))
	}
	cs.execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch args[0] {
		case "lsl":
			return []byte(listing.String()), nil
		case "cat":
			return []byte(`{"hostname":"node"}`), nil
		case "deletefile":
			select {
			case <-time.After(perDelete):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			e.mu.Lock()
			e.deleted = append(e.deleted, args[len(args)-1])
			e.mu.Unlock()
		}
		return nil, nil
	}
	return e
}

func (e *budgetEnv) stopLines() int {
	return strings.Count(e.logs.String(), "  Deletion stopped after ")
}

// One budget of RCLONE_TIMEOUT_OPERATION covers the whole pass: what does not fit is left
// for the next backup, the INFO line says so once, and the pass is not an error.
func TestCloudRetentionPassHasOneBudget(t *testing.T) {
	e := newBudgetEnv(t, &config.Config{RcloneTimeoutOperation: 1, CloudBatchSize: 100}, 6, 400*time.Millisecond)
	start := time.Now()
	deleted, err := e.cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err != nil {
		t.Fatalf("ApplyRetention: %v", err)
	}
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Fatalf("the pass took %s with a budget of 1s", d)
	}
	if deleted < 1 || deleted >= 5 {
		t.Fatalf("deleted %d of 5, want some but not all", deleted)
	}
	if !strings.Contains(e.logs.String(), "INFO") || !strings.Contains(e.logs.String(), "  Deletion stopped after 1s, the rest at the next backup\n") {
		t.Fatalf("the INFO line is missing:\n%s", e.logs.String())
	}
	if n := e.stopLines(); n != 1 {
		t.Fatalf("the line appeared %d times", n)
	}
	sum := e.cs.LastRetentionSummary()
	if sum.Planned != 5 || sum.BackupsDeleted != deleted || sum.NotDeleted != 5-deleted {
		t.Fatalf("summary planned=%d deleted=%d notDeleted=%d, want 5, %d, %d", sum.Planned, sum.BackupsDeleted, sum.NotDeleted, deleted, 5-deleted)
	}
	// Oldest first: what was deleted is the oldest.
	for i, f := range e.deleted {
		want := fmt.Sprintf("node-backup-202411%02d-010000.tar.zst.bundle.tar", i+1)
		if !strings.HasSuffix(f, want) {
			t.Fatalf("deleted[%d] = %s, want ...%s", i, f, want)
		}
	}
}

func TestCloudRetentionPassWithoutALimitIsUnchanged(t *testing.T) {
	e := newBudgetEnv(t, &config.Config{RcloneTimeoutOperation: 0, CloudBatchSize: 100}, 6, 400*time.Millisecond)
	deleted, err := e.cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err != nil || deleted != 5 {
		t.Fatalf("deleted %d, err %v; RCLONE_TIMEOUT_OPERATION=0 is no limit", deleted, err)
	}
	if e.stopLines() != 0 {
		t.Fatal("unexpected stop line")
	}
}

// The pass budget applies under a run deadline too (the daemon's MAX_RUN_DURATION): the
// earlier of the two wins. A budget shorter than the deadline is the approved stop.
func TestCloudRetentionPassBudgetAppliesUnderARunDeadline(t *testing.T) {
	e := newBudgetEnv(t, &config.Config{RcloneTimeoutOperation: 1, CloudBatchSize: 100}, 6, 400*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	deleted, err := e.cs.ApplyRetention(ctx, RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err != nil || deleted < 1 || deleted >= 5 {
		t.Fatalf("deleted %d, err %v; the budget must stop the pass", deleted, err)
	}
	if e.stopLines() != 1 {
		t.Fatalf("stop lines = %d", e.stopLines())
	}
}

// A run deadline earlier than the budget ends the pass as before: an error, no stop line.
func TestCloudRetentionRunDeadlineEarlierThanTheBudgetKeepsItsBehaviour(t *testing.T) {
	e := newBudgetEnv(t, &config.Config{RcloneTimeoutOperation: 60, CloudBatchSize: 100}, 6, 400*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	_, err := e.cs.ApplyRetention(ctx, RetentionConfig{Policy: "simple", MaxBackups: 1})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the run deadline", err)
	}
	if e.stopLines() != 0 {
		t.Fatal("the run deadline is not the budget")
	}
}

// The pauses between batches are part of the budget: a pause never runs past it.
func TestCloudRetentionBatchPausesCountInTheBudget(t *testing.T) {
	e := newBudgetEnv(t, &config.Config{RcloneTimeoutOperation: 1, CloudBatchSize: 1, CloudBatchPause: 30}, 6, time.Millisecond)
	deleted, err := e.cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err != nil {
		t.Fatal(err)
	}
	if deleted < 1 || deleted >= 5 {
		t.Fatalf("deleted %d, want the budget to stop the pass", deleted)
	}
	for _, d := range e.sleeps {
		if d > time.Second {
			t.Fatalf("a pause of %s ran past the 1s budget", d)
		}
	}
	if e.stopLines() != 1 {
		t.Fatalf("stop lines = %d", e.stopLines())
	}
}

// The orphan-log cleanup of the pass draws on the same budget, and running out of it
// there is no error either.
func TestCloudRetentionOrphanLogsShareTheBudget(t *testing.T) {
	cfg := &config.Config{RcloneTimeoutOperation: 1, CloudBatchSize: 100, CloudLogPath: "remote:logs"}
	e := newBudgetEnv(t, cfg, 3, 600*time.Millisecond)
	inner := e.cs.execCommand
	e.cs.execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if args[0] == "lsf" {
			<-ctx.Done() // a log folder that never answers
			return nil, ctx.Err()
		}
		return inner(ctx, name, args...)
	}
	start := time.Now()
	_, err := e.cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 2})
	if err != nil {
		t.Fatalf("ApplyRetention: %v", err)
	}
	if d := time.Since(start); d > 1400*time.Millisecond {
		t.Fatalf("the pass took %s: the log cleanup got a budget of its own", d)
	}
	if e.stopLines() != 1 {
		t.Fatalf("stop lines = %d, want 1:\n%s", e.stopLines(), e.logs.String())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("the pass reported the budget as an error")
	}
}

// A cancelled run is still an error and still stops at once.
func TestCloudRetentionCancelledRunIsStillAnError(t *testing.T) {
	e := newBudgetEnv(t, &config.Config{RcloneTimeoutOperation: 60, CloudBatchSize: 100}, 6, 300*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(400 * time.Millisecond); cancel() }()
	_, err := e.cs.ApplyRetention(ctx, RetentionConfig{Policy: "simple", MaxBackups: 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if e.stopLines() != 0 {
		t.Fatal("a cancel is not the budget")
	}
}
