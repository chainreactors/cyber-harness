//go:build !windows

package terminal

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"syscall"
	"time"

	"github.com/chainreactors/utils/proc"
)

func detectShell() ShellInfo {
	for _, candidate := range []string{"/bin/bash", "/usr/bin/bash", "bash"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return ShellInfo{Kind: "bash", Binary: path, POSIX: true}
		}
	}
	for _, candidate := range []string{"/bin/sh", "/usr/bin/sh", "sh"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return ShellInfo{Kind: "sh", Binary: path, POSIX: true}
		}
	}
	return ShellInfo{Kind: "sh", Binary: "/bin/sh", POSIX: true}
}

func setRawCmdLine(_ *exec.Cmd, _ string) {}

func preparePOSIXShellEnv(_ ShellInfo, env []string) []string { return env }

type managedProcess struct {
	pid int
}

func startManagedProcess(cmd *exec.Cmd) (*managedProcess, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &managedProcess{pid: cmd.Process.Pid}, nil
}

func (p *managedProcess) PID() int { return p.pid }

func (p *managedProcess) Signal(sig proc.Signal) error {
	if p.pid <= 0 {
		return nil
	}
	var sysSig syscall.Signal
	switch sig {
	case proc.SigInterrupt:
		sysSig = syscall.SIGINT
	case proc.SigTerminate:
		sysSig = syscall.SIGTERM
	case proc.SigKill:
		sysSig = syscall.SIGKILL
	default:
		sysSig = syscall.SIGTERM
	}
	return syscall.Kill(-p.pid, sysSig)
}

func (p *managedProcess) Terminate(exited <-chan struct{}) {
	if p.pid <= 0 {
		return
	}
	// Give shim children a brief window on SIGTERM to forward cancel to host
	// in-process commands before escalating to SIGKILL.
	_ = syscall.Kill(-p.pid, syscall.SIGTERM)
	select {
	case <-exited:
		return
	case <-time.After(150 * time.Millisecond):
	}
	_ = syscall.Kill(-p.pid, syscall.SIGKILL)
}

func (p *managedProcess) Release() {}

func exitErrSignal(err *exec.ExitError) string {
	if err == nil || err.ProcessState == nil {
		return ""
	}
	if ws, ok := err.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String()
	}
	return ""
}

type pwshControlServer struct{}

func newPwshControlServer() (*pwshControlServer, error) {
	return nil, errors.New("persistent pwsh control pipe is only supported on windows")
}
func (*pwshControlServer) PipeName() string { return "" }
func (*pwshControlServer) Close()           {}
func (*pwshControlServer) Accept(context.Context, context.Context, string, <-chan struct{}) (io.WriteCloser, error) {
	return nil, errors.New("persistent pwsh control pipe is only supported on windows")
}
