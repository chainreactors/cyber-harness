//go:build windows

package terminal

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	coretool "github.com/chainreactors/cyber/core/tool"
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
// skipping System32\bash.exe (WSL launcher) and WindowsApps stubs, preferring
// Git\usr\bin\bash.exe so POSIX coreutils (find/sort/awk/xargs) sit alongside it.
func findWin32Bash() string {
	var candidates []string
	if git, err := exec.LookPath("git.exe"); err == nil {
		root := filepath.Dir(filepath.Dir(git))
		candidates = append(candidates,
			filepath.Join(root, "usr", "bin", "bash.exe"),
			filepath.Join(root, "bin", "bash.exe"),
		)
	}
	if p, err := exec.LookPath("bash.exe"); err == nil {
		// If PATH points at Git\bin\bash.exe, prefer sibling Git\usr\bin\bash.exe.
		if strings.EqualFold(filepath.Base(filepath.Dir(p)), "bin") {
			usrBin := filepath.Join(filepath.Dir(filepath.Dir(p)), "usr", "bin", "bash.exe")
			candidates = append(candidates, usrBin)
		}
		candidates = append(candidates, p)
	}
	for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LOCALAPPDATA")} {
		if root == "" {
			continue
		}
		candidates = append(candidates,
			filepath.Join(root, "Git", "usr", "bin", "bash.exe"),
			filepath.Join(root, "Git", "bin", "bash.exe"),
			filepath.Join(root, "Programs", "Git", "usr", "bin", "bash.exe"),
			filepath.Join(root, "Programs", "Git", "bin", "bash.exe"),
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

func posixToolDirs(shellBinary string) []string {
	dir := filepath.Dir(shellBinary)
	dirs := []string{dir}
	// If shellBinary is ...\Git\bin\bash.exe, also include ...\Git\usr\bin so
	// POSIX find/sort/awk/xargs beat C:\Windows\System32.
	if strings.EqualFold(filepath.Base(dir), "bin") {
		usrBin := filepath.Join(filepath.Dir(dir), "usr", "bin")
		if info, err := os.Stat(usrBin); err == nil && info.IsDir() && !strings.EqualFold(filepath.Clean(usrBin), filepath.Clean(dir)) {
			dirs = []string{usrBin, dir}
		}
	}
	return dirs
}

func preparePOSIXShellEnv(shell ShellInfo, env []string) []string {
	if shell.Binary == "" {
		return env
	}
	env = coretool.MergeEnv(env, []string{"MSYS_NO_PATHCONV=1", "MSYS2_ARG_CONV_EXCL=*"})
	// Place Win32 bash's usr\bin and bin dirs immediately after CYBER_CMD_BIN_DIR
	// (so our shims stay #1, while Win32 bash/sh/find/sort/awk beat System32).
	toolDirs := posixToolDirs(shell.Binary)
	binDir, _ := coretool.LookupEnv(env, bridgeBinDirEnv)
	sep := string(os.PathListSeparator)
	isToolDir := func(p string) bool {
		cp := filepath.Clean(p)
		for _, td := range toolDirs {
			if strings.EqualFold(cp, filepath.Clean(td)) {
				return true
			}
		}
		return false
	}
	pathIdx := -1
	pathKey := "PATH"
	pathVal := ""
	for i, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATH") {
			pathIdx = i
			pathKey = k
			pathVal = v
			break
		}
	}
	if pathIdx < 0 {
		// Preserve both existing system PATH entries and Windows' exact key casing
		// (typically "Path") so EnvInherit merges never wipe System32 or emit
		// duplicate Path/PATH entries.
		for _, kv := range os.Environ() {
			if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATH") {
				pathKey = k
				pathVal = v
				break
			}
		}
	}
	parts := filepath.SplitList(pathVal)
	filtered := make([]string, 0, len(parts)+len(toolDirs))
	inserted := false
	for _, p := range parts {
		if p == "" || isToolDir(p) {
			continue
		}
		filtered = append(filtered, p)
		if !inserted && binDir != "" && strings.EqualFold(filepath.Clean(p), filepath.Clean(binDir)) {
			filtered = append(filtered, toolDirs...)
			inserted = true
		}
	}
	if !inserted {
		filtered = append(append([]string(nil), toolDirs...), filtered...)
	}
	entry := pathKey + "=" + strings.Join(filtered, sep)
	if pathIdx >= 0 {
		env[pathIdx] = entry
		return env
	}
	return append(env, entry)
}

type managedProcess struct {
	mu       sync.Mutex
	pid      int
	job      windows.Handle
	exited   bool
	released bool
	hardStop func() bool
}

func startManagedProcess(cmd *exec.Cmd, hardStop func() bool) (*managedProcess, error) {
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
	return &managedProcess{pid: pid, job: job, hardStop: hardStop}, nil
}

func (p *managedProcess) PID() int { return p.pid }

func (p *managedProcess) Signal(sig proc.Signal) error {
	if sig == proc.SigInterrupt {
		// On timeout, parent cancellation, or shutdown, terminate the entire Job
		// Object immediately instead of sending CTRL_BREAK_EVENT (which Git Bash
		// may deliver only to the foreground child and continue running subsequent
		// commands in a script).
		if p.hardStop != nil && p.hardStop() {
			p.KillGroup()
			return nil
		}
		p.mu.Lock()
		pid := p.pid
		skip := pid <= 0 || p.exited || p.released
		p.mu.Unlock()
		if skip {
			return nil
		}
		kernel := windows.NewLazySystemDLL("kernel32.dll")
		ok, _, err := kernel.NewProc("GenerateConsoleCtrlEvent").Call(windows.CTRL_BREAK_EVENT, uintptr(pid))
		if ok == 0 {
			if err != nil && err != windows.ERROR_SUCCESS {
				return err
			}
			return proc.ErrUnsupported
		}
		return nil
	}
	p.KillGroup()
	return nil
}

func (p *managedProcess) MarkExited() {
	p.mu.Lock()
	p.exited = true
	p.mu.Unlock()
}

func (p *managedProcess) KillGroup() {
	p.mu.Lock()
	if p.released {
		p.mu.Unlock()
		return
	}
	if p.job != 0 {
		_ = windows.TerminateJobObject(p.job, 1)
		p.mu.Unlock()
		return
	}
	// Without a job object, only invoke taskkill while the leader PID is not yet reaped.
	pid := 0
	if !p.exited && p.pid > 0 {
		pid = p.pid
	}
	p.mu.Unlock()
	if pid > 0 {
		_ = exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run()
	}
}

func (p *managedProcess) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return
	}
	p.released = true
	if p.job != 0 {
		_ = windows.CloseHandle(p.job)
		p.job = 0
	}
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
