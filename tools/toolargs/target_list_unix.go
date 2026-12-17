//go:build !windows

package toolargs

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	maxSymlinkHops   = 40
	fifoOpenPollTick = 10 * time.Millisecond
)

// inspectDiskPath resolves relative paths and walks symlinks component-by-component
// without dereferencing through /dev/fd/N, /dev/std*, or /proc/.../fd/N so neither
// relative traversal (../../dev/fd/4) nor symlinks (ln -s /dev/fd/4 leak) can bypass
// WithAllowedFDs. Also reports on-disk FIFOs so callers use cancelable non-blocking I/O.
func inspectDiskPath(value string) (streamPathKind, int, error) {
	var abs string
	if strings.HasPrefix(value, "/") {
		abs = path.Clean(value)
	} else {
		var err error
		abs, err = filepath.Abs(value)
		if err != nil {
			return streamPathRegular, -1, nil //nolint:nilerr // An unresolvable path is opened as a regular file so the open itself reports the error.
		}
		abs = path.Clean(filepath.ToSlash(abs))
	}
	if kind, fd := classifyLexicalStreamPath(abs, false); kind != streamPathRegular {
		return kind, fd, nil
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
				if kind, fd := classifyLexicalStreamPath(joinSlashPath(resolved, parts), false); kind != streamPathRegular {
					return kind, fd, nil
				}
			}
			continue
		}
		next := path.Join(resolved, part)
		if !hasDotDot(parts) {
			if kind, fd := classifyLexicalStreamPath(joinSlashPath(next, parts), false); kind != streamPathRegular {
				return kind, fd, nil
			}
		}
		info, err := os.Lstat(next)
		if err != nil {
			return streamPathRegular, -1, nil //nolint:nilerr // An unresolvable path is opened as a regular file so the open itself reports the error.
		}
		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return streamPathRegular, -1, &os.PathError{Op: "open", Path: value, Err: syscall.ELOOP}
			}
			target, rerr := os.Readlink(next)
			if rerr != nil {
				return streamPathRegular, -1, nil //nolint:nilerr // An unresolvable path is opened as a regular file so the open itself reports the error.
			}
			targetParts := splitSlashComponents(target)
			if strings.HasPrefix(target, "/") {
				resolved = "/"
			}
			parts = append(targetParts, parts...)
			if !hasDotDot(parts) {
				if kind, fd := classifyLexicalStreamPath(joinSlashPath(resolved, parts), false); kind != streamPathRegular {
					return kind, fd, nil
				}
			}
			continue
		}
		resolved = next
		if len(parts) == 0 && info.Mode()&os.ModeNamedPipe != 0 {
			return streamPathFIFO, -1, nil
		}
	}
	return streamPathRegular, -1, nil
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

// nonblockFIFO provides cancelable, deadline-aware I/O for Unix pipes and named
// FIFOs without relying on macOS kqueue (which drops EOF on named FIFOs) and
// without closing the raw FD while a syscall is in flight.
type nonblockFIFO struct {
	ctx  context.Context
	path string

	mu            sync.Mutex
	fd            int
	wakeR         int
	wakeW         int
	refs          int
	closed        bool
	seenWriter    bool
	readDeadline  time.Time
	writeDeadline time.Time
	stopCancel    func() bool
}

func newNonblockFIFO(ctx context.Context, fd int, p string) (*nonblockFIFO, error) {
	var pipeFDs [2]int
	syscall.ForkLock.RLock()
	err := syscall.Pipe(pipeFDs[:])
	if err == nil {
		syscall.CloseOnExec(pipeFDs[0])
		syscall.CloseOnExec(pipeFDs[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: p, Err: err}
	}
	if err := syscall.SetNonblock(pipeFDs[0], true); err != nil {
		_ = syscall.Close(pipeFDs[0])
		_ = syscall.Close(pipeFDs[1])
		return nil, &os.PathError{Op: "open", Path: p, Err: err}
	}
	if err := syscall.SetNonblock(pipeFDs[1], true); err != nil {
		_ = syscall.Close(pipeFDs[0])
		_ = syscall.Close(pipeFDs[1])
		return nil, &os.PathError{Op: "open", Path: p, Err: err}
	}
	f := &nonblockFIFO{
		ctx:   ctx,
		path:  p,
		fd:    fd,
		wakeR: pipeFDs[0],
		wakeW: pipeFDs[1],
	}
	if ctx != nil {
		f.stopCancel = context.AfterFunc(ctx, f.wake)
	}
	return f, nil
}

func (f *nonblockFIFO) wake() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wakeW >= 0 {
		var b [1]byte
		_, _ = syscall.Write(f.wakeW, b[:])
	}
}

func (f *nonblockFIFO) acquire() (fd, wakeR int, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.fd < 0 {
		return -1, -1, false
	}
	f.refs++
	return f.fd, f.wakeR, true
}

func (f *nonblockFIFO) release() {
	f.mu.Lock()
	f.refs--
	closeFD, closeR, closeW := -1, -1, -1
	if f.closed && f.refs == 0 {
		closeFD, closeR, closeW = f.fd, f.wakeR, f.wakeW
		f.fd, f.wakeR, f.wakeW = -1, -1, -1
	}
	f.mu.Unlock()
	if closeW >= 0 {
		_ = syscall.Close(closeW)
	}
	if closeR >= 0 {
		_ = syscall.Close(closeR)
	}
	if closeFD >= 0 {
		_ = syscall.Close(closeFD)
	}
}

func (f *nonblockFIFO) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	stop := f.stopCancel
	f.stopCancel = nil
	closeFD, closeR, closeW := -1, -1, -1
	if f.refs == 0 {
		closeFD, closeR, closeW = f.fd, f.wakeR, f.wakeW
		f.fd, f.wakeR, f.wakeW = -1, -1, -1
	} else if f.wakeW >= 0 {
		var b [1]byte
		_, _ = syscall.Write(f.wakeW, b[:])
	}
	f.mu.Unlock()
	if stop != nil {
		stop()
	}
	if closeW >= 0 {
		_ = syscall.Close(closeW)
	}
	if closeR >= 0 {
		_ = syscall.Close(closeR)
	}
	if closeFD >= 0 {
		if err := syscall.Close(closeFD); err != nil {
			return &os.PathError{Op: "close", Path: f.path, Err: err}
		}
	}
	return nil
}

func (f *nonblockFIFO) SetReadDeadline(t time.Time) error {
	f.mu.Lock()
	f.readDeadline = t
	if f.wakeW >= 0 {
		var b [1]byte
		_, _ = syscall.Write(f.wakeW, b[:])
	}
	f.mu.Unlock()
	return nil
}

func (f *nonblockFIFO) SetWriteDeadline(t time.Time) error {
	f.mu.Lock()
	f.writeDeadline = t
	if f.wakeW >= 0 {
		var b [1]byte
		_, _ = syscall.Write(f.wakeW, b[:])
	}
	f.mu.Unlock()
	return nil
}

func drainWakePipe(wakeR int) {
	var buf [64]byte
	for {
		n, err := syscall.Read(wakeR, buf[:])
		if n <= 0 || err != nil {
			return
		}
	}
}

func (f *nonblockFIFO) Read(p []byte) (int, error) {
	fd, wakeR, ok := f.acquire()
	if !ok {
		return 0, &os.PathError{Op: "read", Path: f.path, Err: os.ErrClosed}
	}
	defer f.release()

	for {
		f.mu.Lock()
		closed := f.closed
		deadline := f.readDeadline
		seenWriter := f.seenWriter
		f.mu.Unlock()
		if closed {
			return 0, &os.PathError{Op: "read", Path: f.path, Err: os.ErrClosed}
		}
		if f.ctx != nil {
			if err := f.ctx.Err(); err != nil {
				return 0, err
			}
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return 0, &os.PathError{Op: "read", Path: f.path, Err: os.ErrDeadlineExceeded}
		}
		if len(p) == 0 {
			return 0, nil
		}

		fdReady, exactReady, wakeReady, timedOut, werr := waitFIFOReady(fd, wakeR, false, deadline)
		if wakeReady {
			drainWakePipe(wakeR)
			continue
		}
		if werr != nil {
			return 0, &os.PathError{Op: "read", Path: f.path, Err: werr}
		}
		if timedOut {
			return 0, &os.PathError{Op: "read", Path: f.path, Err: os.ErrDeadlineExceeded}
		}
		if !fdReady {
			continue
		}

		n, rerr := syscall.Read(fd, p)
		if n > 0 {
			f.mu.Lock()
			f.seenWriter = true
			f.mu.Unlock()
			return n, nil
		}
		if errors.Is(rerr, syscall.EINTR) {
			continue
		}
		if errors.Is(rerr, syscall.EAGAIN) || errors.Is(rerr, syscall.EWOULDBLOCK) {
			f.mu.Lock()
			f.seenWriter = true
			f.mu.Unlock()
			continue
		}
		if rerr != nil {
			return 0, &os.PathError{Op: "read", Path: f.path, Err: rerr}
		}
		// n == 0 && rerr == nil: on exact readiness (Linux poll / BSD select) this
		// is always genuine EOF (including a writer that opened and closed empty).
		if exactReady || seenWriter {
			return 0, io.EOF
		}
	}
}

func (f *nonblockFIFO) Write(p []byte) (int, error) {
	fd, wakeR, ok := f.acquire()
	if !ok {
		return 0, &os.PathError{Op: "write", Path: f.path, Err: os.ErrClosed}
	}
	defer f.release()

	written := 0
	for written < len(p) {
		f.mu.Lock()
		closed := f.closed
		deadline := f.writeDeadline
		f.mu.Unlock()
		if closed {
			return written, &os.PathError{Op: "write", Path: f.path, Err: os.ErrClosed}
		}
		if f.ctx != nil {
			if err := f.ctx.Err(); err != nil {
				return written, err
			}
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return written, &os.PathError{Op: "write", Path: f.path, Err: os.ErrDeadlineExceeded}
		}

		n, werr := syscall.Write(fd, p[written:])
		if n > 0 {
			written += n
			if written >= len(p) {
				return written, nil
			}
			continue
		}
		if errors.Is(werr, syscall.EINTR) {
			continue
		}
		if errors.Is(werr, syscall.EAGAIN) || errors.Is(werr, syscall.EWOULDBLOCK) {
			_, _, wakeReady, timedOut, perr := waitFIFOReady(fd, wakeR, true, deadline)
			if wakeReady {
				drainWakePipe(wakeR)
				continue
			}
			if perr != nil {
				return written, &os.PathError{Op: "write", Path: f.path, Err: perr}
			}
			if timedOut {
				return written, &os.PathError{Op: "write", Path: f.path, Err: os.ErrDeadlineExceeded}
			}
			continue
		}
		if werr != nil {
			return written, &os.PathError{Op: "write", Path: f.path, Err: werr}
		}
		return written, io.ErrShortWrite
	}
	return written, nil
}

// openDiskInput opens a regular file or named pipe (FIFO) for reading without
// blocking in open(2). Named pipes return a nonblockFIFO that honors ctx
// cancellation, deadlines, and EOF on empty writers across Linux and macOS.
func openDiskInput(ctx context.Context, p string) (io.ReadCloser, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	fd, err := unix.Open(p, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: p, Err: err}
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		_ = syscall.Close(fd)
		return nil, &os.PathError{Op: "open", Path: p, Err: err}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		_ = syscall.SetNonblock(fd, false)
		f := os.NewFile(uintptr(fd), p)
		return &ctxReadCloser{ctx: ctx, r: f, closer: f}, nil
	}
	fifo, err := newNonblockFIFO(ctx, fd, p)
	if err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	return fifo, nil
}

// openDiskOutput opens a regular file or named pipe (FIFO) for writing without
// blocking in open(2). Regular files return *os.File directly; FIFOs wait
// cancelably on ENXIO and return a nonblockFIFO supporting ctx and deadlines.
func openDiskOutput(ctx context.Context, p string, appendMode bool) (io.WriteCloser, error) {
	flags := unix.O_WRONLY | unix.O_CREAT | unix.O_NONBLOCK | unix.O_CLOEXEC
	if appendMode {
		flags |= unix.O_APPEND
	} else {
		flags |= unix.O_TRUNC
	}
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		fd, err := unix.Open(p, flags, 0o666)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.ENXIO) {
			if ctx == nil {
				time.Sleep(fifoOpenPollTick)
				continue
			}
			timer := time.NewTimer(fifoOpenPollTick)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: p, Err: err}
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			_ = syscall.Close(fd)
			return nil, &os.PathError{Op: "open", Path: p, Err: err}
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
			_ = syscall.SetNonblock(fd, false)
			return os.NewFile(uintptr(fd), p), nil
		}
		fifo, err := newNonblockFIFO(ctx, fd, p)
		if err != nil {
			_ = syscall.Close(fd)
			return nil, err
		}
		return fifo, nil
	}
}

// openInputFD duplicates a forwarded shell file descriptor for reading.
// It rejects non-pipe/non-regular FDs and write-only FDs (such as >(cmd)).
func openInputFD(ctx context.Context, fdNum int, path string) (io.ReadCloser, error) {
	dupFD, isPipe, err := dupStreamFD(fdNum, path, false)
	if err != nil {
		return nil, err
	}
	if !isPipe {
		f := os.NewFile(uintptr(dupFD), path)
		return &ctxReadCloser{ctx: ctx, r: f, closer: f}, nil
	}
	fifo, err := newNonblockFIFO(ctx, dupFD, path)
	if err != nil {
		_ = syscall.Close(dupFD)
		return nil, err
	}
	return fifo, nil
}

// openOutputFD duplicates a forwarded shell file descriptor for writing
// (such as >(cmd)). It rejects non-pipe/non-regular FDs and read-only FDs.
func openOutputFD(ctx context.Context, fdNum int, path string) (io.WriteCloser, error) {
	dupFD, isPipe, err := dupStreamFD(fdNum, path, true)
	if err != nil {
		return nil, err
	}
	if !isPipe {
		f := os.NewFile(uintptr(dupFD), path)
		return &ctxWriteCloser{ctx: ctx, w: f, closer: f}, nil
	}
	fifo, err := newNonblockFIFO(ctx, dupFD, path)
	if err != nil {
		_ = syscall.Close(dupFD)
		return nil, err
	}
	return fifo, nil
}

func dupStreamFD(fdNum int, path string, writable bool) (int, bool, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(fdNum, &st); err != nil {
		return -1, false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	typ := st.Mode & syscall.S_IFMT
	if typ != syscall.S_IFIFO && typ != syscall.S_IFREG {
		return -1, false, &os.PathError{Op: "open", Path: path, Err: syscall.EINVAL}
	}
	flags, err := unix.FcntlInt(uintptr(fdNum), unix.F_GETFL, 0)
	if err != nil {
		return -1, false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	accmode := flags & unix.O_ACCMODE
	if writable {
		if accmode == unix.O_RDONLY {
			return -1, false, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
		}
	} else {
		if accmode == unix.O_WRONLY {
			return -1, false, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
		}
	}
	dupFD, err := unix.FcntlInt(uintptr(fdNum), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return -1, false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	isPipe := typ == syscall.S_IFIFO
	if isPipe {
		if err := syscall.SetNonblock(dupFD, true); err != nil {
			_ = syscall.Close(dupFD)
			return -1, false, &os.PathError{Op: "open", Path: path, Err: err}
		}
	}
	return dupFD, isPipe, nil
}
