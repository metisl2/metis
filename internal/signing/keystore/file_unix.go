//go:build linux || darwin

package keystore

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func writablePlatform() error { return nil }

func openRegular(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, ErrInvalidFormat
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path) // #nosec G115 -- fd is nonnegative after a successful open.
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = ErrInvalidFormat
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}
