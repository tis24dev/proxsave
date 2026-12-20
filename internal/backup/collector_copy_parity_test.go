package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/types"
)

// parityGolden holds the staging tree the collector produced for parityFixture
// before the copy was hardened; it is regenerated only with PARITY_UPDATE=1.
const parityGolden = "testdata/collector_copy_parity.json"

type parityEntry struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	Mode   string `json:"mode"`
	Owner  string `json:"owner"`
	MtimeN int64  `json:"mtime_ns,omitempty"`
	AtimeN int64  `json:"atime_ns,omitempty"`
	Link   string `json:"link,omitempty"`
	SHA    string `json:"sha256,omitempty"`
	Size   int64  `json:"size"`
}

func parityOwner(st *syscall.Stat_t) string {
	if int(st.Uid) == os.Getuid() && int(st.Gid) == os.Getgid() {
		return "self"
	}
	return fmt.Sprintf("%d:%d", st.Uid, st.Gid)
}

// parityFixture builds a source tree with every kind of entry an honest host holds.
func parityFixture(t *testing.T, root string) {
	t.Helper()
	old := time.Date(2001, 2, 3, 4, 5, 6, 700, time.UTC)
	older := time.Date(1999, 12, 31, 23, 59, 58, 0, time.UTC)
	mk := func(rel string, mode os.FileMode) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write := func(rel, content string, mode os.FileMode, at, mt time.Time) {
		p := mk(rel, 0)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, mt); err != nil {
			t.Fatal(err)
		}
	}
	write("plain.txt", "plain\n", 0o644, old, old)
	write("private.key", "secret\n", 0o600, older, older)
	write("empty", "", 0o644, old, older)
	write("suid", "s\n", os.ModeSetuid|0o755, old, old)
	write("sgid", "g\n", os.ModeSetgid|0o755, old, old)
	write("sticky", "t\n", os.ModeSticky|0o644, old, old)
	write("all-special", "x\n", os.ModeSetuid|os.ModeSetgid|os.ModeSticky|0o777, old, old)
	write("ro", "r\n", 0o444, old, old)
	write("sub/deep/leaf.conf", "leaf\n", 0o640, older, old)
	write("with space.txt", "sp\n", 0o644, old, old)
	write("-dash", "d\n", 0o644, old, old)
	write("uni\u00e8\u4e2d.txt", "u\n", 0o644, old, old)
	write("new\nline", "n\n", 0o644, old, old)
	write(".hidden", "h\n", 0o600, old, old)
	write("big.bin", string(make([]byte, 300000)), 0o644, old, old)
	for rel, mode := range map[string]os.FileMode{
		"sub":              0o700,
		"sub/deep":         0o2755,
		"sticky.d":         os.ModeSticky | 0o777,
		"emptydir":         0o750,
		"emptydir/nested/": 0o755,
	} {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"rel.lnk":        "plain.txt",
		"abs.lnk":        "/etc/hostname",
		"dangling.lnk":   "nowhere/at/all",
		"dirlink.lnk":    "sub",
		"sub/up.lnk":     "../plain.txt",
		"loop.lnk":       "loop.lnk",
		"sub/escape.lnk": "../../../../../../../etc/passwd",
	} {
		if err := os.Symlink(target, mk(link, 0)); err != nil {
			t.Fatal(err)
		}
	}
}

func parityDump(t *testing.T, root string) []parityEntry {
	t.Helper()
	var out []parityEntry
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		e := parityEntry{Path: rel, Mode: info.Mode().String(), Owner: parityOwner(st), Size: info.Size()}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			e.Type = "symlink"
			e.Link, _ = os.Readlink(p)
			e.Mode = ""
		case info.IsDir():
			e.Type = "dir"
			e.Size = 0
		default:
			e.Type = "file"
			e.MtimeN = info.ModTime().UnixNano()
			e.AtimeN = time.Unix(st.Atim.Sec, st.Atim.Nsec).UnixNano()
			files = append(files, rel)
		}
		out = append(out, e)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Content is read last: reading moves atime.
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	for i := range out {
		if out[i].Type != "file" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, out[i].Path))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		out[i].SHA = hex.EncodeToString(sum[:])
	}
	_ = files
	return out
}

func TestCollectorCopyParityWithUnhardenedCollector(t *testing.T) {
	oldMask := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(oldMask) })

	base := t.TempDir()
	src := filepath.Join(base, "src")
	staging := filepath.Join(base, "staging")
	for _, d := range []string{src, staging} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	parityFixture(t, src)
	// The single-file copies read their own source: reading moves atime, and the
	// directory copy has already read every file of src.
	src2 := filepath.Join(base, "src2")
	if err := os.MkdirAll(src2, 0o755); err != nil {
		t.Fatal(err)
	}
	parityFixture(t, src2)

	c := NewCollector(newTestLogger(), GetDefaultCollectorConfig(), staging, types.ProxmoxVE, false)
	ctx := context.Background()
	if err := c.safeCopyDir(ctx, src, filepath.Join(staging, "tree"), "fixture"); err != nil {
		t.Fatalf("safeCopyDir: %v", err)
	}
	// The single-file entry point, for a file and for a symlink.
	for name, d := range map[string]string{"plain.txt": "single/plain.txt", "suid": "single/suid", "rel.lnk": "single/rel.lnk", "-dash": "single/-dash"} {
		if err := c.safeCopyFile(ctx, filepath.Join(src2, name), filepath.Join(staging, d), "single"); err != nil {
			t.Fatalf("safeCopyFile %s: %v", name, err)
		}
	}
	got := parityDump(t, staging)

	if os.Getenv("PARITY_UPDATE") == "1" {
		b, _ := json.MarshalIndent(got, "", " ")
		if err := os.WriteFile(parityGolden, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(parityGolden)
	if err != nil {
		t.Fatal(err)
	}
	var want []parityEntry
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("entries: got %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d differs:\n got  %+v\n want %+v", i, got[i], want[i])
		}
	}
}
