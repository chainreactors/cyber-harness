//go:build windows

package toolargs

import (
	"io"
	"os"
)

func inspectDiskPath(string) (streamPathKind, error) {
	return streamPathRegular, nil
}

func openLocalStreamInput(value string, _ bool) (*os.File, error) {
	return os.Open(value)
}

func openLocalStreamOutput(value string, appendMode, _ bool) (io.WriteCloser, error) {
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if appendMode {
		flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	}
	return os.OpenFile(value, flags, 0o644)
}
