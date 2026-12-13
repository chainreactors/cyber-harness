//go:build windows

package terminal

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/chainreactors/utils/proc"
	"golang.org/x/sys/windows"
)

func detectShell() ShellInfo {
	if bash := findWin32Bash(); bash != "" {
		return ShellInfo{Kind: "bash", Binary: bash, POSIX: true}
	}
	if pwsh, err := exec.LookPath("pwsh"); err == nil {
		return ShellInfo{Kind: "pwsh", Binary: pwsh, POSIX: false}
	}
	if cmd, err := exec.LookPath("cmd"); err == nil {
		return ShellInfo{Kind: "cmd", Binary: cmd, POSIX: false}
	}
	if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
		cmd := filepath.Join(sysRoot, "System32", "cmd.exe")
		if _, err := os.Stat(cmd); err == nil {
			return ShellInfo{Kind: "cmd", Binary: cmd, POSIX: false}
		}
	}
	if ps, err := exec.LookPath("powershell"); err == nil {
		return ShellInfo{Kind: "powershell", Binary: ps, POSIX: false}
	}
	return ShellInfo{Kind: "cmd", Binary: "cmd.exe", POSIX: false}
}

// findWin32Bash locates a native Win32 bash (Git Bash / MSYS2 / Scoop) while
// skipping System32\bash.exe (WSL launcher) and WindowsApps stubs.
func findWin32Bash() string {
	var candidates []string
	if p, err := exec.LookPath("bash.exe"); err == nil {
		candidates = append(candidates, p)
	}
	if git, err := exec.LookPath("git.exe"); err == nil {
		root := filepath.Dir(filepath.Dir(git))
		candidates = append(candidates,
			filepath.Join(root, "bin", "bash.exe"),
			filepath.Join(root, "usr", "bin", "bash.exe"),
		)
	}
	for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LOCALAPPDATA")} {
		if root == "" {
			continue
		}
		candidates = append(candidates,
			filepath.Join(root, "Git", "bin", "bash.exe"),
			filepath.Join(root, "Git", "usr", "bin", "bash.exe"),
			filepath.Join(root, "Programs", "Git", "bin", "bash.exe"),
			filepath.Join(root, "Programs", "Git", "usr", "bin", "bash.exe"),
		)
	}
	for _, path := range candidates {
		if isWin32BashPath(path) {
			return path
		}
	}
	return ""
}

func isWin32BashPath(path string) bool {
	if path == "" {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	lower := strings.ToLower(abs)
	if strings.Contains(lower, `\windows\system32\`) || strings.Contains(lower, `\windowsapps\`) {
		return false
	}
	info, err := os.Stat(abs)
	return err == nil && !info.IsDir()
}

func setRawCmdLine(cmd *exec.Cmd, cmdLine string) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CmdLine = cmdLine
}

func preparePOSIXShellEnv(shell ShellInfo, env []string) []string {
	if shell.Binary == "" {
		return env
	}
	env = mergeEnv(env, []string{"MSYS_NO_PATHCONV=1", "MSYS2_ARG_CONV_EXCL=*"})
	// Place Win32 bash's bin dir immediately after CYBER_CMD_BIN_DIR (so our
	// shims stay #1, while Win32 bash/sh/find/sort beat C:\Windows\System32's
	// WSL bash.exe stub and Windows find.exe/sort.exe).
	dir := filepath.Dir(shell.Binary)
	var binDir string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, bridgeBinDirEnv) {
			binDir = v
			break
		}
	}
	sep := string(os.PathListSeparator)
	for i, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.EqualFold(k, "PATH") {
			continue
		}
		parts := filepath.SplitList(v)
		filtered := make([]string, 0, len(parts)+1)
		inserted := false
		for _, p := range parts {
			if strings.EqualFold(filepath.Clean(p), filepath.Clean(dir)) {
				continue
			}
			filtered = append(filtered, p)
			if !inserted && binDir != "" && strings.EqualFold(filepath.Clean(p), filepath.Clean(binDir)) {
				filtered = append(filtered, dir)
				inserted = true
			}
		}
		if !inserted {
			filtered = append([]string{dir}, filtered...)
		}
		env[i] = k + "=" + strings.Join(filtered, sep)
		return env
	}
	return append(env, "PATH="+dir)
}

type managedProcess struct {
	pid         int
	mu          sync.Mutex
	job         windows.Handle
	releaseOnce sync.Once
}

func startManagedProcess(cmd *exec.Cmd) (*managedProcess, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	job, err := createKillOnCloseJob()
	if err == nil {
		if assignErr := assignProcessToJob(job, pid); assignErr != nil {
			_ = windows.CloseHandle(job)
			job = 0
		}
	}
	if err := resumeWindowsProcess(pid); err != nil {
		if job != 0 {
			_ = windows.TerminateJobObject(job, 1)
			_ = windows.CloseHandle(job)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	return &managedProcess{pid: pid, job: job}, nil
}

func (p *managedProcess) PID() int { return p.pid }

func (p *managedProcess) Signal(sig proc.Signal) error {
	if p.pid <= 0 {
		return nil
	}
	if sig == proc.SigInterrupt {
		kernel := windows.NewLazySystemDLL("kernel32.dll")
		ok, _, err := kernel.NewProc("GenerateConsoleCtrlEvent").Call(windows.CTRL_BREAK_EVENT, uintptr(p.pid))
		if ok == 0 {
			return err
		}
		return nil
	}
	p.Terminate(nil)
	return nil
}

func (p *managedProcess) Terminate(_ <-chan struct{}) {
	p.mu.Lock()
	job := p.job
	p.mu.Unlock()
	if job != 0 {
		_ = windows.TerminateJobObject(job, 1)
		return
	}
	if p.pid > 0 {
		_ = exec.Command("taskkill", "/PID", strconv.Itoa(p.pid), "/T", "/F").Run()
	}
}

func (p *managedProcess) Release() {
	p.releaseOnce.Do(func() {
		p.mu.Lock()
		job := p.job
		p.job = 0
		p.mu.Unlock()
		if job != 0 {
			_ = windows.CloseHandle(job)
		}
	})
}

func exitErrSignal(*exec.ExitError) string { return "" }

func createKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func assignProcessToJob(job windows.Handle, pid int) error {
	handle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	return windows.AssignProcessToJobObject(job, handle)
}

func resumeWindowsProcess(pid int) error {
	handle, err := windows.OpenProcess(windows.PROCESS_SUSPEND_RESUME, false, uint32(pid))
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	status, _, callErr := windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess").Call(uintptr(handle))
	if status != 0 {
		if callErr != nil && callErr != windows.ERROR_SUCCESS {
			return callErr
		}
		return syscall.Errno(status)
	}
	return nil
}

type pwshControlServer struct {
	name   string
	mu     sync.Mutex
	handle windows.Handle
	closed bool
}

func newPwshControlServer() (*pwshControlServer, error) {
	name := fmt.Sprintf("cyber-sh-%d-%s", os.Getpid(), randomHex(12))
	fullPath, err := windows.UTF16PtrFromString(`\\.\pipe\` + name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateNamedPipe(
		fullPath,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT,
		1,
		64<<10,
		64<<10,
		0,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("create pwsh control pipe: %w", err)
	}
	return &pwshControlServer{name: name, handle: handle}, nil
}

func (s *pwshControlServer) PipeName() string { return s.name }

func (s *pwshControlServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	h := s.handle
	s.handle = 0
	s.mu.Unlock()
	if h != 0 && h != windows.InvalidHandle {
		_ = windows.CancelIoEx(h, nil)
		_ = windows.CloseHandle(h)
	}
}

type cancelablePipeFile struct {
	file   *os.File
	handle windows.Handle
	once   sync.Once
}

func (c *cancelablePipeFile) Read(p []byte) (int, error)  { return c.file.Read(p) }
func (c *cancelablePipeFile) Write(p []byte) (int, error) { return c.file.Write(p) }
func (c *cancelablePipeFile) Close() error {
	var err error
	c.once.Do(func() {
		_ = windows.CancelIoEx(c.handle, nil)
		err = c.file.Close()
	})
	return err
}

func (s *pwshControlServer) Accept(ctx, hostCtx context.Context, expectedToken string, procDone <-chan struct{}) (io.WriteCloser, error) {
	s.mu.Lock()
	h := s.handle
	s.mu.Unlock()
	if h == 0 || h == windows.InvalidHandle {
		return nil, errors.New("pwsh control pipe closed")
	}

	ch := make(chan error, 1)
	go func() {
		err := windows.ConnectNamedPipe(h, nil)
		if errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			err = nil
		}
		ch <- err
	}()

	var callerDone <-chan struct{}
	if ctx != nil {
		callerDone = ctx.Done()
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	var waitErr error
	select {
	case waitErr = <-ch:
	case <-procDone:
		waitErr = fmt.Errorf("persistent pwsh exited before connecting")
	case <-hostCtx.Done():
		waitErr = hostCtx.Err()
	case <-callerDone:
		waitErr = ctx.Err()
	case <-timer.C:
		waitErr = fmt.Errorf("timed out waiting for persistent pwsh startup")
	}
	if waitErr != nil {
		s.Close()
		return nil, waitErr
	}

	// Transfer handle ownership to os.File.
	s.mu.Lock()
	s.closed = true
	s.handle = 0
	s.mu.Unlock()

	pipe := &cancelablePipeFile{
		file:   os.NewFile(uintptr(h), `\\.\pipe\`+s.name),
		handle: h,
	}
	line, err := bufio.NewReader(pipe).ReadString('\n')
	if err != nil {
		_ = pipe.Close()
		return nil, fmt.Errorf("read pwsh control handshake: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(line)), []byte(expectedToken)) != 1 {
		_ = pipe.Close()
		return nil, fmt.Errorf("invalid pwsh control handshake token")
	}
	return pipe, nil
}
