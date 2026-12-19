//go:build !windows && !linux

package terminal

import "golang.org/x/sys/unix"

const stdoutPipeClosePollEvents = int16(unix.POLLIN)
