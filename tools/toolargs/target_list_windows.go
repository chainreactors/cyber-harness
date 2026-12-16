//go:build windows

package toolargs

import (
	"errors"
	"os"
)

func openInputFD(_ int, path string) (*os.File, bool, error) {
	return nil, false, &os.PathError{Op: "open", Path: path, Err: errors.New("file descriptor paths are unsupported on windows")}
}

func openOutputFD(_ int, path string) (*os.File, bool, error) {
	return nil, false, &os.PathError{Op: "open", Path: path, Err: errors.New("file descriptor paths are unsupported on windows")}
}
