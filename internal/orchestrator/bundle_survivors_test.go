package orchestrator

import (
	"archive/tar"
	"context"
	"io"
	"os"
	"strings"
	"testing"
)

// swapAfterOpenFS replaces the name of each member on disk by a longer file right after
// the member was opened, the way a share's writer can: the bundle must keep describing and
// reading the file it opened.
type swapAfterOpenFS struct {
	FS
	opened []*os.File
}

func (f *swapAfterOpenFS) OpenFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	file, err := f.FS.OpenFile(path, flag, perm)
	if err != nil || flag&(os.O_WRONLY|os.O_RDWR) != 0 {
		return file, err
	}
	f.opened = append(f.opened, file)
	other := path + ".swap"
	if werr := os.WriteFile(other, []byte(strings.Repeat("other file, much longer than the original. ", 10)), 0o644); werr != nil {
		return nil, werr
	}
	if rerr := os.Rename(other, path); rerr != nil {
		return nil, rerr
	}
	return file, nil
}

func TestCreateBundleDescribesAndReadsTheDescriptorItOpened(t *testing.T) {
	o, archive := bundleFixture(t)
	fs := &swapAfterOpenFS{FS: osFS{}}
	o.fs = fs
	bundle, err := o.createBundle(context.Background(), archive)
	if err != nil {
		t.Fatalf("createBundle: %v", err)
	}
	f, err := os.Open(bundle)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	tr := tar.NewReader(f)
	seen := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		want := "data " + h.Name
		if string(b) != want || h.Size != int64(len(want)) {
			t.Errorf("%s: size %d content %q, want %q", h.Name, h.Size, b, want)
		}
		seen++
	}
	if seen == 0 {
		t.Fatal("empty bundle")
	}
	for _, file := range fs.opened {
		if err := file.Close(); err == nil {
			t.Errorf("member descriptor %s was still open after createBundle", file.Name())
		}
	}
}
