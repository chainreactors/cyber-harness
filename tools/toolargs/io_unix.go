//go:build !windows

package toolargs

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

const maxSymlinkHops = 40

// inspectDiskPath walks symlinks component-by-component without opening the
// target so relative traversals (../../dev/fd/4), symlinks to /dev/fd/N or
// /dev/std*, and on-disk FIFOs are classified accurately before opening.
func inspectDiskPath(value string) (streamPathKind, error) {
	var abs string
	if strings.HasPrefix(value, "/") {
		abs = path.Clean(value)
	} else {
		var err error
		abs, err = filepath.Abs(value)
		if err != nil {
			return streamPathRegular, nil //nolint:nilerr // Let the actual open report unresolvable paths.
		}
		abs = path.Clean(filepath.ToSlash(abs))
	}
	if kind := classifyLexicalStreamPath(abs, false); kind != streamPathRegular {
		return kind, nil
	}

	parts := splitSlashComponents(abs)
	resolved := "/"
	hops := 0
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			resolved = path.Dir(resolved)
			if !hasDotDot(parts) {
				if kind := classifyLexicalStreamPath(joinSlashPath(resolved, parts), false); kind != streamPathRegular {
					return kind, nil
				}
			}
			continue
		}
		next := path.Join(resolved, part)
		if !hasDotDot(parts) {
			if kind := classifyLexicalStreamPath(joinSlashPath(next, parts), false); kind != streamPathRegular {
				return kind, nil
			}
		}
		info, err := os.Lstat(next)
		if err != nil {
			return streamPathRegular, nil //nolint:nilerr // Let the actual open report missing paths.
		}
		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return streamPathRegular, &os.PathError{Op: "open", Path: value, Err: syscall.ELOOP}
			}
			target, rerr := os.Readlink(next)
			if rerr != nil {
				return streamPathRegular, nil //nolint:nilerr
			}
			targetParts := splitSlashComponents(target)
			if strings.HasPrefix(target, "/") {
				resolved = "/"
			}
			parts = append(targetParts, parts...)
			if !hasDotDot(parts) {
				if kind := classifyLexicalStreamPath(joinSlashPath(resolved, parts), false); kind != streamPathRegular {
					return kind, nil
				}
			}
			continue
		}
		resolved = next
		if len(parts) == 0 && info.Mode()&os.ModeNamedPipe != 0 {
			return streamPathFIFO, nil
		}
	}
	return streamPathRegular, nil
}

// openLocalStreamInput opens a native process-substitution /dev/fd/N (<(cmd))
// or FIFO inside a shim-local subprocess. Explicitly enabling O_NONBLOCK before
// os.NewFile ensures Go registers the descriptor with its runtime poller even
// on macOS where open("/dev/fd/N", O_NONBLOCK) inherits the original FD's mode.
func openLocalStreamInput(value string, isFD bool) (*os.File, error) {
	if !isFD {
		return os.Open(value)
	}
	fd, err := syscall.Open(value, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: value, Err: err}
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = syscall.Close(fd)
		return nil, &os.PathError{Op: "open", Path: value, Err: err}
	}
	return os.NewFile(uintptr(fd), value), nil
}

// openLocalStreamOutput opens a native process-substitution /dev/fd/N (>(cmd))
// or FIFO inside a shim-local subprocess. On macOS, O_CREATE|O_TRUNC fails on
// /dev/fd/N with EACCES, and setting O_NONBLOCK before os.NewFile enables Go's
// runtime poller for write deadlines (e.g. curl -m on a stalled pipe).
func openLocalStreamOutput(value string, appendMode, isFD bool) (io.WriteCloser, error) {
	if !isFD {
		flags := os.O_WRONLY
		if appendMode {
			flags |= os.O_APPEND
		}
		return os.OpenFile(value, flags, 0)
	}
	flags := syscall.O_WRONLY | syscall.O_NONBLOCK | syscall.O_CLOEXEC
	if appendMode {
		flags |= syscall.O_APPEND
	}
	fd, err := syscall.Open(value, flags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: value, Err: err}
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = syscall.Close(fd)
		return nil, &os.PathError{Op: "open", Path: value, Err: err}
	}
	return os.NewFile(uintptr(fd), value), nil
}

func splitSlashComponents(p string) []string {
	raw := strings.Split(p, "/")
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func hasDotDot(parts []string) bool {
	for _, p := range parts {
		if p == ".." {
			return true
		}
	}
	return false
}

func joinSlashPath(base string, parts []string) string {
	if len(parts) == 0 {
		return base
	}
	elems := make([]string, 0, len(parts)+1)
	elems = append(elems, base)
	elems = append(elems, parts...)
	return path.Join(elems...)
}
