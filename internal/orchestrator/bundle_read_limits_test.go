package orchestrator

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// tarBlock is one 512-byte ustar header written by hand: archive/tar's Writer refuses the
// records a sparse entry needs.
func tarBlock(name string, typeflag byte, size int64) []byte {
	block := make([]byte, 512)
	copy(block[0:100], name)
	copy(block[100:108], "0000640\x00")
	copy(block[108:116], "0000000\x00")
	copy(block[116:124], "0000000\x00")
	copy(block[124:136], fmt.Sprintf("%011o\x00", size))
	copy(block[136:148], "00000000000\x00")
	block[156] = typeflag
	copy(block[257:265], "ustar\x0000")
	for i := 148; i < 156; i++ {
		block[i] = ' '
	}
	sum := 0
	for _, b := range block {
		sum += int(b)
	}
	copy(block[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return block
}

func paxRecord(key, value string) string {
	rest := fmt.Sprintf(" %s=%s\n", key, value)
	n := len(rest)
	for {
		prefix := fmt.Sprint(n)
		if len(prefix)+len(rest) == n {
			return prefix + rest
		}
		n = len(prefix) + len(rest)
	}
}

func padBlock(data []byte) []byte {
	if rem := len(data) % 512; rem != 0 {
		data = append(data, make([]byte, 512-rem)...)
	}
	return data
}

// paxSparseBundle is a bundle whose first entry is a PAX GNU.sparse 1.0 file: 512
// physical bytes (an empty sparse map) that archive/tar serves as realSize zeros.
func paxSparseBundle(t *testing.T, name string, realSize int64, more ...func(*tar.Writer)) string {
	t.Helper()
	recs := paxRecord("GNU.sparse.major", "1") + paxRecord("GNU.sparse.minor", "0") +
		paxRecord("GNU.sparse.name", name) + paxRecord("GNU.sparse.realsize", fmt.Sprint(realSize))
	var buf bytes.Buffer
	buf.Write(tarBlock("PaxHeaders/"+name, 'x', int64(len(recs))))
	buf.Write(padBlock([]byte(recs)))
	buf.Write(tarBlock(name, '0', 512))
	buf.Write(padBlock([]byte("0\n")))
	if len(more) > 0 {
		var rest bytes.Buffer
		tw := tar.NewWriter(&rest)
		for _, fn := range more {
			fn(tw)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		buf.Write(rest.Bytes())
	} else {
		buf.Write(make([]byte, 1024))
	}
	path := filepath.Join(t.TempDir(), "x.bundle.tar")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// gnuSparseEntry is a GNU typeflag S entry with no data and a logical size of realSize.
func gnuSparseEntry(t *testing.T, buf *bytes.Buffer, name string, realSize int64) {
	t.Helper()
	var one bytes.Buffer
	tw := tar.NewWriter(&one)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o640, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}
	block := append([]byte(nil), one.Bytes()[:512]...)
	block[156] = 'S'
	copy(block[257:265], "ustar  \x00")
	copy(block[483:495], fmt.Sprintf("%011o\x00", realSize))
	for i := 148; i < 156; i++ {
		block[i] = ' '
	}
	sum := 0
	for _, b := range block {
		sum += int(b)
	}
	copy(block[148:156], fmt.Sprintf("%06o\x00 ", sum))
	buf.Write(block)
}

func writeBundleFile(t *testing.T, build func(tw *tar.Writer)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.bundle.tar")
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	build(tw)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func gnuSparseBundle(t *testing.T, name string, realSize int64, more ...func(*tar.Writer)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.bundle.tar")
	var buf bytes.Buffer
	gnuSparseEntry(t, &buf, name, realSize)
	if len(more) > 0 {
		var rest bytes.Buffer
		tw := tar.NewWriter(&rest)
		for _, fn := range more {
			fn(tw)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		buf.Write(rest.Bytes())
	} else {
		buf.Write(make([]byte, 1024))
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func regEntry(t *testing.T, tw *tar.Writer, name string, data []byte) {
	t.Helper()
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o640, Typeflag: tar.TypeReg, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
}

func quietLogger() *logging.Logger {
	l := logging.New(types.LogLevelError, false)
	l.SetOutput(io.Discard)
	return l
}

// The tar reader really serves the two sparse forms at their logical size: the premise
// of the findings, and of the tests below.
func TestSparseBundleHelpersProduceLogicalSizes(t *testing.T) {
	pax := paxSparseBundle(t, "x.metadata", 64<<20)
	for name, path := range map[string]string{"pax": pax, "gnu": gnuSparseBundle(t, "x.metadata", 64<<20)} {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		hdr, err := tar.NewReader(f).Next()
		_ = f.Close()
		if err != nil || hdr.Size != 64<<20 {
			t.Fatalf("%s: size %v err %v", name, hdr, err)
		}
	}
}

func TestInspectBundleManifestRefusesWhatABundleNeverHolds(t *testing.T) {
	cases := map[string]string{
		"pax sparse": paxSparseBundle(t, "x.metadata", 64<<20),
		"gnu sparse": gnuSparseBundle(t, "x.metadata", 64<<20),
		"above cap": writeBundleFile(t, func(tw *tar.Writer) {
			regEntry(t, tw, "x.metadata", append(bytes.Repeat([]byte(" "), 2<<20), []byte(`{"hostname":"h"}`)...))
		}),
		"symlink": writeBundleFile(t, func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "x.metadata", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
		}),
		"sparse then": paxSparseBundle(t, "a.tar.xz", 64<<20, func(tw *tar.Writer) {
			regEntry(t, tw, "x.metadata", []byte(`{"hostname":"h"}`))
		}),
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			var before, after runtimeMem
			before.read()
			m, err := inspectBundleManifest(path)
			after.read()
			if err == nil {
				t.Fatalf("accepted: %+v", m)
			}
			if alloc := after.total - before.total; alloc > 16<<20 {
				t.Fatalf("allocated %d bytes", alloc)
			}
		})
	}
	good := writeBundleFile(t, func(tw *tar.Writer) { regEntry(t, tw, "x.metadata", []byte(`{"hostname":"h"}`)) })
	if m, err := inspectBundleManifest(good); err != nil || m.Hostname != "h" {
		t.Fatalf("a plain bundle must load: %v %+v", err, m)
	}
}

func TestInspectBundleManifestCapIsInclusive(t *testing.T) {
	body := func(n int) []byte {
		return append([]byte(`{"hostname":"h"}`), bytes.Repeat([]byte(" "), n-len(`{"hostname":"h"}`))...)
	}
	ok := writeBundleFile(t, func(tw *tar.Writer) { regEntry(t, tw, "x.metadata", body(1<<20)) })
	if m, err := inspectBundleManifest(ok); err != nil || m.Hostname != "h" {
		t.Fatalf("a manifest of exactly the cap must load: %v", err)
	}
	over := writeBundleFile(t, func(tw *tar.Writer) { regEntry(t, tw, "x.metadata", body(1<<20+1)) })
	if _, err := inspectBundleManifest(over); !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("one byte over: %v", err)
	}
}

func TestInspectRcloneBundleManifestRefusesWhatABundleNeverHolds(t *testing.T) {
	for name, path := range map[string]string{
		"pax sparse": paxSparseBundle(t, "x.metadata", 64<<20),
		"gnu sparse": gnuSparseBundle(t, "x.metadata", 64<<20),
		"above cap": writeBundleFile(t, func(tw *tar.Writer) {
			regEntry(t, tw, "x.metadata", append(bytes.Repeat([]byte(" "), 2<<20), []byte(`{"hostname":"h"}`)...))
		}),
	} {
		t.Run(name, func(t *testing.T) {
			fakeRclone(t, "exec cat "+shellQuote(path))
			done := make(chan error, 1)
			go func() {
				_, err := inspectRcloneBundleManifest(context.Background(), "remote:x.bundle.tar", quietLogger())
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("accepted")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("blocked")
			}
		})
	}
}

// The fake rclone takes the bundle path through the shell: a path with a space and a single
// quote must still reach cat intact, so the refusal comes from the bundle and not from a
// broken script.
func TestInspectRcloneBundleManifestReadsAPathWithSpacesAndQuotes(t *testing.T) {
	src := writeBundleFile(t, func(tw *tar.Writer) {
		regEntry(t, tw, "x.metadata", append(bytes.Repeat([]byte(" "), 2<<20), []byte(`{"hostname":"h"}`)...))
	})
	dir := filepath.Join(t.TempDir(), "a dir with 'quote'")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "x.bundle.tar")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	fakeRclone(t, "exec cat "+shellQuote(path))
	if _, err := inspectRcloneBundleManifest(context.Background(), "remote:x.bundle.tar", quietLogger()); !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

// What the bundle declares has to fit in the bundle: a sparse entry would otherwise be
// written out at its logical size.
func TestExtractBundleRefusesDeclaredSizesAboveTheBundle(t *testing.T) {
	for name, path := range map[string]string{
		"pax sparse": paxSparseBundle(t, "backup.tar.xz", 64<<20, func(tw *tar.Writer) {
			regEntry(t, tw, "backup.metadata", []byte(`{}`))
			regEntry(t, tw, "backup.sha256", []byte("x"))
		}),
		"gnu sparse": gnuSparseBundle(t, "backup.tar.xz", 64<<20),
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			_, err := extractBundleToWorkdirWithLogger(path, work, quietLogger())
			if err == nil {
				t.Fatal("a sparse entry was extracted")
			}
			var written int64
			_ = filepath.WalkDir(work, func(p string, d os.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					if fi, e := d.Info(); e == nil {
						written += fi.Size()
					}
				}
				return nil
			})
			if written > 1<<20 {
				t.Fatalf("%d bytes were written before the refusal", written)
			}
		})
	}
}

func TestExtractBundleRefusesAManifestAboveTheCapAndKeepsGenuineBundles(t *testing.T) {
	big := writeBundleFile(t, func(tw *tar.Writer) {
		regEntry(t, tw, "backup.tar.xz", []byte("archive"))
		regEntry(t, tw, "backup.metadata", append(bytes.Repeat([]byte(" "), 2<<20), '{', '}'))
		regEntry(t, tw, "backup.sha256", []byte("x"))
	})
	if _, err := extractBundleToWorkdirWithLogger(big, t.TempDir(), quietLogger()); !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	good := writeBundleFile(t, func(tw *tar.Writer) {
		regEntry(t, tw, "backup.tar.xz", bytes.Repeat([]byte("a"), 100000))
		regEntry(t, tw, "backup.metadata", []byte(`{"hostname":"h"}`))
		regEntry(t, tw, "backup.sha256", []byte(strings.Repeat("a", 64)+"  backup.tar.xz\n"))
	})
	staged, err := extractBundleToWorkdirWithLogger(good, t.TempDir(), quietLogger())
	if err != nil || staged.ArchivePath == "" {
		t.Fatalf("a genuine bundle must extract: %v", err)
	}
}

// The raw-artifact path stages a sidecar beside its archive: it gets the manifest cap too.
func TestStagedRawMetadataIsCapped(t *testing.T) {
	src := t.TempDir()
	work := t.TempDir()
	archive := filepath.Join(src, "h-backup-20260101-000000.tar.zst")
	if err := os.WriteFile(archive, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := archive + ".metadata"
	f, err := os.Create(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(8 << 20); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	cand := &backupCandidate{RawArchivePath: archive, RawMetadataPath: meta}
	_, err = copyRawArtifactsToWorkdirWithLogger(context.Background(), cand, work, quietLogger(), 5*time.Second)
	if !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	if _, serr := os.Stat(filepath.Join(work, filepath.Base(meta))); serr == nil {
		t.Fatal("the oversized sidecar was copied")
	}
}

type runtimeMem struct{ total uint64 }

func (m *runtimeMem) read() {
	var s runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&s)
	m.total = s.TotalAlloc
}

// rclone stopped by the cancel may leave a child holding the pipe: Wait is bounded anyway.
func TestInspectRcloneBundleManifestStopsWhenAChildKeepsThePipe(t *testing.T) {
	path := writeBundleFile(t, func(tw *tar.Writer) {
		regEntry(t, tw, "x.metadata", append(bytes.Repeat([]byte(" "), 2<<20), []byte(`{"hostname":"h"}`)...))
	})
	fakeRclone(t, "cat "+shellQuote(path))
	done := make(chan error, 1)
	go func() {
		_, err := inspectRcloneBundleManifest(context.Background(), "remote:x.bundle.tar", quietLogger())
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, safefs.ErrTooLarge) {
			t.Fatalf("err = %v, want ErrTooLarge", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("blocked")
	}
}

// An entry that is not a plain regular file is refused even when it is small and the manifest
// is valid behind it.
func TestBundleReadersRefuseASmallSparseOrNonRegularEntryBeforeTheManifest(t *testing.T) {
	// The manifest is followed by more than a pipe holds, so rclone cannot just finish.
	manifest := func(tw *tar.Writer) {
		regEntry(t, tw, "x.metadata", []byte(`{"hostname":"h"}`))
		regEntry(t, tw, "pad", bytes.Repeat([]byte("p"), 1<<20))
	}
	cases := map[string]string{
		"pax sparse": paxSparseBundle(t, "a.tar.xz", 100, manifest),
		"gnu sparse": gnuSparseBundle(t, "a.tar.xz", 100, manifest),
		"symlink": writeBundleFile(t, func(tw *tar.Writer) {
			if err := tw.WriteHeader(&tar.Header{Name: "a.link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}); err != nil {
				t.Fatal(err)
			}
			manifest(tw)
		}),
		"fifo": writeBundleFile(t, func(tw *tar.Writer) {
			if err := tw.WriteHeader(&tar.Header{Name: "a.fifo", Typeflag: tar.TypeFifo}); err != nil {
				t.Fatal(err)
			}
			manifest(tw)
		}),
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := inspectBundleManifest(path); !errors.Is(err, errBundleEntryNotPlain) {
				t.Fatalf("inspectBundleManifest err = %v", err)
			}
			fakeRclone(t, "exec cat "+shellQuote(path))
			start := time.Now()
			if _, err := inspectRcloneBundleManifest(context.Background(), "remote:x.bundle.tar", quietLogger()); !errors.Is(err, errBundleEntryNotPlain) {
				t.Fatalf("inspectRcloneBundleManifest err = %v", err)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("rclone was not stopped before the wait: %s", d)
			}
			if _, err := extractBundleToWorkdirWithLogger(path, t.TempDir(), quietLogger()); !errors.Is(err, errBundleEntryNotPlain) {
				t.Fatalf("extractBundleToWorkdirWithLogger err = %v", err)
			}
		})
	}
}

// Entries that declare more than the bundle file holds are refused before anything is written.
func TestExtractBundleRefusesAPlainEntryDeclaringMoreThanTheBundle(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(tarBlock("backup.tar.xz", '0', 64<<20))
	buf.Write(make([]byte, 2048))
	path := filepath.Join(t.TempDir(), "x.bundle.tar")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	_, err := extractBundleToWorkdirWithLogger(path, work, quietLogger())
	if err == nil || !strings.Contains(err.Error(), "more than the") {
		t.Fatalf("err = %v, want the declared-size refusal", err)
	}
	if entries, _ := os.ReadDir(work); len(entries) != 0 {
		t.Fatalf("the work directory holds %d entries", len(entries))
	}
}
