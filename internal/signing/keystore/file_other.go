//go:build !linux && !darwin

package keystore

import (
	"errors"
	"os"
)

var errFilePlatform = errors.New("Metis Keystore V1 file operations require Linux or macOS")

func writablePlatform() error              { return errFilePlatform }
func openRegular(string) (*os.File, error) { return nil, errFilePlatform }
