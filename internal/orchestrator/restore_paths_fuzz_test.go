package orchestrator

import (
	"archive/tar"
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// TestExtract_RandomArchivesNeverWriteOutsideTheSelection runs the second barrier
// alone (no pre-write analysis) on random hostile archives: dot-dot names, host and
// archive symlinks, duplicate names, hardlinks, FIFOs and devices. Nothing may be
// created outside the selected categories or the root. Set PROXSAVE_FUZZ_N for a
// longer run and PROXSAVE_FUZZ_SEED to replay one.
func TestExtract_RandomArchivesNeverWriteOutsideTheSelection(t *testing.T) {
	n := 300
	if v, err := strconv.Atoi(os.Getenv("PROXSAVE_FUZZ_N")); err == nil && v > 0 {
		n = v
	}
	seed := int64(1)
	if v, err := strconv.ParseInt(os.Getenv("PROXSAVE_FUZZ_SEED"), 10, 64); err == nil {
		seed = v
	}
	rpUseRealFS(t)
	logger := logging.New(types.LogLevelError, false)
	logger.SetOutput(&strings.Builder{})
	cats := []Category{rpCustomCategory("sel", "./sel/", "./sel2/")}
	comps := []string{"sel", "sel2", "a", "b", "real", "h", "x", "unsel", "..", ".", "", "c", "secret"}
	types3 := []byte{tar.TypeReg, tar.TypeReg, tar.TypeDir, tar.TypeSymlink, tar.TypeSymlink, tar.TypeLink, tar.TypeFifo, tar.TypeChar, tar.TypeBlock}

	for i := 0; i < n; i++ {
		rng := rand.New(rand.NewSource(seed*1000003 + int64(i)))
		base, err := os.MkdirTemp("", "proxsave-fuzz-")
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(base, "root")
		for _, d := range []string{"sel/real", "unsel", "sel2"} {
			if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.RemoveAll(filepath.Join(root, "sel2"))
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		must(os.Symlink(filepath.Join(root, "sel"), filepath.Join(root, "sel2"))) // a host link joining two selected paths
		must(os.Symlink("real", filepath.Join(root, "sel", "h")))
		must(os.WriteFile(filepath.Join(root, "unsel", "secret"), []byte("secret"), 0o600))
		must(os.MkdirAll(filepath.Join(base, "outside"), 0o755))
		must(os.WriteFile(filepath.Join(base, "outside", "guard"), []byte("guard"), 0o600))

		randName := func() string {
			var parts []string
			if rng.Intn(10) < 7 {
				parts = append(parts, []string{"sel", "sel2"}[rng.Intn(2)])
			}
			for k := 1 + rng.Intn(4); k > 0; k-- {
				if rng.Intn(10) < 2 {
					parts = append(parts, "..")
					continue
				}
				parts = append(parts, comps[rng.Intn(len(comps))])
			}
			name := strings.TrimRight(strings.Join(parts, "/"), "/")
			if name == "" {
				name = "x"
			}
			switch rng.Intn(4) {
			case 0:
				return "./" + name
			case 1:
				return "/" + name
			}
			return name
		}
		var used []string
		pick := func() string {
			if len(used) > 0 && rng.Intn(10) < 5 {
				name := used[rng.Intn(len(used))]
				switch rng.Intn(4) {
				case 0: // the same place, spelled through the host link
					name = strings.Replace(name, "sel2/", "sel/", 1)
				case 1:
					name = strings.Replace(name, "sel/", "sel2/", 1)
				case 2: // something below it
					name += "/" + comps[rng.Intn(len(comps))]
				}
				if name = strings.TrimRight(name, "/"); name == "" {
					name = "x"
				}
				return name
			}
			name := randName()
			used = append(used, name)
			return name
		}
		var entries []rpEntry
		for k := 1 + rng.Intn(12); k > 0; k-- {
			e := rpEntry{name: pick(), typ: types3[rng.Intn(len(types3))], mode: 0o644}
			switch e.typ {
			case tar.TypeReg:
				e.body = "fuzz"
			case tar.TypeDir:
				e.mode = 0o755
			case tar.TypeSymlink:
				switch rng.Intn(4) {
				case 0:
					e.link = filepath.Join(root, "unsel")
				case 1:
					e.link = filepath.Join(root, "unsel", "secret")
				case 2:
					e.link = strings.Repeat("../", rng.Intn(4)) + comps[rng.Intn(len(comps))]
				default:
					e.link = randName()
				}
			case tar.TypeLink:
				e.link = pick()
				if rng.Intn(10) < 3 {
					e.link = []string{"unsel/secret", "sel/../unsel/secret", "sel2/h/../../unsel/secret"}[rng.Intn(3)]
				}
			}
			entries = append(entries, e)
		}

		archive := filepath.Join(base, "f.tar")
		must(os.WriteFile(archive, rpTarBytes(t, entries), 0o600))
		before := rpSnapshotTrees(t, filepath.Join(root, "unsel"), filepath.Join(base, "outside"), base)
		_, _ = extractSelectiveArchive(context.Background(), archive, root, cats, RestoreModeCustom, logger)
		after := rpSnapshotTrees(t, filepath.Join(root, "unsel"), filepath.Join(base, "outside"), base)
		_ = os.RemoveAll(base)
		if before != after {
			var desc []string
			for _, e := range entries {
				desc = append(desc, fmt.Sprintf("%q type=%q link=%q", e.name, string(rune(e.typ)), e.link))
			}
			t.Fatalf("iteration %d (seed %d) wrote outside the selection:\nbefore:\n%s\nafter:\n%s\nentries:\n%s", i, seed, before, after, strings.Join(desc, "\n"))
		}
	}
}

// rpSnapshotTrees describes everything that must not change: the unselected tree,
// the folder outside the root, and what sits beside the root.
func rpSnapshotTrees(t *testing.T, unsel, outside, base string) string {
	t.Helper()
	var lines []string
	for _, dir := range []string{unsel, outside} {
		lines = append(lines, rpSnapshot(t, dir)...)
	}
	if fi, err := os.Stat(filepath.Join(unsel, "secret")); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			lines = append(lines, fmt.Sprintf("secret links=%d", st.Nlink))
		}
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		lines = append(lines, "base/"+e.Name())
	}
	return strings.Join(lines, "\n")
}
