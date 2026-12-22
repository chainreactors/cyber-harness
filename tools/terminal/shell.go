package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	// psUTF8Preamble sets UTF-8 console/pipe encoding safely (tolerant of headless
	// Windows services without a console handle) and removes built-in PowerShell
	// aliases (such as PS 5.1's curl -> Invoke-WebRequest) that would shadow
	// registered bridge commands on PATH. Ending with `$null = $true` resets `$?`
	// so psExitEpilogue never sees a stale false status on empty/comment scripts.
	psUTF8Preamble = "try { [Console]::InputEncoding = [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false) } catch {}; $OutputEncoding = [System.Text.UTF8Encoding]::new($false); if ($env:CYBER_CMD_BIN_DIR) { Get-ChildItem -LiteralPath $env:CYBER_CMD_BIN_DIR -Filter *.exe -ErrorAction SilentlyContinue | ForEach-Object { if (Test-Path ('Alias:' + $_.BaseName)) { Remove-Item ('Alias:' + $_.BaseName) -Force -ErrorAction SilentlyContinue } } }; $global:LASTEXITCODE = 0; $null = $true\n"
	psExitEpilogue = "\nif (-not $?) { if ($LASTEXITCODE -and $LASTEXITCODE -ne 0) { exit $LASTEXITCODE }; exit 1 }"

	orphanPumpIdleGrace  = 250 * time.Millisecond
	orphanPumpHardBudget = 5 * time.Second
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

func normalizeCRLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.ReplaceAll(s, "\n", "\r\n")
}

func withLogicalPWD(env []string, workDir string) []string {
	if workDir == "" {
		return env
	}
	if absDir, err := filepath.Abs(workDir); err == nil {
		return coretool.MergeEnv(env, []string{"PWD=" + absDir})
	}
	return env
}

func cmdTempScriptCommandLine(scriptPath string) string {
	return fmt.Sprintf(`cmd.exe /D /Q /V:OFF /S /C ""%s""`, scriptPath)
}

func cmdInlineCommandLine(command string) string {
	return fmt.Sprintf(`cmd.exe /D /Q /V:OFF /S /C "(chcp 65001 >nul 2>&1 || ver >nul) & %s"`, command)
}

func buildShellCommand(shell ShellInfo, command, workDir string, env []string) (*exec.Cmd, func(), error) {
	cleanup := func() {}
	var cmd *exec.Cmd
	useTempScript := len(command) > maxInlineScriptBytes() || (shell.Kind == "cmd" && strings.ContainsAny(command, "\r\n"))
	if useTempScript {
		var pattern, content string
		switch shell.Kind {
		case "pwsh", "powershell":
			pattern, content = "cyber-script-*.ps1", "\xef\xbb\xbf"+psUTF8Preamble+command+psExitEpilogue+"\n"
		case "cmd":
			pattern, content = "cyber-script-*.cmd", "@echo off\r\n(chcp 65001 >nul 2>&1 || ver >nul)\r\n"+normalizeCRLF(command)+"\r\n"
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
			cmd = exec.Command(shell.Binary, "/D", "/Q", "/V:OFF", "/S", "/C", scriptPath)
			setRawCmdLine(cmd, cmdTempScriptCommandLine(scriptPath))
		default:
			cmd = exec.Command(shell.Binary, scriptPath)
			env = preparePOSIXShellEnv(shell, withLogicalPWD(env, workDir))
		}
	} else {
		switch shell.Kind {
		case "pwsh", "powershell":
			cmd = exec.Command(shell.Binary, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", psUTF8Preamble+command+psExitEpilogue)
		case "cmd":
			cmd = exec.Command(shell.Binary, "/D", "/Q", "/V:OFF", "/S", "/C", command)
			setRawCmdLine(cmd, cmdInlineCommandLine(command))
		default:
			cmd = exec.Command(shell.Binary, "-c", command)
			env = preparePOSIXShellEnv(shell, withLogicalPWD(env, workDir))
		}
	}
	cmd.Dir = workDir
	cmd.Env = env
	return cmd, cleanup, nil
}

// pipeDrainReader wraps an OS pipe read end so EOF closes the FD immediately
// (preventing per-command FD leaks) and drainAfterExit bounds orphaned
// descendants holding the write end without ever interrupting a slow downstream
// writer or an active read burst.
//
// readState encodes:
//   -1 : EOF or closed
//    0 : outside f.Read (e.g. flushing bytes to a downstream writer)
//   >0 : UnixNano timestamp when the current f.Read call started
type pipeDrainReader struct {
	f         *os.File
	readState atomic.Int64
	exitTime  atomic.Int64
	mu        sync.Mutex
	closed    bool
	eof       chan struct{}
}

func newPipeDrainReader(f *os.File) *pipeDrainReader {
	return &pipeDrainReader{f: f, eof: make(chan struct{})}
}

func (r *pipeDrainReader) Read(p []byte) (int, error) {
	r.readState.Store(time.Now().UnixNano())
	n, err := r.f.Read(p)
	if err != nil {
		r.readState.Store(-1)
		_ = r.closeNow()
		return n, err
	}
	r.readState.Store(0)
	return n, nil
}

func (r *pipeDrainReader) markProcessExited() {
	r.exitTime.CompareAndSwap(0, time.Now().UnixNano())
}

func (r *pipeDrainReader) closeNow() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.readState.Store(-1)
	close(r.eof)
	r.mu.Unlock()
	return r.f.Close()
}

func (r *pipeDrainReader) drainAfterExit() error {
	r.markProcessExited()
	select {
	case <-r.eof:
		return nil
	default:
	}
	var readBlocked time.Duration
	lastTick := time.Now()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.eof:
			return nil
		case now := <-ticker.C:
			dt := now.Sub(lastTick)
			lastTick = now
			state := r.readState.Load()
			if state < 0 {
				return nil
			}
			if state > 0 {
				readBlocked += dt
				idleSince := max(state, r.exitTime.Load())
				if now.Sub(time.Unix(0, idleSince)) >= orphanPumpIdleGrace || readBlocked >= orphanPumpHardBudget {
					return r.closeNow()
				}
			}
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (t *BashTool) nativeShellAttachment(parentCtx context.Context, command string, execution *coretool.Execution, options Options, bridge *CommandBridge) proc.Attachment {
	return proc.AttachFunc(func(runCtx context.Context) (*proc.Attached, error) {
		ctxID := bindBridgeEnv(runCtx, bridge, execution)
		drainBridge := func(onAbandoned func()) bool { return bridge.DrainContext(ctxID, onAbandoned) }

		cmd, cleanupScript, err := buildShellCommand(t.Shell(), command, execution.Dir, execution.Env)
		if err != nil {
			drainBridge(nil)
			return nil, err
		}
		if wrap := coretool.ShellProcessWrapperFromContext(parentCtx); wrap != nil {
			release, err := wrap(cmd)
			if err != nil {
				cleanupScript()
				drainBridge(nil)
				return nil, err
			}
			removeScript := cleanupScript
			cleanupScript = func() { removeScript(); release() }
		}

		var cleanupClosers []io.Closer
		closeCleanup := func() {
			for _, c := range cleanupClosers {
				_ = c.Close()
			}
			cleanupScript()
			drainBridge(nil)
		}

		var stdinWrite *os.File
		var stdinCopyWrite *os.File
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
				stdinCopyWrite = sw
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

		var outRead, outWrite, errRead, errWrite *os.File
		separateStreams := options.Stdout != nil || options.Stderr != nil
		if !separateStreams {
			cmd.Stdout = sessionOutWrite
			cmd.Stderr = sessionOutWrite
		} else {
			outRead, outWrite, err = os.Pipe()
			if err != nil {
				closeCleanup()
				return nil, err
			}
			cleanupClosers = append(cleanupClosers, outRead, outWrite)
			errRead, errWrite, err = os.Pipe()
			if err != nil {
				closeCleanup()
				return nil, err
			}
			cleanupClosers = append(cleanupClosers, errRead, errWrite)
			cmd.Stdout = outWrite
			cmd.Stderr = errWrite
		}

		hardStop := func() bool {
			if parentCtx.Err() != nil || errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				return true
			}
			t.processMu.Lock()
			closing := t.processClosed
			t.processMu.Unlock()
			return closing
		}
		handle, err := startManagedProcess(cmd, hardStop)
		if err != nil {
			closeCleanup()
			return nil, err
		}

		// Close parent copies of child pipe ends so EOF propagates cleanly.
		if sr, ok := cmd.Stdin.(*os.File); ok && sr != options.Stdin {
			_ = sr.Close()
		}
		if stdinCopyWrite != nil {
			go func(w *os.File, src io.Reader) {
				_, _ = io.Copy(w, src)
				_ = w.Close()
			}(stdinCopyWrite, options.Stdin)
		}

		var pumpDone chan struct{}
		var outReader, errReader *pipeDrainReader
		if separateStreams {
			_ = outWrite.Close()
			_ = errWrite.Close()
			var userOutMu sync.Mutex
			var outExtra, errExtra io.Writer
			if options.Stdout != nil {
				outExtra = lockedWriter{mu: &userOutMu, w: options.Stdout}
			}
			if options.Stderr != nil {
				errExtra = lockedWriter{mu: &userOutMu, w: options.Stderr}
			}
			outDest := joinedWriter(sessionOutWrite, outExtra)
			errDest := joinedWriter(sessionOutWrite, errExtra)
			outReader = newPipeDrainReader(outRead)
			errReader = newPipeDrainReader(errRead)
			pumpDone = make(chan struct{})
			var pumpWG sync.WaitGroup
			pumpWG.Add(2)
			go func() {
				defer pumpWG.Done()
				defer func() { _ = outReader.closeNow() }()
				_, _ = io.Copy(outDest, outReader)
			}()
			go func() {
				defer pumpWG.Done()
				defer func() { _ = errReader.closeNow() }()
				_, _ = io.Copy(errDest, errReader)
			}()
			go func() { pumpWG.Wait(); _ = sessionOutWrite.Close(); close(pumpDone) }()
		} else {
			_ = sessionOutWrite.Close()
		}

		sessionReader := newPipeDrainReader(sessionOutRead)
		var closeOnce sync.Once
		var closeErr error
		closeAttachment := func() error {
			closeOnce.Do(func() {
				var errs []error
				if stdinWrite != nil {
					if err := stdinWrite.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
						errs = append(errs, err)
					}
				}
				if stdinCopyWrite != nil {
					_ = stdinCopyWrite.Close()
				}
				if outReader != nil {
					_ = outReader.closeNow()
				}
				if errReader != nil {
					_ = errReader.closeNow()
				}
				if err := sessionReader.drainAfterExit(); err != nil && !errors.Is(err, os.ErrClosed) {
					errs = append(errs, err)
				}
				handle.Release()
				closeErr = errors.Join(errs...)
			})
			return closeErr
		}

		return &proc.Attached{
			Shape:  proc.ShapePipe,
			Output: sessionReader,
			Input:  stdinWrite,
			Proc:   &proc.Proc{PID: handle.PID()},
			Signal: handle.Signal,
			Wait: func() proc.Result {
				waitErr := cmd.Wait()
				handle.MarkExited()
				abandoned := drainBridge != nil && drainBridge(handle.KillGroup)
				// Sweep any orphaned descendants still alive in the process group / Job Object.
				handle.KillGroup()
				cleanupScript()
				sessionReader.markProcessExited()
				if pumpDone != nil {
					outReader.markProcessExited()
					errReader.markProcessExited()
					var drainWG sync.WaitGroup
					drainWG.Add(2)
					go func() { defer drainWG.Done(); _ = outReader.drainAfterExit() }()
					go func() { defer drainWG.Done(); _ = errReader.drainAfterExit() }()
					drainWG.Wait()
					<-pumpDone
				}
				if abandoned && waitErr == nil && runCtx.Err() == nil {
					code := 125
					return proc.Result{Err: fmt.Errorf("exit status %d", code), Exited: true, ExitCode: code, Status: &code}
				}
				return shellResultFromWait(waitErr)
			},
			Close: closeAttachment,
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

func isPSSingleQuote(r rune) bool {
	return r == '\'' || r == '‘' || r == '’' || r == '‚' || r == '‛'
}

func isPSDoubleQuote(r rune) bool {
	return r == '"' || r == '“' || r == '”' || r == '„'
}

// extractSimpleCommand parses command as a single simple command invocation
// with no shell operators, pipelines, redirections, command substitutions,
// globs, tilde expansions, or leading env assignments. When allowSimpleVars is
// true, simple variable references (e.g. $ID, %ID%) are allowed in argument
// positions after the command name (used to classify top-level tmux control
// invocations); command substitutions such as $(...) and `...` are always rejected.
func extractSimpleCommand(command string, shell ShellInfo, allowSimpleVars bool) ([]string, bool) {
	var tokens []string
	var current strings.Builder
	var quote rune
	escaped := false
	hasToken := false
	tokenHasVar := false
	tokenQuoted := false
	firstTokenHasVar := false
	firstTokenQuoted := false
	seenCommandEnd := false

	isCmd := shell.Kind == "cmd"
	isPS := shell.Kind == "pwsh" || shell.Kind == "powershell"
	isPOSIX := !isCmd && !isPS

	flushToken := func() bool {
		if !hasToken {
			return true
		}
		tok := current.String()
		if isPS && !tokenQuoted && (tok == "--" || tok == "--%") {
			return false
		}
		if len(tokens) == 0 {
			firstTokenHasVar = tokenHasVar
			firstTokenQuoted = tokenQuoted
		}
		tokens = append(tokens, tok)
		current.Reset()
		hasToken = false
		tokenHasVar = false
		tokenQuoted = false
		return true
	}

	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		r := runes[i]

		if quote != 0 {
			if isPS && isPSSingleQuote(quote) {
				if isPSSingleQuote(r) {
					if i+1 < len(runes) && isPSSingleQuote(runes[i+1]) {
						current.WriteRune(runes[i+1])
						i++
						continue
					}
					quote = 0
					continue
				}
				current.WriteRune(r)
				continue
			}
			if isPOSIX && quote == '\'' {
				if r == '\'' {
					quote = 0
				} else {
					current.WriteRune(r)
				}
				continue
			}
			if isCmd && quote == '"' {
				if r == '"' {
					if i+1 < len(runes) && runes[i+1] == '"' {
						return nil, false
					}
					quote = 0
					continue
				}
				if r == '\\' && i+1 < len(runes) && runes[i+1] == '"' {
					return nil, false
				}
				if r == '%' || r == '!' {
					if !allowSimpleVars {
						return nil, false
					}
					tokenHasVar = true
				}
				current.WriteRune(r)
				continue
			}
			if isPS && isPSDoubleQuote(quote) {
				if escaped {
					switch r {
					case '`', '"', '$':
						current.WriteRune(r)
					default:
						// Leave PowerShell special escapes (`n, `t, `u{...}) to PowerShell.
						return nil, false
					}
					escaped = false
					continue
				}
				if r == '`' {
					escaped = true
					continue
				}
				if isPSDoubleQuote(r) {
					if i+1 < len(runes) && isPSDoubleQuote(runes[i+1]) {
						current.WriteRune('"')
						i++
						continue
					}
					quote = 0
					continue
				}
				if r == '$' && i+1 < len(runes) && !strings.ContainsRune(" \t\r\n", runes[i+1]) && !isPSDoubleQuote(runes[i+1]) {
					if runes[i+1] == '(' || !allowSimpleVars {
						return nil, false
					}
					tokenHasVar = true
				}
				current.WriteRune(r)
				continue
			}
			// POSIX double-quoted string.
			if escaped {
				switch r {
				case '\\', '"', '$', '`':
					current.WriteRune(r)
				case '\n':
				case '\r':
					if i+1 < len(runes) && runes[i+1] == '\n' {
						i++
					}
				default:
					current.WriteRune('\\')
					current.WriteRune(r)
				}
				escaped = false
				continue
			}
			if r == '\\' {
				escaped = true
				continue
			}
			if r == '"' {
				quote = 0
				continue
			}
			if r == '`' {
				return nil, false
			}
			if r == '$' && i+1 < len(runes) && !strings.ContainsRune(" \t\r\n\"", runes[i+1]) {
				if runes[i+1] == '(' || !allowSimpleVars {
					return nil, false
				}
				tokenHasVar = true
			}
			current.WriteRune(r)
			continue
		}

		// Outside quotes.
		if escaped {
			if r == '\n' {
				escaped = false
				continue
			}
			if r == '\r' {
				if i+1 < len(runes) && runes[i+1] == '\n' {
					i++
				}
				escaped = false
				continue
			}
			current.WriteRune(r)
			hasToken = true
			tokenQuoted = true
			escaped = false
			continue
		}

		if r == '\n' || r == '\r' {
			if !flushToken() {
				return nil, false
			}
			if len(tokens) > 0 {
				seenCommandEnd = true
			}
			continue
		}
		if r == ' ' || r == '\t' {
			if !flushToken() {
				return nil, false
			}
			continue
		}
		if !isCmd && r == '#' && !hasToken {
			for i < len(runes) && runes[i] != '\n' {
				i++
			}
			if len(tokens) > 0 {
				seenCommandEnd = true
			}
			continue
		}
		// Any token on a subsequent line means a multi-command script.
		if seenCommandEnd {
			return nil, false
		}

		if isCmd {
			if r == '"' {
				quote = r
				hasToken = true
				tokenQuoted = true
				continue
			}
			if strings.ContainsRune("|&;<>()^*?", r) {
				return nil, false
			}
			if r == '%' || r == '!' {
				if !allowSimpleVars {
					return nil, false
				}
				tokenHasVar = true
			}
			current.WriteRune(r)
			hasToken = true
			continue
		}

		if isPS {
			if isPSSingleQuote(r) || isPSDoubleQuote(r) {
				quote = r
				hasToken = true
				tokenQuoted = true
				continue
			}
			if strings.ContainsRune("|&;<>()`*?[]{}!@,", r) {
				return nil, false
			}
			if r == ':' && !tokenQuoted && strings.HasPrefix(current.String(), "-") {
				return nil, false
			}
			if r == '$' && i+1 < len(runes) && !strings.ContainsRune(" \t\r\n", runes[i+1]) {
				if runes[i+1] == '(' || !allowSimpleVars {
					return nil, false
				}
				if runes[i+1] == '{' {
					end, ok := scanBracedVar(runes, i)
					if !ok {
						return nil, false
					}
					current.WriteString(string(runes[i : end+1]))
					tokenHasVar = true
					hasToken = true
					i = end
					continue
				}
				tokenHasVar = true
			}
			current.WriteRune(r)
			hasToken = true
			continue
		}

		// POSIX unquoted.
		if r == '\\' {
			escaped = true
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			hasToken = true
			tokenQuoted = true
			continue
		}
		if strings.ContainsRune("|&;<>()`*?[]{}!", r) {
			return nil, false
		}
		if r == '$' && i+1 < len(runes) && !strings.ContainsRune(" \t\r\n", runes[i+1]) {
			if runes[i+1] == '(' || !allowSimpleVars {
				return nil, false
			}
			if runes[i+1] == '{' {
				end, ok := scanBracedVar(runes, i)
				if !ok {
					return nil, false
				}
				current.WriteString(string(runes[i : end+1]))
				tokenHasVar = true
				hasToken = true
				i = end
				continue
			}
			tokenHasVar = true
		}
		if r == '~' && !hasToken {
			return nil, false
		}
		current.WriteRune(r)
		hasToken = true
	}

	if escaped {
		if !isPOSIX {
			return nil, false
		}
		current.WriteRune('\\')
		hasToken = true
	}
	if quote != 0 {
		return nil, false
	}
	if !flushToken() {
		return nil, false
	}
	if len(tokens) == 0 || tokens[0] == "" || firstTokenHasVar || strings.Contains(tokens[0], "=") {
		return nil, false
	}
	if isCmd && !firstTokenQuoted && strings.HasPrefix(tokens[0], "@") {
		return nil, false
	}
	return tokens, true
}

func scanBracedVar(runes []rune, start int) (int, bool) {
	end := start + 2
	for end < len(runes) && runes[end] != '}' {
		ch := runes[end]
		if strings.ContainsRune(" \t\r\n|&;<>()`*?[]!{", ch) || (ch == '$' && end+1 < len(runes) && runes[end+1] == '(') {
			return 0, false
		}
		end++
	}
	if end >= len(runes) || end == start+2 {
		return 0, false
	}
	return end, true
}

var posixShellBuiltins = map[string]struct{}{
	"!": {}, ".": {}, ":": {}, "[": {}, "[[": {}, "]]": {}, "{": {}, "}": {},
	"alias": {}, "bg": {}, "break": {}, "builtin": {}, "case": {}, "cd": {},
	"command": {}, "continue": {}, "coproc": {}, "declare": {}, "dirs": {},
	"disown": {}, "do": {}, "done": {}, "elif": {}, "else": {}, "enable": {},
	"esac": {}, "eval": {}, "exec": {}, "exit": {}, "export": {}, "fc": {},
	"fg": {}, "fi": {}, "for": {}, "function": {}, "getopts": {}, "hash": {},
	"help": {}, "history": {}, "if": {}, "in": {}, "jobs": {}, "let": {},
	"local": {}, "logout": {}, "mapfile": {}, "popd": {}, "pushd": {},
	"read": {}, "readarray": {}, "readonly": {}, "return": {}, "select": {},
	"set": {}, "shift": {}, "shopt": {}, "source": {}, "suspend": {},
	"then": {}, "time": {}, "times": {}, "trap": {}, "type": {}, "typeset": {},
	"ulimit": {}, "umask": {}, "unalias": {}, "unset": {}, "until": {},
	"wait": {}, "while": {},
}

var cmdShellBuiltins = map[string]struct{}{
	"assoc": {}, "break": {}, "call": {}, "cd": {}, "chdir": {}, "cls": {}, "color": {},
	"copy": {}, "date": {}, "del": {}, "dir": {}, "echo": {}, "endlocal": {}, "erase": {},
	"exit": {}, "for": {}, "ftype": {}, "goto": {}, "if": {}, "md": {}, "mkdir": {},
	"mklink": {}, "move": {}, "path": {}, "pause": {}, "popd": {}, "prompt": {}, "pushd": {},
	"rd": {}, "rem": {}, "ren": {}, "rename": {}, "rmdir": {}, "set": {}, "setlocal": {},
	"shift": {}, "start": {}, "time": {}, "title": {}, "type": {}, "ver": {}, "verify": {},
	"vol": {},
}

var powershellBuiltins = map[string]struct{}{
	"cat": {}, "clear": {}, "cp": {}, "curl": {}, "echo": {}, "fl": {}, "ft": {},
	"gc": {}, "gci": {}, "gi": {}, "gl": {}, "gm": {}, "gp": {}, "h": {}, "history": {},
	"irm": {}, "iwr": {}, "kill": {}, "ls": {}, "man": {}, "mi": {}, "mv": {}, "ni": {},
	"oh": {}, "ps": {}, "pwd": {}, "ri": {}, "rm": {}, "rni": {}, "sc": {}, "select": {},
	"sl": {}, "sleep": {}, "sort": {}, "sp": {}, "tee": {}, "wget": {}, "where": {}, "write": {},
}

func isShellBuiltin(shell ShellInfo, name string) bool {
	if name == "" || strings.ContainsAny(name, `/\`) {
		return false
	}
	switch shell.Kind {
	case "cmd":
		_, ok := cmdShellBuiltins[strings.ToLower(name)]
		return ok
	case "pwsh", "powershell":
		lower := strings.ToLower(name)
		if _, ok := cmdShellBuiltins[lower]; ok {
			return true
		}
		if _, ok := posixShellBuiltins[lower]; ok {
			return true
		}
		if _, ok := powershellBuiltins[lower]; ok {
			return true
		}
		// PowerShell Verb-Noun cmdlets/functions (e.g. Start-Sleep, Get-ChildItem)
		// contain a hyphen and do not resolve as executables on PATH.
		if strings.ContainsRune(name, '-') && !strings.HasPrefix(name, "-") && !strings.HasSuffix(name, "-") {
			if _, err := exec.LookPath(name); err != nil {
				return true
			}
		}
		return false
	default:
		_, ok := posixShellBuiltins[name]
		return ok
	}
}

// quoteShellCommandLine formats an argv slice so the active native shell passes
// every token literally to the command without expansion or splitting.
func quoteShellCommandLine(shell ShellInfo, name string, args []string) string {
	switch shell.Kind {
	case "pwsh", "powershell":
		legacyPS5 := shell.Kind == "powershell"
		parts := make([]string, 0, len(args)+2)
		if isSafeUnquotedPSCommand(name) {
			parts = append(parts, name)
		} else {
			parts = append(parts, "&", singleQuotePowerShell(name))
		}
		for _, arg := range args {
			parts = append(parts, quotePowerShellArg(arg, legacyPS5))
		}
		return strings.Join(parts, " ")
	case "cmd":
		line := joinCmdCommandLine(name, args, false)
		if len(line) > maxInlineScriptBytes() {
			line = joinCmdCommandLine(name, args, true)
			if len(line) <= maxInlineScriptBytes() {
				line += "\r\n"
			}
		}
		return line
	default:
		return coretool.JoinCommandLine(name, args)
	}
}

func joinCmdCommandLine(name string, args []string, batchMode bool) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, quoteCmdArgMode(name, batchMode))
	for _, arg := range args {
		parts = append(parts, quoteCmdArgMode(arg, batchMode))
	}
	return strings.Join(parts, " ")
}

func isSafeUnquotedPowerShell(arg string) bool {
	if arg == "" || arg == "--" || arg == "--%" {
		return false
	}
	// PowerShell parameter binding merges "-flag:" with the following argument
	// when left unquoted.
	if strings.HasPrefix(arg, "-") && strings.ContainsRune(arg, ':') {
		return false
	}
	for i := 0; i < len(arg); i++ {
		c := arg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '/' || c == '\\' || c == '.' || c == '-' || c == ':' {
			continue
		}
		return false
	}
	return true
}

func isSafeUnquotedPSCommand(name string) bool {
	if !isSafeUnquotedPowerShell(name) {
		return false
	}
	c := name[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func singleQuotePowerShell(arg string) string {
	var sb strings.Builder
	sb.Grow(len(arg) + 4)
	sb.WriteByte('\'')
	for _, r := range arg {
		switch r {
		case '\'', '‘', '’', '‚', '‛':
			// PowerShell treats all five quote runes as single-quote delimiters.
			sb.WriteRune(r)
			sb.WriteRune(r)
		default:
			sb.WriteRune(r)
		}
	}
	sb.WriteByte('\'')
	return sb.String()
}

func quotePowerShellArg(arg string, legacyPS5 bool) string {
	if isSafeUnquotedPowerShell(arg) {
		return arg
	}
	if legacyPS5 {
		if arg == "" {
			return `'""'`
		}
		// Windows PowerShell 5.1 strips raw '"' and fails to double trailing '\'
		// when wrapping whitespace-containing arguments for CommandLineToArgvW.
		if strings.ContainsRune(arg, '"') || (strings.HasSuffix(arg, `\`) && strings.ContainsAny(arg, " \t")) {
			arg = escapeLegacyPS5NativeArg(arg)
		}
	}
	return singleQuotePowerShell(arg)
}

func escapeLegacyPS5NativeArg(arg string) string {
	hasSpace := strings.ContainsAny(arg, " \t")
	var sb strings.Builder
	sb.Grow(len(arg) + 4)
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
		if hasSpace {
			sb.WriteString(strings.Repeat(`\`, slashes*2))
		} else {
			sb.WriteString(strings.Repeat(`\`, slashes))
		}
	}
	return sb.String()
}

func isSafeUnquotedCmd(arg string) bool {
	if arg == "" || arg[0] == '@' {
		return false
	}
	for i := 0; i < len(arg); i++ {
		c := arg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '/' || c == '\\' || c == '.' || c == '-' || c == ':' || c == '@' || c == '+' {
			continue
		}
		return false
	}
	return true
}

// quoteCmdArgMode quotes arg for cmd.exe /C followed by Windows CommandLineToArgvW.
// Raw CR/LF cannot survive a cmd.exe command line and would inject new commands,
// so they are neutralized to spaces. Literal '"' is emitted outside cmd quotes
// as \^" and literal '%' is emitted outside cmd quotes as ^% (or as %% inside
// quotes when batchMode targets a .cmd batch script, where ^% does not inhibit
// %VAR% expansion). Pending backslashes before opening a new quoted segment are
// emitted AFTER the opening '"' so they can never escape it for CommandLineToArgvW.
func quoteCmdArgMode(arg string, batchMode bool) string {
	if strings.ContainsAny(arg, "\r\n") {
		arg = strings.ReplaceAll(arg, "\r\n", " ")
		arg = strings.ReplaceAll(arg, "\r", " ")
		arg = strings.ReplaceAll(arg, "\n", " ")
	}
	if isSafeUnquotedCmd(arg) {
		return arg
	}
	if arg == "" {
		return `""`
	}
	var sb strings.Builder
	sb.Grow(len(arg) + 8)
	inQuote := false
	slashes := 0
	flushSlashes := func(double bool) {
		if slashes == 0 {
			return
		}
		if double {
			sb.WriteString(strings.Repeat(`\`, slashes*2))
		} else {
			sb.WriteString(strings.Repeat(`\`, slashes))
		}
		slashes = 0
	}
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '\\':
			slashes++
		case '"':
			if inQuote {
				flushSlashes(true)
				sb.WriteByte('"')
				inQuote = false
			} else {
				flushSlashes(true)
			}
			sb.WriteString(`\^"`)
		case '%':
			if batchMode {
				if !inQuote {
					sb.WriteByte('"')
					inQuote = true
				}
				flushSlashes(false)
				sb.WriteString(`%%`)
			} else {
				if inQuote {
					flushSlashes(true)
					sb.WriteByte('"')
					inQuote = false
				} else {
					flushSlashes(false)
				}
				sb.WriteString(`^%`)
			}
		default:
			if !inQuote {
				sb.WriteByte('"')
				inQuote = true
			}
			flushSlashes(false)
			sb.WriteByte(arg[i])
		}
	}
	if inQuote {
		flushSlashes(true)
		sb.WriteByte('"')
	} else {
		flushSlashes(false)
	}
	return sb.String()
}
