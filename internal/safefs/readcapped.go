package safefs

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// ErrTooLarge is the cause of a read refused or stopped because the content is above the
// cap the caller allows.
var ErrTooLarge = errors.New("larger than the allowed size")

// ReadAllCapped reads r to its end and fails with ErrTooLarge as soon as it holds more
// than limit bytes, so a source that never ends costs limit+1 bytes and no more.
func ReadAllCapped(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", ErrTooLarge, limit)
	}
	return data, nil
}

// ReadRegularCapped reads the regular file at path, on a directory another host can
// write to: the final component is never followed, a FIFO or a device is refused
// without a blocking open (OpenRegular), and a file whose size is above limit is refused
// before anything is allocated. The read itself stops at limit+1 bytes, so a file that
// grows or lies about its size is bounded as well.
func ReadRegularCapped(path string, limit int64) ([]byte, error) {
	f, err := OpenRegular(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() > limit {
		return nil, &os.PathError{Op: "read", Path: path, Err: fmt.Errorf("%w (%d bytes)", ErrTooLarge, limit)}
	}
	data, err := ReadAllCapped(f, limit)
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return nil, &os.PathError{Op: "read", Path: path, Err: err}
		}
		return nil, err
	}
	return data, nil
}
