//go:build linux

package toolargs

import (
	"errors"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func waitFIFOReady(fd, wakeFD int, writable bool, deadline time.Time) (fdReady, exactReady, wakeReady, timedOut bool, err error) {
	ev := int16(unix.POLLIN)
	if writable {
		ev = unix.POLLOUT
	}
	fds := []unix.PollFd{
		{Fd: int32(fd), Events: ev},
		{Fd: int32(wakeFD), Events: unix.POLLIN},
	}
	for {
		timeoutMs := -1
		if !deadline.IsZero() {
			rem := time.Until(deadline)
			if rem <= 0 {
				return false, true, false, true, nil
			}
			ms := int(rem / time.Millisecond)
			if rem%time.Millisecond != 0 {
				ms++
			}
			if ms < 1 {
				ms = 1
			}
			timeoutMs = ms
		}
		fds[0].Revents = 0
		fds[1].Revents = 0
		n, perr := unix.Poll(fds, timeoutMs)
		if errors.Is(perr, syscall.EINTR) {
			continue
		}
		if perr != nil {
			return false, true, false, false, perr
		}
		if n == 0 {
			return false, true, false, true, nil
		}
		return fds[0].Revents != 0, true, fds[1].Revents != 0, false, nil
	}
}
