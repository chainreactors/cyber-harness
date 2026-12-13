package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/utils/proc"
)

// ShellInfo describes the native OS shell chosen for this host.
type ShellInfo struct {
	Kind   string // "bash", "sh", "pwsh", "cmd", "powershell"
	Binary string
	POSIX  bool
}

var detectedShell = sync.OnceValue(detectShell)

// DetectShell returns the host's native OS shell, resolved once per process.
func DetectShell() ShellInfo { return detectedShell() }

const (
	psUTF8Preamble = "[Console]::InputEncoding = [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false); $OutputEncoding = [System.Text.UTF8Encoding]::new($false); $global:LASTEXITCODE = 0\n"
	psExitEpilogue = "\nif (-not $?) { if ($LASTEXITCODE -and $LASTEXITCODE -ne 0) { exit $LASTEXITCODE }; exit 1 }"
)

func maxInlineScriptBytes() int {
	if runtime.GOOS == "windows" {
		// CreateProcessW limits lpCommandLine to 32,767 UTF-16 code units.
		return 16 << 10
	}
	// Linux MAX_ARG_STRLEN limits a single argv element to 128 KiB.
	return 64 << 10
}

func writeTempScript(pattern, content string) (string, error) {
	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	if _, err := io.WriteString(tmp, content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func buildShellCommand(shell ShellInfo, command, workDir string, env []string) (*exec.Cmd, func(), error) {
	cleanup := func() {}
	var cmd *exec.Cmd
	if len(command) > maxInlineScriptBytes() {
		var pattern, content string
		switch shell.Kind {
		case "pwsh", "powershell":
			pattern, content = "cyber-script-*.ps1", "\xef\xbb\xbf"+psUTF8Preamble+command+psExitEpilogue+"\n"
		case "cmd":
			pattern, content = "cyber-script-*.cmd", "@echo off\r\nchcp 65001 >nul\r\n"+command+"\r\n"
		default:
			pattern, content = "cyber-script-*.sh", command+"\n"
		}
		scriptPath, err := writeTempScript(pattern, content)
		if err != nil {
			return nil, cleanup, err
		}
		cleanup = func() { _ = os.Remove(scriptPath) }
		switch shell.Kind {
		case "pwsh", "powershell":
			cmd = exec.Command(shell.Binary, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", scriptPath)
		case "cmd":
			cmd = exec.Command(shell.Binary, "/D", "/Q", "/C", scriptPath)
		default:
			cmd = exec.Command(shell.Binary, scriptPath)
			env = preparePOSIXShellEnv(shell, env)
		}
	} else {
		switch shell.Kind {
		case "pwsh", "powershell":
			cmd = exec.Command(shell.Binary, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", psUTF8Preamble+command+psExitEpilogue)
		case "cmd":
			cmd = exec.Command(shell.Binary)
			setRawCmdLine(cmd, fmt.Sprintf(`cmd.exe /D /Q /S /C "chcp 65001 >nul & (%s)"`, command))
		default:
			cmd = exec.Command(shell.Binary, "-c", command)
			env = preparePOSIXShellEnv(shell, env)
		}
	}
	cmd.Dir = workDir
	cmd.Env = env
	return cmd, cleanup, nil
}

func (t *BashTool) nativeShellAttachment(command string, execution *coretool.Execution, options Options, drainBridge func() bool) proc.Attachment {
	return proc.AttachFunc(func(ctx context.Context) (*proc.Attached, error) {
		cmd, cleanupScript, err := buildShellCommand(t.Shell(), command, execution.Dir, execution.Env)
		if err != nil {
			return nil, err
		}

		var cleanupClosers []io.Closer
		closeCleanup := func() {
			for _, c := range cleanupClosers {
				_ = c.Close()
			}
			cleanupScript()
		}

		var stdinWrite *os.File
		if options.Stdin != nil {
			if file, ok := options.Stdin.(*os.File); ok {
				cmd.Stdin = file
			} else {
				sr, sw, err := os.Pipe()
				if err != nil {
					closeCleanup()
					return nil, err
				}
				cleanupClosers = append(cleanupClosers, sr, sw)
				cmd.Stdin = sr
				go func() {
					_, _ = io.Copy(sw, options.Stdin)
					_ = sw.Close()
				}()
			}
		} else if options.keepStdin || options.interactive {
			sr, sw, err := os.Pipe()
			if err != nil {
				closeCleanup()
				return nil, err
			}
			cleanupClosers = append(cleanupClosers, sr, sw)
			cmd.Stdin = sr
			stdinWrite = sw
		}

		sessionOutRead, sessionOutWrite, err := os.Pipe()
		if err != nil {
			closeCleanup()
			return nil, err
		}
		cleanupClosers = append(cleanupClosers, sessionOutRead, sessionOutWrite)

		var pumpWG sync.WaitGroup
		var childOutWrite, childErrWrite *os.File
		if options.Stdout == nil && options.Stderr == nil {
			cmd.Stdout = sessionOutWrite
			cmd.Stderr = sessionOutWrite
		} else {
			outRead, outWrite, err := os.Pipe()
			if err != nil {
				closeCleanup()
				return nil, err
			}
			errRead, errWrite, err := os.Pipe()
			if err != nil {
				_ = outRead.Close()
				_ = outWrite.Close()
				closeCleanup()
				return nil, err
			}
			cleanupClosers = append(cleanupClosers, outRead, outWrite, errRead, errWrite)
			cmd.Stdout = outWrite
			cmd.Stderr = errWrite
			childOutWrite, childErrWrite = outWrite, errWrite

			outDest := joinedWriter(sessionOutWrite, options.Stdout)
			errDest := joinedWriter(sessionOutWrite, options.Stderr)
			pumpWG.Add(2)
			go func() { defer pumpWG.Done(); defer outRead.Close(); _, _ = io.Copy(outDest, outRead) }()
			go func() { defer pumpWG.Done(); defer errRead.Close(); _, _ = io.Copy(errDest, errRead) }()
		}

		handle, err := startManagedProcess(cmd)
		if err != nil {
			closeCleanup()
			return nil, err
		}

		// Close parent copies of child pipe ends so EOF propagates cleanly.
		if sr, ok := cmd.Stdin.(*os.File); ok && sr != options.Stdin {
			_ = sr.Close()
		}
		if childOutWrite != nil {
			_ = childOutWrite.Close()
			_ = childErrWrite.Close()
			go func() { pumpWG.Wait(); _ = sessionOutWrite.Close() }()
		} else {
			_ = sessionOutWrite.Close()
		}

		exited := make(chan struct{})
		stopCancel := context.AfterFunc(ctx, func() { handle.Terminate(exited) })

		return &proc.Attached{
			Shape:  proc.ShapePipe,
			Output: sessionOutRead,
			Input:  stdinWrite,
			Proc:   &proc.Proc{PID: handle.PID()},
			Signal: handle.Signal,
			Wait: func() proc.Result {
				waitErr := cmd.Wait()
				close(exited)
				stopCancel()
				abandoned := drainBridge != nil && drainBridge()
				if abandoned {
					_ = handle.Signal(proc.SigKill)
				}
				handle.Release()
				cleanupScript()
				if childOutWrite != nil {
					pumpWG.Wait()
				}
				if abandoned && ctx.Err() == nil {
					code := 125
					return proc.Result{Err: fmt.Errorf("exit status %d", code), Exited: true, ExitCode: code, Status: &code}
				}
				return shellResultFromWait(waitErr)
			},
			Close: func() error {
				if stdinWrite != nil {
					return stdinWrite.Close()
				}
				return nil
			},
		}, nil
	})
}

func shellResultFromWait(err error) proc.Result {
	if err == nil {
		return proc.Result{Exited: true, ExitCode: 0}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return proc.Result{
			Err:      err,
			Exited:   true,
			ExitCode: exitErr.ExitCode(),
			Signal:   exitErrSignal(exitErr),
		}
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return proc.Result{Err: err, Exited: true, ExitCode: coded.ExitCode()}
	}
	return proc.Result{Err: err}
}

// quoteShellCommandLine formats an argv slice so the active native shell passes
// every token literally to the command without expansion or splitting.
func quoteShellCommandLine(shell ShellInfo, name string, args []string) string {
	switch shell.Kind {
	case "pwsh", "powershell":
		parts := make([]string, 0, len(args)+1)
		parts = append(parts, quotePowerShellArg(name))
		for _, arg := range args {
			parts = append(parts, quotePowerShellArg(arg))
		}
		return strings.Join(parts, " ")
	case "cmd":
		parts := make([]string, 0, len(args)+1)
		parts = append(parts, quoteCmdArg(name))
		for _, arg := range args {
			parts = append(parts, quoteCmdArg(arg))
		}
		return strings.Join(parts, " ")
	default:
		return coretool.JoinCommandLine(name, args)
	}
}

func quotePowerShellArg(arg string) string {
	if arg != "" && !strings.ContainsAny(arg, " \t\r\n\"'`$|;&<>(){}@#,;") {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "''") + "'"
}

func quoteCmdArg(arg string) string {
	if arg != "" && !strings.ContainsAny(arg, " \t\r\n\"&|<>^%()!") {
		return arg
	}
	// Escape backslashes before double quotes per Windows CommandLineToArgvW rules.
	var sb strings.Builder
	sb.WriteByte('"')
	slashes := 0
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '\\':
			slashes++
		case '"':
			sb.WriteString(strings.Repeat(`\`, slashes*2+1))
			sb.WriteByte('"')
			slashes = 0
		default:
			if slashes > 0 {
				sb.WriteString(strings.Repeat(`\`, slashes))
				slashes = 0
			}
			sb.WriteByte(arg[i])
		}
	}
	if slashes > 0 {
		sb.WriteString(strings.Repeat(`\`, slashes*2))
	}
	sb.WriteByte('"')
	return sb.String()
}
