//go:build !windows && !linux

package toolargs

import (
	"errors"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const maxSelectFD = 1024

// waitFIFOReady waits for fd (read or write readiness) or wakeFD (readability)
// on Darwin/BSD using select(2). Unlike kqueue EVFILT_READ and poll(2), XNU's
// select(2) reliably wakes up when a named FIFO writer closes without writing
// or after pausing between writes.
func waitFIFOReady(fd, wakeFD int, writable bool, deadline time.Time) (fdReady, exactReady, wakeReady, timedOut bool, err error) {
	if fd >= maxSelectFD || wakeFD >= maxSelectFD {
		return waitFIFOReadyFallback(wakeFD, deadline)
	}
	nfd := max(fd, wakeFD) + 1
	for {
		var rset, wset unix.FdSet
		rset.Set(wakeFD)
		var rptr, wptr *unix.FdSet
		rptr = &rset
		if writable {
			wset.Set(fd)
			wptr = &wset
		} else {
			rset.Set(fd)
		}
		var tv *unix.Timeval
		if !deadline.IsZero() {
			rem := time.Until(deadline)
			if rem <= 0 {
				return false, true, false, true, nil
			}
			t := unix.NsecToTimeval(rem.Nanoseconds())
			if t.Sec == 0 && t.Usec == 0 {
				t.Usec = 1
			}
			tv = &t
		}
		n, serr := unix.Select(nfd, rptr, wptr, nil, tv)
		if errors.Is(serr, syscall.EINTR) {
			continue
		}
		if serr != nil {
			return false, true, false, false, serr
		}
		if n == 0 {
			return false, true, false, true, nil
		}
		fReady := false
		if writable {
			fReady = wset.IsSet(fd)
		} else {
			fReady = rset.IsSet(fd)
		}
		return fReady, true, rset.IsSet(wakeFD), false, nil
	}
}

func waitFIFOReadyFallback(wakeFD int, deadline time.Time) (fdReady, exactReady, wakeReady, timedOut bool, err error) {
	timeoutMs := 10
	if !deadline.IsZero() {
		rem := time.Until(deadline)
		if rem <= 0 {
			return false, false, false, true, nil
		}
		if ms := int(rem / time.Millisecond); ms < timeoutMs {
			timeoutMs = max(ms, 1)
		}
	}
	fds := []unix.PollFd{{Fd: int32(wakeFD), Events: unix.POLLIN}}
	n, perr := unix.Poll(fds, timeoutMs)
	if errors.Is(perr, syscall.EINTR) {
		return false, false, false, false, nil
	}
	if perr != nil {
		return false, false, false, false, perr
	}
	if n > 0 && fds[0].Revents != 0 {
		return false, false, true, false, nil
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return false, false, false, true, nil
	}
	return true, false, false, false, nil
}
