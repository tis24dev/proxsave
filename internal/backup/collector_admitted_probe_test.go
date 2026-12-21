package backup

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// probeSource gives its bytes, then fails with err (or ends with io.EOF when err is nil).
type probeSource struct {
	data []byte
	err  error
}

func (p *probeSource) Read(b []byte) (int, error) {
	if len(p.data) > 0 {
		n := copy(b, p.data)
		p.data = p.data[n:]
		return n, nil
	}
	if p.err != nil {
		return 0, p.err
	}
	return 0, io.EOF
}

// byteAndErrSource answers every read with one byte and an error together.
type byteAndErrSource struct{ err error }

func (b *byteAndErrSource) Read(p []byte) (int, error) { p[0] = 'x'; return 1, b.err }

// A source that fails on the probe past the admitted size is a failed copy: the error
// comes back and the truncated staged file is removed, never kept as a good sample.
func TestAdmittedReaderProbeErrorFailsTheCopy(t *testing.T) {
	e := newNofollowEnv(t)
	src := filepath.Join(e.src, "a.log")
	e.write(t, src, "ab", 0o644)
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(e.staging, "a.log")
	probeFailure := errors.New("input/output error")
	r := &admittedReader{r: &probeSource{data: []byte("ab"), err: probeFailure}, left: 2, src: src}
	if _, err := e.c.copyRegularFileContents(r, src, dest, info); !errors.Is(err, probeFailure) {
		t.Fatalf("copy error = %v, want the probe failure", err)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("the truncated copy was kept: %v", err)
	}
}

// The probe still tells a source that grew from one that ended, and an error that comes
// with the extra byte stays the growth.
func TestAdmittedReaderProbeKeepsGrewAndEOF(t *testing.T) {
	grew := &admittedReader{r: &probeSource{data: []byte("abc")}, left: 2, src: "s"}
	if _, err := io.Copy(io.Discard, grew); !errors.Is(err, errGrewPastAdmitted) {
		t.Fatalf("grown source: err = %v, want errGrewPastAdmitted", err)
	}
	// A byte read together with an error is still growth: the byte decides, not the error.
	both := &admittedReader{r: &byteAndErrSource{err: errors.New("input/output error")}, left: 0, src: "s"}
	if _, err := both.Read(make([]byte, 1)); !errors.Is(err, errGrewPastAdmitted) {
		t.Fatalf("byte with an error: err = %v, want errGrewPastAdmitted", err)
	}
	exact := &admittedReader{r: &probeSource{data: []byte("ab")}, left: 2, src: "s"}
	if n, err := io.Copy(io.Discard, exact); err != nil || n != 2 {
		t.Fatalf("exact source: n=%d err=%v", n, err)
	}
}
