//go:build windows

package toolargs

import (
	"context"
	"errors"
	"io"
	"os"
)

func inspectDiskPath(_ string) (streamPathKind, int, error) {
	return streamPathRegular, -1, nil
}

func openDiskInput(ctx context.Context, path string) (io.ReadCloser, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &ctxReadCloser{ctx: ctx, r: f, closer: f}, nil
}

func openDiskOutput(ctx context.Context, path string, appendMode bool) (io.WriteCloser, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	flags := os.O_WRONLY | os.O_CREATE
	if appendMode {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	return os.OpenFile(path, flags, 0o666)
}

func openInputFD(_ context.Context, _ int, path string) (io.ReadCloser, error) {
	return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("file descriptor paths are unsupported on windows")}
}

func openOutputFD(_ context.Context, _ int, path string) (io.WriteCloser, error) {
	return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("file descriptor paths are unsupported on windows")}
}
