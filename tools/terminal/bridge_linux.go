//go:build linux

package terminal

import "golang.org/x/sys/unix"

const (
	unixRecvFDFlags           = unix.MSG_CMSG_CLOEXEC
	stdoutPipeClosePollEvents = int16(0)
)
