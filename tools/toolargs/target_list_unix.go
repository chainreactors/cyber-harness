//go:build !windows

package toolargs

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openInputFD duplicates a forwarded shell file descriptor for reading.
// It rejects non-pipe/non-regular FDs and write-only FDs (such as >(cmd)).
// For pipes (S_IFIFO), it sets O_NONBLOCK so Go's runtime netpoller registers
// the descriptor on both Linux and macOS, allowing Close() to interrupt a
// blocked Read() immediately on context cancellation.
func openInputFD(fdNum int, path string) (*os.File, bool, error) {
	return dupStreamFD(fdNum, path, false)
}

// openOutputFD duplicates a forwarded shell file descriptor for writing
// (such as >(cmd)). It rejects non-pipe/non-regular FDs and read-only FDs,
// avoiding os.Create's O_RDWR failure on write-only pipes and enabling
// context-cancelable writes on stalled pipes.
func openOutputFD(fdNum int, path string) (*os.File, bool, error) {
	return dupStreamFD(fdNum, path, true)
}

func dupStreamFD(fdNum int, path string, writable bool) (*os.File, bool, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(fdNum, &st); err != nil {
		return nil, false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	typ := st.Mode & syscall.S_IFMT
	if typ != syscall.S_IFIFO && typ != syscall.S_IFREG {
		return nil, false, &os.PathError{Op: "open", Path: path, Err: syscall.EINVAL}
	}
	flags, err := unix.FcntlInt(uintptr(fdNum), unix.F_GETFL, 0)
	if err != nil {
		return nil, false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	accmode := flags & unix.O_ACCMODE
	if writable {
		if accmode == unix.O_RDONLY {
			return nil, false, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
		}
	} else {
		if accmode == unix.O_WRONLY {
			return nil, false, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
		}
	}
	dupFD, err := unix.FcntlInt(uintptr(fdNum), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	isPipe := typ == syscall.S_IFIFO
	if isPipe {
		if err := syscall.SetNonblock(dupFD, true); err != nil {
			_ = syscall.Close(dupFD)
			return nil, false, &os.PathError{Op: "open", Path: path, Err: err}
		}
	}
	return os.NewFile(uintptr(dupFD), path), isPipe, nil
}
