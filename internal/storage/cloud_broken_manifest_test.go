package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

const brokenOldest = "pve-backup-20250101-100000"

func newBrokenManifestCloud(t *testing.T, out *bytes.Buffer, calls *[]commandCall) *CloudStorage {
	t.Helper()
	return newBrokenManifestCloudBody(t, out, calls, `{"hostname":"other"`)
}

func newBrokenManifestCloudBody(t *testing.T, out *bytes.Buffer, calls *[]commandCall, body string) *CloudStorage {
	t.Helper()
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(out)
	cs, err := NewCloudStorage(&config.Config{CloudEnabled: true, CloudRemote: "gdrive"}, logger, "pve")
	if err != nil {
		t.Fatal(err)
	}
	listing := "" +
		"      100 2025-01-03 10:00:00.000000000 pve-backup-20250103-100000.tar.zst\n" +
		"       10 2025-01-03 10:00:00.000000000 pve-backup-20250103-100000.tar.zst.sha256\n" +
		"      100 2025-01-02 10:00:00.000000000 pve-backup-20250102-100000.tar.zst\n" +
		"       10 2025-01-02 10:00:00.000000000 pve-backup-20250102-100000.tar.zst.sha256\n" +
		"      100 2025-01-01 10:00:00.000000000 " + brokenOldest + ".tar.zst\n" +
		"       10 2025-01-01 10:00:00.000000000 " + brokenOldest + ".tar.zst.sha256\n"
	cs.execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		*calls = append(*calls, commandCall{name: name, args: append([]string(nil), args...)})
		if slices.Contains(args, "lsl") {
			return []byte(listing), nil
		}
		// The oldest archive's manifest is truncated JSON naming another host; the others
		// have none that can be read.
		if args[0] == "cat" && strings.Contains(args[len(args)-1], brokenOldest+".tar.zst.metadata") {
			return []byte(body), nil
		}
		return nil, nil
	}
	return cs
}

// A legacy manifest with a line the scanner cannot read is as unusable as a truncated JSON
// one: the host it names is not lost to the file name, and the pass deletes nothing.
func TestCloudRetentionStopsOnALegacyManifestWithAnOverlongLine(t *testing.T) {
	for name, body := range map[string]string{
		"line after":  "HOSTNAME=other\n" + strings.Repeat("x", 70000) + "\n",
		"line before": strings.Repeat("x", 70000) + "\nHOSTNAME=other\n",
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			var calls []commandCall
			cs := newBrokenManifestCloudBody(t, &out, &calls, body)
			deleted, err := cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
			want := "manifest " + brokenOldest + ".tar.zst.metadata could not be parsed"
			if err == nil || deleted != 0 || ErrorCause(err) != want {
				t.Fatalf("ApplyRetention = %d, %v (cause %q); want nothing deleted and %q", deleted, err, ErrorCause(err), want)
			}
			for _, call := range calls {
				if strings.Contains(strings.Join(call.args, " "), "delete") {
					t.Fatalf("a delete was issued: %+v", call)
				}
			}
			if !strings.Contains(out.String(), "  List failed: "+want) {
				t.Fatalf("the List failed line is missing:\n%s", out.String())
			}
		})
	}
}

// Cloud retention attributes by the file name only when the manifest is not there. A
// truncated JSON manifest naming another host on the oldest archive stops the pass.
func TestCloudRetentionDeletesNothingItCannotAttribute(t *testing.T) {
	var out bytes.Buffer
	var calls []commandCall
	cs := newBrokenManifestCloud(t, &out, &calls)

	deleted, err := cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err == nil || deleted != 0 {
		t.Fatalf("ApplyRetention = %d, %v; want nothing deleted and the failure", deleted, err)
	}
	want := "manifest " + brokenOldest + ".tar.zst.metadata could not be parsed"
	if got := ErrorCause(err); got != want {
		t.Fatalf("cause = %q, want %q", got, want)
	}
	for _, call := range calls {
		if strings.Contains(strings.Join(call.args, " "), "delete") {
			t.Fatalf("a delete was issued: %+v", call)
		}
	}
	if !strings.Contains(out.String(), "  List failed: "+want) {
		t.Fatalf("the List failed line is missing:\n%s", out.String())
	}
	if detail, line := strings.Index(out.String(), "failed to parse manifest as JSON"), strings.Index(out.String(), "  List failed: "); detail < 0 || detail > line {
		t.Fatalf("the parser detail must be a DEBUG line before the visible one:\n%s", out.String())
	}
	t.Logf("captured:\n%s", out.String())

	if stats, err := cs.GetStats(context.Background()); stats != nil || ErrorCause(err) != want {
		t.Fatalf("GetStats = %v, %v; want the same cause", stats, err)
	}
}

// cloudCatFixture is three archives of this host whose manifests are read with "rclone cat":
// cat decides, per call, what the read of the oldest archive's manifest does.
func cloudCatFixture(t *testing.T, bundles bool, cat func(ctx context.Context, path string) ([]byte, error)) (*CloudStorage, *bytes.Buffer, *[]string) {
	t.Helper()
	var out bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&out)
	cs, err := NewCloudStorage(&config.Config{CloudEnabled: true, CloudRemote: "gdrive", BundleAssociatedFiles: bundles}, logger, "pve")
	if err != nil {
		t.Fatal(err)
	}
	suffix := ".tar.zst"
	if bundles {
		suffix = ".tar.zst.bundle.tar"
	}
	listing := "" +
		"      100 2025-01-03 10:00:00.000000000 pve-backup-20250103-100000" + suffix + "\n" +
		"      100 2025-01-02 10:00:00.000000000 pve-backup-20250102-100000" + suffix + "\n" +
		"      100 2025-01-01 10:00:00.000000000 " + brokenOldest + suffix + "\n"
	if !bundles { // the completion sidecar retention requires of a plain archive
		listing += "       10 2025-01-03 10:00:00.000000000 pve-backup-20250103-100000.tar.zst.sha256\n" +
			"       10 2025-01-02 10:00:00.000000000 pve-backup-20250102-100000.tar.zst.sha256\n" +
			"       10 2025-01-01 10:00:00.000000000 " + brokenOldest + ".tar.zst.sha256\n"
	}
	var deletes []string
	cs.execCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch args[0] {
		case "lsl":
			return []byte(listing), nil
		case "cat":
			return cat(ctx, args[len(args)-1])
		case "deletefile":
			deletes = append(deletes, args[len(args)-1])
		}
		return nil, nil
	}
	return cs, &out, &deletes
}

func isOldestManifest(path string) bool { return strings.Contains(path, brokenOldest) }

// Any failure of "rclone cat" other than "not there" leaves the archive unattributable: the name
// does not stand in for the manifest, and nothing is deleted.
func TestCloudRetentionStopsWhenTheManifestCannotBeRead(t *testing.T) {
	rcloneLine := "2025/01/01 10:00:00 ERROR : x.metadata: failed to open file: permission denied"
	cases := []struct {
		name string
		cat  func(ctx context.Context, path string) ([]byte, error)
		want string
	}{
		{"exit 1", func(ctx context.Context, path string) ([]byte, error) {
			if isOldestManifest(path) {
				return []byte(rcloneLine), rcloneExit(1)
			}
			return nil, rcloneExit(3)
		}, "manifest " + brokenOldest + ".tar.zst.metadata could not be read: ERROR : x.metadata: failed to open file: permission denied"},
		{"process did not start", func(ctx context.Context, path string) ([]byte, error) {
			if isOldestManifest(path) {
				return nil, errors.New("fork/exec rclone: no such file or directory")
			}
			return nil, rcloneExit(3)
		}, "manifest " + brokenOldest + ".tar.zst.metadata could not be read: fork/exec rclone: no such file or directory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs, out, deletes := cloudCatFixture(t, false, tc.cat)
			deleted, err := cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
			if err == nil || deleted != 0 || len(*deletes) != 0 {
				t.Fatalf("ApplyRetention = %d, %v, deletes %v; want nothing deleted and the failure", deleted, err, *deletes)
			}
			if got := ErrorCause(err); got != tc.want {
				t.Fatalf("cause = %q, want %q", got, tc.want)
			}
			if !strings.Contains(out.String(), "  List failed: "+tc.want) {
				t.Fatalf("the List failed line is missing:\n%s", out.String())
			}
			t.Logf("captured: %s", ErrorCause(err))
		})
	}
}

// The budget ending during a cat is a failure too, not a manifest that is not there.
func TestCloudRetentionStopsWhenTheBudgetEndsDuringTheManifestRead(t *testing.T) {
	cs, _, deletes := cloudCatFixture(t, false, func(ctx context.Context, path string) ([]byte, error) {
		if isOldestManifest(path) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, rcloneExit(3)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	deleted, err := cs.ApplyRetention(ctx, RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err == nil || deleted != 0 || len(*deletes) != 0 {
		t.Fatalf("ApplyRetention = %d, %v, deletes %v; want nothing deleted and the failure", deleted, err, *deletes)
	}
	// The first archive in listing order that the deadline cut short is the one named.
	if cause := ErrorCause(err); !strings.HasPrefix(cause, "manifest pve-backup-") || !strings.HasSuffix(cause, ".tar.zst.metadata could not be read: context deadline exceeded") {
		t.Fatalf("cause = %q", cause)
	}
	t.Logf("captured: %s", ErrorCause(err))
}

// A manifest that is not there (status 3 on every suffix, or no output) is attributed by the name.
func TestCloudRetentionAttributesByNameWhenTheManifestIsNotThere(t *testing.T) {
	cases := map[string]func(ctx context.Context, path string) ([]byte, error){
		"status 3": func(ctx context.Context, path string) ([]byte, error) { return nil, rcloneExit(3) },
		"empty":    func(ctx context.Context, path string) ([]byte, error) { return nil, nil },
	}
	for name, cat := range cases {
		for _, bundles := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bundles=%t", name, bundles), func(t *testing.T) {
				cs, _, deletes := cloudCatFixture(t, bundles, cat)
				deleted, err := cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
				if err != nil || deleted != 2 || len(*deletes) < 2 {
					t.Fatalf("ApplyRetention = %d, %v, deletes %v; want the two surplus archives deleted by name", deleted, err, *deletes)
				}
			})
		}
	}
}

// The budget ending anywhere during the attribution stops it: the archives it never reached are
// as unattributable as the one whose cat it cut short, and are not deleted by their names.
func TestCloudRetentionStopsWhenTheBudgetEndsBeforeTheOldestManifestIsReached(t *testing.T) {
	var firstCat sync.Once
	cs, _, deletes := cloudCatFixture(t, false, func(ctx context.Context, path string) ([]byte, error) {
		firstCat.Do(func() { <-ctx.Done() }) // the first cat uses up the budget
		return nil, rcloneExit(3)
	})
	cs.config.RcloneTimeoutOperation = 1 // a one second management budget, the caller's ctx has none
	cs.parallelJobs = 1

	deleted, err := cs.ApplyRetention(context.Background(), RetentionConfig{Policy: "simple", MaxBackups: 1})
	if err == nil || deleted != 0 || len(*deletes) != 0 {
		t.Fatalf("ApplyRetention = %d, %v, deletes %v; want nothing deleted and the failure", deleted, err, *deletes)
	}
	cause := ErrorCause(err)
	if !strings.HasPrefix(cause, "manifest pve-backup-") || !strings.HasSuffix(cause, ".tar.zst.metadata could not be read: context deadline exceeded") {
		t.Fatalf("cause = %q", cause)
	}
	t.Logf("captured: %s", cause)
}

// An already expired deadline before the attribution started leaves every archive unreached:
// none is attributed by its name.
func TestCloudExpiredParentDeadline(t *testing.T) {
	cs, _, deletes := cloudCatFixture(t, false, func(ctx context.Context, path string) ([]byte, error) {
		return nil, rcloneExit(3)
	})
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	// One archive, many times: with the semaphore free and the context done, a select picks
	// either branch at random, so only a check made before it fails every time.
	for i := range 40 {
		err := cs.resolveRetentionOwners(ctx, []*types.BackupMetadata{{BackupFile: "pve-backup-20250101-100000.tar.zst"}})
		if err == nil || !strings.HasSuffix(ErrorCause(err), ".tar.zst.metadata could not be read: context deadline exceeded") || len(*deletes) != 0 {
			t.Fatalf("run %d: resolveRetentionOwners = %v, deletes %v; want the deadline error", i, err, *deletes)
		}
	}
}

// A cancelled run is not a verdict on any manifest: the names decide, as before, whether the run
// was cancelled before the attribution or during a cat.
func TestCloudCancelledRunDegradesToTheName(t *testing.T) {
	archives := func() []*types.BackupMetadata {
		return []*types.BackupMetadata{
			{BackupFile: "pve-backup-20250102-100000.tar.zst"},
			{BackupFile: "pve-backup-20250101-100000.tar.zst"},
		}
	}
	t.Run("before", func(t *testing.T) {
		cs, _, _ := cloudCatFixture(t, false, func(ctx context.Context, path string) ([]byte, error) { return nil, rcloneExit(3) })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := cs.resolveRetentionOwners(ctx, archives()); err != nil {
			t.Fatalf("resolveRetentionOwners on a cancelled run = %v, want nil", err)
		}
	})
	t.Run("during a cat", func(t *testing.T) {
		cs, _, _ := cloudCatFixture(t, false, func(ctx context.Context, path string) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		cs.parallelJobs = 1
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)
		defer cancel()
		if err := cs.resolveRetentionOwners(ctx, archives()); err != nil {
			t.Fatalf("resolveRetentionOwners on a run cancelled during a cat = %v, want nil", err)
		}
	})
}
