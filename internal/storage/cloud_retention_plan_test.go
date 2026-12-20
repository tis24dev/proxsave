package storage

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/config"
)

// infoLines is what the operator sees of a pass: the INFO lines, without their time stamps.
func infoLines(logs string) []string {
	var out []string
	for line := range strings.SplitSeq(logs, "\n") {
		if _, rest, ok := strings.Cut(line, "] INFO "); ok {
			out = append(out, strings.TrimSpace(rest))
		}
	}
	return out
}

// The policy decides first and prints what it prints; the log count and the pass budget
// come after. What the operator sees, and in which order, does not depend on that: a pass
// with nothing to delete does not list the log folder at all, and one that deletes lists
// it after the policy's own lines.
func TestCloudRetentionVisibleLinesDoNotDependOnWhenTheLogsAreCounted(t *testing.T) {
	cases := []struct {
		name      string
		cfg       RetentionConfig
		wantLsf   int
		wantLines []string
	}{
		{"simple under the limit", RetentionConfig{Policy: "simple", MaxBackups: 5}, 1, nil},
		{"simple over the limit", RetentionConfig{Policy: "simple", MaxBackups: 1}, 2, []string{"Backups: 3, limit: 1", "Log folder not found: remote:logs"}},
		{"gfs", RetentionConfig{Policy: "gfs", Daily: 1, Weekly: 0, Monthly: 0, Yearly: 0}, 2, []string{"Log folder not found: remote:logs"}},
		// GFS always reaches the deletion, even with nothing to delete.
		{"gfs without deletions", RetentionConfig{Policy: "gfs", Daily: 10}, 2, []string{"Log folder not found: remote:logs"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{RcloneTimeoutOperation: 60, CloudBatchSize: 100, CloudLogPath: "remote:logs"}
			e := newBudgetEnv(t, cfg, 3, 0)
			inner := e.cs.execCommand
			lsf := 0
			e.cs.execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if args[0] == "lsf" {
					lsf++
					return []byte("directory not found"), errors.New("exit status 3")
				}
				return inner(ctx, name, args...)
			}
			if _, err := e.cs.ApplyRetention(context.Background(), tc.cfg); err != nil {
				t.Fatalf("ApplyRetention: %v", err)
			}
			// Under the limit the only listing is the orphan-log pass's own; a pass that
			// deletes counts the logs once more, before the orphan-log pass.
			if lsf != tc.wantLsf {
				t.Errorf("lsf ran %d times, want %d", lsf, tc.wantLsf)
			}
			if got := infoLines(e.logs.String()); !slices.Equal(got, tc.wantLines) {
				t.Errorf("INFO lines = %q, want %q", got, tc.wantLines)
			}
		})
	}
}

// thisRun is the archive of the run in progress, the oldest of the three of newBudgetEnv:
// retention never deletes it.
const thisRun = "node-backup-20241101-010000.tar.zst"

// The simple policy over a limit of 1 plans the two oldest; the oldest is the archive of
// this run, so it deletes the middle one. The GFS policy of one daily plans only the
// oldest: with that protected it deletes nothing, without it one archive. Of the three
// logs the lsf lists, one goes with each deleted archive.
var retentionPolicies = []struct {
	name             string
	cfg              RetentionConfig
	wantDeleted      int
	wantLogsDeleted  int // with no archive of this run to protect
	wantLogsRemained int
}{
	{"simple", RetentionConfig{Policy: "simple", MaxBackups: 1}, 1, 2, 1},
	{"gfs", RetentionConfig{Policy: "gfs", Daily: 1}, 0, 1, 2},
}

// The archive of the running backup is left out of the plan, whatever the policy says, and
// the DEBUG line that says so comes before the log count, as it did when the policy
// deleted by itself.
func TestCloudRetentionNeverDeletesTheArchiveOfThisRun(t *testing.T) {
	for _, tc := range retentionPolicies {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{RcloneTimeoutOperation: 60, CloudBatchSize: 100, CloudLogPath: "remote:logs"}
			e := newBudgetEnv(t, cfg, 3, 0)
			e.cs.thisRunArchive = thisRun
			inner := e.cs.execCommand
			e.cs.execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if args[0] == "lsf" {
					return []byte("directory not found"), errors.New("exit status 3")
				}
				return inner(ctx, name, args...)
			}
			deleted, err := e.cs.ApplyRetention(context.Background(), tc.cfg)
			if err != nil {
				t.Fatalf("ApplyRetention: %v", err)
			}
			if deleted != tc.wantDeleted {
				t.Errorf("deleted %d, want %d", deleted, tc.wantDeleted)
			}
			for _, f := range e.deleted {
				if strings.Contains(f, thisRun) {
					t.Errorf("the archive of this run was deleted: %s", f)
				}
			}
			out := e.logs.String()
			keep := strings.Index(out, "retention keeps "+thisRun+".bundle.tar: it is the archive of this run")
			folder := strings.Index(out, "Log folder not found: remote:logs")
			if keep < 0 || folder < 0 || keep > folder {
				t.Errorf("the keep line (at %d) must come before the log folder line (at %d):\n%s", keep, folder, out)
			}
		})
	}
}

// What the pass counted before deleting is what the summary reports after: the logs of
// the destination, the ones deleted with their archives, the ones left.
func TestCloudRetentionSummaryKeepsTheLogCount(t *testing.T) {
	for _, tc := range retentionPolicies {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{RcloneTimeoutOperation: 60, CloudBatchSize: 100, CloudLogPath: "remote:logs"}
			e := newBudgetEnv(t, cfg, 3, 0)
			inner := e.cs.execCommand
			e.cs.execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if args[0] == "lsf" {
					return []byte("backup-node-20241101-010000.log\nbackup-node-20241102-010000.log\nbackup-node-20241103-010000.log\n"), nil
				}
				return inner(ctx, name, args...)
			}
			if _, err := e.cs.ApplyRetention(context.Background(), tc.cfg); err != nil {
				t.Fatalf("ApplyRetention: %v", err)
			}
			sum := e.cs.LastRetentionSummary()
			if !sum.HasLogInfo || sum.LogsDeleted != tc.wantLogsDeleted || sum.LogsRemaining != tc.wantLogsRemained {
				t.Errorf("summary HasLogInfo=%v LogsDeleted=%d LogsRemaining=%d, want true, %d, %d",
					sum.HasLogInfo, sum.LogsDeleted, sum.LogsRemaining, tc.wantLogsDeleted, tc.wantLogsRemained)
			}
		})
	}
}
