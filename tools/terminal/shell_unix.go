//go:build !windows

package terminal

import (
	"os/exec"
	"sync"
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

const unixTerminateGrace = 500 * time.Millisecond

type managedProcess struct {
	mu          sync.Mutex
	pid         int
	exited      bool
	groupKilled bool
	released    bool
	exitedCh    chan struct{}
	exitOnce    sync.Once
	hardStop    func() bool
}

func startManagedProcess(cmd *exec.Cmd, hardStop func() bool) (*managedProcess, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &managedProcess{
		pid:      cmd.Process.Pid,
		exitedCh: make(chan struct{}),
		hardStop: hardStop,
	}, nil
}

func (p *managedProcess) PID() int { return p.pid }

func (p *managedProcess) signalGroup(sysSig syscall.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pid <= 0 || p.released || (p.exited && p.groupKilled) {
		return nil
	}
	return syscall.Kill(-p.pid, sysSig)
}

func (p *managedProcess) terminateWithGrace(grace time.Duration) error {
	if err := p.signalGroup(syscall.SIGTERM); err != nil {
		p.KillGroup()
		return err
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-p.exitedCh:
		return nil
	case <-timer.C:
		p.KillGroup()
		return nil
	}
}

func (p *managedProcess) Signal(sig proc.Signal) error {
	switch sig {
	case proc.SigInterrupt:
		if p.hardStop != nil && p.hardStop() {
			return p.terminateWithGrace(unixTerminateGrace)
		}
		return p.signalGroup(syscall.SIGINT)
	case proc.SigTerminate:
		return p.terminateWithGrace(unixTerminateGrace)
	case proc.SigKill:
		p.KillGroup()
		return nil
	default:
		return p.terminateWithGrace(unixTerminateGrace)
	}
}

func (p *managedProcess) MarkExited() {
	p.mu.Lock()
	p.exited = true
	p.mu.Unlock()
	p.exitOnce.Do(func() { close(p.exitedCh) })
}

func (p *managedProcess) KillGroup() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pid <= 0 || p.released || (p.exited && p.groupKilled) {
		return
	}
	_ = syscall.Kill(-p.pid, syscall.SIGKILL)
	if p.exited {
		p.groupKilled = true
	}
}

func (p *managedProcess) Release() {
	p.mu.Lock()
	p.released = true
	p.mu.Unlock()
}

func exitErrSignal(err *exec.ExitError) string {
	if err == nil || err.ProcessState == nil {
		return ""
	}
	if ws, ok := err.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String()
	}
	return ""
}
