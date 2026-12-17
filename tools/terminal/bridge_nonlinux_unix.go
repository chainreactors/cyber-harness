//go:build !windows && !linux

package terminal

import "golang.org/x/sys/unix"

const (
	unixRecvFDFlags           = 0
	stdoutPipeClosePollEvents = int16(unix.POLLIN)
)
