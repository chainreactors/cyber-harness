package terminal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	procbus "github.com/chainreactors/cyber/core/proc"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/utils/proc"
)

const (
	// persistentShellKind tags long-lived shell workers owned by procbus.Manager
	// so tmux ls stays focused on user and backgrounded sessions while Manager
	// owns their real PID, signals, lifecycle, and shutdown.
	persistentShellKind     = "shell-worker"
	maxIdlePersistentShells = 2
	busyReplenishDelay      = 150 * time.Millisecond
	extraIdleShellTTL       = 60 * time.Second
	sentinelSep             = '\x1e'
)

func supportsPersistentShell(shell ShellInfo) bool {
	switch shell.Kind {
	case "bash", "sh", "pwsh", "powershell":
		return shell.Binary != ""
	default:
		return false
	}
}

type envEntry struct {
	key, value string
}

type persistentShell struct {
	id           string
	pid          int
	shell        ShellInfo
	baseEnv      map[string]envEntry
	stdout       *sentinelReader
	stderr       *sentinelReader
	ctlWriter    *bufio.Writer // pwsh Named Pipe writer; nil for POSIX (uses tasks.Write)
	signal       func(proc.Signal) error
	closeControl func()
	alive        atomic.Bool

	timerMu   sync.Mutex
	idleTimer *time.Timer
}

func (w *persistentShell) stopIdleTimer() {
	w.timerMu.Lock()
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
	w.timerMu.Unlock()
}

type shellWarmup struct {
	shell   ShellInfo
	done    chan struct{}
	worker  *persistentShell
	err     error
	claimed atomic.Bool
}

type pwshRequest struct {
	ID     string            `json:"id"`
	Dir    string            `json:"dir"`
	Env    map[string]string `json:"env,omitempty"`
	Unset  []string          `json:"unset,omitempty"`
	Script string            `json:"script"`
}

// Native in-memory POSIX shell loops (zero temp script files per command).
// Bash uses NUL-delimited read for O(N) single-pass ingestion of arbitrary
// multi-line/large scripts; POSIX sh falls back to a per-command delimiter line.
const (
	bashWorkerBootstrap = `while IFS= read -r -d '' __cyber_id && IFS= read -r -d '' __cyber_src; do
  ( eval "$__cyber_src" ) </dev/null
  __cyber_ec=$?
  printf '\036__CYBER_EOF_%s__:%d\036' "$__cyber_id" "$__cyber_ec"
  printf '\036__CYBER_EOF_%s__\036' "$__cyber_id" >&2
done`

	shWorkerBootstrap = `while IFS= read -r __cyber_id; do
  [ -z "$__cyber_id" ] && continue
  __cyber_end="__CYBER_END_${__cyber_id}__"
  __cyber_src=""
  while IFS= read -r __cyber_ln; do
    [ "$__cyber_ln" = "$__cyber_end" ] && break
    __cyber_src="${__cyber_src}${__cyber_ln}
"
  done
  ( eval "$__cyber_src" ) </dev/null
  __cyber_ec=$?
  printf '\036__CYBER_EOF_%s__:%d\036' "$__cyber_id" "$__cyber_ec"
  printf '\036__CYBER_EOF_%s__\036' "$__cyber_id" >&2
done`
)

const pwshWorkerBootstrap = `[Console]::InputEncoding = [System.Text.UTF8Encoding]::new($false)
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$__utf8 = [System.Text.UTF8Encoding]::new($false)
$__out = [Console]::OpenStandardOutput()
$__err = [Console]::OpenStandardError()
$__np = [IO.Pipes.NamedPipeClientStream]::new('.', '__PIPE__', [IO.Pipes.PipeDirection]::InOut)
$__np.Connect(5000)
$__sr = [IO.StreamReader]::new($__np, $__utf8)
$__sw = [IO.StreamWriter]::new($__np, $__utf8); $__sw.AutoFlush = $true
$__sw.WriteLine('__TOKEN__')
$__baseDir = (Get-Location).Path
$__baseEnv = [System.Collections.Generic.Dictionary[string,string]]::new([System.StringComparer]::OrdinalIgnoreCase)
foreach ($__e in [Environment]::GetEnvironmentVariables('Process').GetEnumerator()) {
    $__baseEnv[[string]$__e.Key] = [string]$__e.Value
}
$__sep = [char]0x1e
try {
    while ($null -ne ($__line = $__sr.ReadLine())) {
        if ($__line -eq '') { continue }
        $__req = $__line | ConvertFrom-Json
        if ($__req.dir) { Set-Location -LiteralPath $__req.dir }
        if ($__req.env) {
            foreach ($__p in $__req.env.PSObject.Properties) {
                [Environment]::SetEnvironmentVariable($__p.Name, [string]$__p.Value, 'Process')
            }
        }
        if ($__req.unset) {
            foreach ($__k in $__req.unset) {
                [Environment]::SetEnvironmentVariable([string]$__k, $null, 'Process')
            }
        }
        $__ec = 0
        $global:LASTEXITCODE = 0
        $global:__cyber_ok = $true
        try {
            & ([scriptblock]::Create([string]$__req.script + ([string][char]10) + '$global:__cyber_ok = $?')) | Out-Default
            if (-not $global:__cyber_ok) {
                if ($LASTEXITCODE -and $LASTEXITCODE -ne 0) { $__ec = [int]$LASTEXITCODE } else { $__ec = 1 }
            }
        } catch {
            [Console]::Error.WriteLine($_.ToString())
            $__ec = 1
        }
        foreach ($__e in [Environment]::GetEnvironmentVariables('Process').GetEnumerator()) {
            $__k = [string]$__e.Key
            if (-not $__baseEnv.ContainsKey($__k)) {
                [Environment]::SetEnvironmentVariable($__k, $null, 'Process')
            } elseif ($__baseEnv[$__k] -ne [string]$__e.Value) {
                [Environment]::SetEnvironmentVariable($__k, $__baseEnv[$__k], 'Process')
            }
        }
        foreach ($__kv in $__baseEnv.GetEnumerator()) {
            if ([Environment]::GetEnvironmentVariable($__kv.Key, 'Process') -ne $__kv.Value) {
                [Environment]::SetEnvironmentVariable($__kv.Key, $__kv.Value, 'Process')
            }
        }
        Set-Location -LiteralPath $__baseDir
        [Console]::Out.Flush()
        [Console]::Error.Flush()
        $__mo = $__utf8.GetBytes($__sep + "__CYBER_EOF_" + $__req.id + "__:" + $__ec + $__sep)
        $__out.Write($__mo, 0, $__mo.Length); $__out.Flush()
        $__me = $__utf8.GetBytes($__sep + "__CYBER_EOF_" + $__req.id + "__" + $__sep)
        $__err.Write($__me, 0, $__me.Length); $__err.Flush()
    }
} finally {
    $__np.Close()
}`

// WarmShell asynchronously parks one real persistent shell session inside the
// tmux/process manager so commands reuse it immediately without cold-start delay.
func (t *BashTool) WarmShell() {
	t.ensureWarmStandby(nil)
}

// ensureWarmStandby ensures at least one parked persistent tmux shell session is
// either already idle or actively booting, without blocking the caller.
func (t *BashTool) ensureWarmStandby(hintEnv []string) {
	t.shellMu.Lock()
	shell := t.shell
	if t.shellClosed || !supportsPersistentShell(shell) || len(t.idleShells) > 0 || t.warming != nil {
		t.shellMu.Unlock()
		return
	}
	wu := &shellWarmup{shell: shell, done: make(chan struct{})}
	t.warming = wu
	t.shellWG.Add(1)
	t.shellMu.Unlock()

	go func() {
		defer t.shellWG.Done()
		baseEnv := hintEnv
		if len(baseEnv) == 0 {
			// Avoid syncing a partial shim dir while sibling extensions still load;
			// both POSIX bash/sh and pwsh apply bridge PATH dynamically per command.
			baseEnv = mergeEnv(os.Environ(), t.runEnv(nil))
			if b := t.Bridge(); b != nil && b.BinDir() != "" {
				baseEnv = b.Env(baseEnv, "")
			}
		}
		w, err := t.startPersistentShell(t.hostCtx, shell, baseEnv)
		wu.worker, wu.err = w, err
		close(wu.done)

		t.shellMu.Lock()
		if t.warming == wu {
			t.warming = nil
		}
		t.shellMu.Unlock()

		if err == nil && w != nil && !wu.claimed.Load() {
			t.releasePersistentShell(w, true)
		}
	}()
}

// PersistentShellCount reports currently idle parked tmux shell sessions.
func (t *BashTool) PersistentShellCount() int {
	t.shellMu.Lock()
	defer t.shellMu.Unlock()
	return len(t.idleShells)
}

func (t *BashTool) retireIdleShells() {
	t.shellMu.Lock()
	idle := t.idleShells
	t.idleShells = nil
	t.warming = nil
	t.shellMu.Unlock()
	for _, w := range idle {
		w.stopIdleTimer()
		w.retire(t.tasks)
	}
}

// acquirePersistentShell schedules a real tmux shell session without blocking on
// busy sessions:
//  1. Reuse a ready idle parked session (0ms).
//  2. Join an in-flight warm-up for the same shell if one is already booting.
//  3. Otherwise spawn a fresh real tmux shell session immediately.
func (t *BashTool) acquirePersistentShell(ctx context.Context, targetEnv []string) (*persistentShell, error) {
	t.shellMu.Lock()
	shell := t.shell
	for len(t.idleShells) > 0 {
		n := len(t.idleShells) - 1
		w := t.idleShells[n]
		t.idleShells = t.idleShells[:n]
		w.stopIdleTimer()
		if w.shell == shell && w.alive.Load() {
			if info, ok := t.tasks.Get(w.id); ok && info.State == proc.StateRunning {
				t.shellMu.Unlock()
				return w, nil
			}
		}
		t.shellMu.Unlock()
		w.retire(t.tasks)
		t.shellMu.Lock()
	}

	var join *shellWarmup
	if t.warming != nil && t.warming.shell == shell && t.warming.claimed.CompareAndSwap(false, true) {
		join = t.warming
	}
	t.shellMu.Unlock()

	if join != nil {
		var callerDone <-chan struct{}
		if ctx != nil {
			callerDone = ctx.Done()
		}
		select {
		case <-join.done:
			if join.err == nil && join.worker != nil && join.worker.alive.Load() {
				return join.worker, nil
			}
		case <-callerDone:
			go func() {
				<-join.done
				if join.err == nil && join.worker != nil {
					t.releasePersistentShell(join.worker, true)
				}
			}()
			return nil, ctx.Err()
		case <-t.hostCtx.Done():
			return nil, coretool.ErrUnavailable
		}
	}

	if len(targetEnv) == 0 {
		targetEnv = t.bridgeHostEnv()
	}
	return t.startPersistentShell(ctx, shell, targetEnv)
}

func (t *BashTool) releasePersistentShell(w *persistentShell, healthy bool) {
	if w == nil {
		return
	}
	w.stopIdleTimer()
	if !healthy || !w.alive.Load() || t.hostCtx.Err() != nil {
		w.alive.Store(false)
		_ = t.tasks.Kill(w.id)
		if w.closeControl != nil {
			w.closeControl()
		}
		// Keep a clean parked session warm for subsequent commands after a kill/cancel.
		if t.hostCtx.Err() == nil {
			t.ensureWarmStandby(nil)
		}
		return
	}
	t.shellMu.Lock()
	if t.shellClosed || w.shell != t.shell || len(t.idleShells) >= maxIdlePersistentShells {
		t.shellMu.Unlock()
		w.retire(t.tasks)
		return
	}
	t.idleShells = append(t.idleShells, w)
	extraSpare := len(t.idleShells) > 1
	t.shellMu.Unlock()

	// Scale back burst spare sessions after idle TTL while keeping the primary
	// parked tmux session alive for instant reuse.
	if extraSpare {
		w.timerMu.Lock()
		w.idleTimer = time.AfterFunc(extraIdleShellTTL, func() {
			t.expireSpareShell(w)
		})
		w.timerMu.Unlock()
	}
}

func (t *BashTool) expireSpareShell(target *persistentShell) {
	t.shellMu.Lock()
	if len(t.idleShells) <= 1 {
		t.shellMu.Unlock()
		return
	}
	removed := false
	for i, w := range t.idleShells {
		if w == target {
			t.idleShells = append(t.idleShells[:i], t.idleShells[i+1:]...)
			removed = true
			break
		}
	}
	t.shellMu.Unlock()
	if removed {
		target.retire(t.tasks)
	}
}

func (w *persistentShell) retire(tasks *procbus.Manager) {
	w.stopIdleTimer()
	w.alive.Store(false)
	if w.closeControl != nil {
		w.closeControl()
	}
	go func() {
		select {
		case <-tasks.Done(w.id):
		case <-time.After(500 * time.Millisecond):
			_ = tasks.Kill(w.id)
		}
	}()
}

func (t *BashTool) startPersistentShell(ctx context.Context, shell ShellInfo, baseEnvList []string) (*persistentShell, error) {
	if t.hostCtx.Err() != nil {
		return nil, coretool.ErrUnavailable
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(baseEnvList) == 0 {
		baseEnvList = t.bridgeHostEnv()
	} else {
		baseEnvList = append([]string(nil), baseEnvList...)
	}
	if shell.POSIX {
		baseEnvList = preparePOSIXShellEnv(shell, baseEnvList)
	}

	var (
		cmd      *exec.Cmd
		ctlSrv   *pwshControlServer
		ctlToken string
		err      error
	)
	switch shell.Kind {
	case "pwsh", "powershell":
		if ctlSrv, err = newPwshControlServer(); err != nil {
			return nil, err
		}
		ctlToken = randomHex(16)
		script := strings.ReplaceAll(pwshWorkerBootstrap, "__PIPE__", ctlSrv.PipeName())
		script = strings.ReplaceAll(script, "__TOKEN__", ctlToken)
		cmd = exec.Command(shell.Binary, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	case "bash":
		cmd = exec.Command(shell.Binary, "--noprofile", "--norc", "-c", bashWorkerBootstrap)
	default:
		cmd = exec.Command(shell.Binary, "-c", shWorkerBootstrap)
	}
	cmd.Dir = t.workDir
	cmd.Env = baseEnvList

	var closers []io.Closer
	closeAll := func() {
		for _, c := range closers {
			_ = c.Close()
		}
		if ctlSrv != nil {
			ctlSrv.Close()
		}
	}

	var stdinWrite *os.File
	if shell.POSIX {
		sr, sw, pipeErr := os.Pipe()
		if pipeErr != nil {
			closeAll()
			return nil, pipeErr
		}
		closers = append(closers, sr, sw)
		cmd.Stdin = sr
		stdinWrite = sw
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		closeAll()
		return nil, err
	}
	closers = append(closers, outRead, outWrite)
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		closeAll()
		return nil, err
	}
	closers = append(closers, errRead, errWrite)
	cmd.Stdout = outWrite
	cmd.Stderr = errWrite

	worker := &persistentShell{
		shell:   shell,
		baseEnv: indexEnv(baseEnvList),
		stdout:  &sentinelReader{r: outRead},
		stderr:  &sentinelReader{r: errRead},
	}
	worker.alive.Store(true)

	var ctlCloser atomic.Pointer[io.Closer]
	closeCtl := func() {
		if p := ctlCloser.Load(); p != nil && *p != nil {
			_ = (*p).Close()
		}
	}
	attach := proc.AttachFunc(func(runCtx context.Context) (*proc.Attached, error) {
		handle, startErr := startManagedProcess(cmd)
		if startErr != nil {
			closeAll()
			return nil, startErr
		}
		worker.pid = handle.PID()
		worker.signal = handle.Signal
		if sr, ok := cmd.Stdin.(*os.File); ok {
			_ = sr.Close()
		}
		_ = outWrite.Close()
		_ = errWrite.Close()

		exited := make(chan struct{})
		stopCancel := context.AfterFunc(runCtx, func() {
			worker.alive.Store(false)
			handle.Terminate(exited)
		})
		return &proc.Attached{
			Shape:  proc.ShapePipe,
			Input:  stdinWrite,
			Proc:   &proc.Proc{PID: handle.PID()},
			Signal: handle.Signal,
			Wait: func() proc.Result {
				waitErr := cmd.Wait()
				worker.alive.Store(false)
				close(exited)
				stopCancel()
				handle.Release()
				_ = outRead.Close()
				_ = errRead.Close()
				closeCtl()
				return shellResultFromWait(waitErr)
			},
			Close: func() error {
				if stdinWrite != nil {
					_ = stdinWrite.Close()
				}
				closeCtl()
				return nil
			},
		}, nil
	})

	spec := proc.Spec{
		Name:    fmt.Sprintf("shell-%s-%d", shell.Kind, t.shellSeq.Add(1)),
		Kind:    persistentShellKind,
		Command: shell.Binary,
		Timeout: unlimitedTimeout,
	}
	info, err := t.tasks.Start(t.hostCtx, spec, attach)
	if err != nil {
		if ctlSrv != nil {
			ctlSrv.Close()
		}
		return nil, err
	}
	worker.id = info.ID
	t.tasks.SetKind(info.ID, persistentShellKind)

	if ctlSrv != nil {
		conn, acceptErr := ctlSrv.Accept(ctx, t.hostCtx, ctlToken, t.tasks.Done(worker.id))
		if acceptErr != nil {
			worker.alive.Store(false)
			_ = t.tasks.Kill(worker.id)
			return nil, acceptErr
		}
		closer := io.Closer(conn)
		ctlCloser.Store(&closer)
		worker.ctlWriter = bufio.NewWriter(conn)
		worker.closeControl = func() { _ = conn.Close() }
	} else {
		worker.closeControl = func() { _ = stdinWrite.Close() }
	}
	return worker, nil
}

// persistentShellAttachment leases a real parked tmux shell session for one
// command execution: fast commands return the session to the pool; long-running
// or backgrounded commands proactively warm a replacement standby session so
// concurrent and subsequent commands never block.
func (t *BashTool) persistentShellAttachment(command string, execution *coretool.Execution, options Options, drainBridge func() bool) proc.Attachment {
	return proc.AttachFunc(func(ctx context.Context) (*proc.Attached, error) {
		w, err := t.acquirePersistentShell(ctx, execution.Env)
		if err != nil {
			return nil, err
		}

		var released atomic.Bool
		signalWorker := func(sig proc.Signal) error {
			if released.Load() {
				return nil
			}
			w.alive.Store(false)
			if sig == proc.SigKill {
				return t.tasks.Kill(w.id)
			}
			if w.signal != nil {
				return w.signal(sig)
			}
			return t.tasks.Kill(w.id)
		}

		// If the command stays busy beyond busyReplenishDelay, proactively park
		// a fresh warm tmux session in the background so the next command never blocks.
		replenish := time.AfterFunc(busyReplenishDelay, func() {
			t.ensureWarmStandby(execution.Env)
		})

		input := &shellCtrlInput{onInterrupt: func() { _ = signalWorker(proc.SigInterrupt) }}
		output, outputWriter := io.Pipe()
		done := make(chan proc.Result, 1)

		go func() {
			defer outputWriter.Close()
			stop := context.AfterFunc(ctx, func() {
				_ = signalWorker(proc.SigKill)
			})

			safeOut := &syncWriter{w: outputWriter}
			stdoutDest := joinedWriter(safeOut, options.Stdout)
			stderrDest := joinedWriter(safeOut, options.Stderr)
			exitCode, healthy, runErr := w.run(
				t.tasks, command, execution.Dir, execution.Env,
				stdoutDest, stderrDest,
			)
			replenish.Stop()
			abandoned := drainBridge != nil && drainBridge()
			if abandoned {
				_ = signalWorker(proc.SigKill)
				healthy = false
				if ctx.Err() == nil {
					_, _ = fmt.Fprintln(stderrDest, "shell left unfinished background commands; canceled remaining work")
					exitCode = 125
					runErr = fmt.Errorf("exit status %d", exitCode)
				}
			}
			if !stop() || ctx.Err() != nil {
				healthy = false
				if ctx.Err() != nil {
					runErr = ctx.Err()
				}
			}
			released.Store(true)
			t.releasePersistentShell(w, healthy)

			if runErr == nil && exitCode != 0 {
				runErr = fmt.Errorf("exit status %d", exitCode)
			}
			done <- proc.Result{Err: runErr, Exited: true, ExitCode: exitCode, Status: &exitCode}
		}()

		return &proc.Attached{
			Shape:  proc.ShapePipe,
			Proc:   &proc.Proc{PID: w.pid},
			Signal: signalWorker,
			Input:  input,
			Output: output,
			Wait:   func() proc.Result { return <-done },
			Close:  func() error { return input.Close() },
		}, nil
	})
}

// shellCtrlInput translates tmux send-keys C-c (0x03) on a leased persistent
// shell session into a real OS interrupt signal.
type shellCtrlInput struct {
	onInterrupt func()
	closed      atomic.Bool
}

func (c *shellCtrlInput) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	if bytes.IndexByte(p, 0x03) >= 0 && c.onInterrupt != nil {
		c.onInterrupt()
	}
	return len(p), nil
}

func (c *shellCtrlInput) Close() error {
	c.closed.Store(true)
	return nil
}

func (w *persistentShell) run(tasks *procbus.Manager, command, dir string, env []string, stdout, stderr io.Writer) (int, bool, error) {
	id := randomHex(16)
	if w.shell.POSIX {
		script := buildPOSIXWrapperScript(w.shell, w.baseEnv, command, dir, env)
		var payload []byte
		if w.shell.Kind == "bash" {
			clean := strings.ReplaceAll(script, "\x00", "")
			payload = make([]byte, 0, len(id)+len(clean)+2)
			payload = append(payload, id...)
			payload = append(payload, 0)
			payload = append(payload, clean...)
			payload = append(payload, 0)
		} else {
			payload = []byte(id + "\n" + script + "__CYBER_END_" + id + "__\n")
		}
		if err := tasks.Write(w.id, payload); err != nil {
			return 1, false, err
		}
	} else {
		setVars, unsetVars := diffEnv(w.baseEnv, env)
		var envMap map[string]string
		if len(setVars) > 0 {
			envMap = make(map[string]string, len(setVars))
			for _, kv := range setVars {
				envMap[kv.key] = kv.value
			}
		}
		reqBytes, err := json.Marshal(pwshRequest{ID: id, Dir: dir, Env: envMap, Unset: unsetVars, Script: command})
		if err != nil {
			return 1, true, err
		}
		if _, err := w.ctlWriter.Write(append(reqBytes, '\n')); err != nil {
			return 1, false, err
		}
		if err := w.ctlWriter.Flush(); err != nil {
			return 1, false, err
		}
	}
	return w.drainCommand(tasks, id, stdout, stderr)
}

func (w *persistentShell) drainCommand(tasks *procbus.Manager, id string, stdout, stderr io.Writer) (int, bool, error) {
	outPrefix := []byte(fmt.Sprintf("%c__CYBER_EOF_%s__:", sentinelSep, id))
	errSentinel := []byte(fmt.Sprintf("%c__CYBER_EOF_%s__%c", sentinelSep, id, sentinelSep))

	var (
		wg       sync.WaitGroup
		exitCode int
		outErr   error
		errErr   error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		var codeText string
		codeText, outErr = w.stdout.streamUntil(outPrefix, sentinelSep, stdout)
		if outErr == nil {
			if parsed, parseErr := strconv.Atoi(strings.TrimSpace(codeText)); parseErr == nil {
				exitCode = parsed
			}
		}
	}()
	go func() {
		defer wg.Done()
		_, errErr = w.stderr.streamUntil(errSentinel, 0, stderr)
	}()
	wg.Wait()

	if errors.Is(outErr, io.ErrUnexpectedEOF) && (errErr == nil || errors.Is(errErr, io.ErrUnexpectedEOF)) {
		// The script explicitly terminated the shell process (e.g. `exit N` in pwsh);
		// surface its real OS exit status and let the scheduler warm a fresh worker.
		select {
		case <-tasks.Done(w.id):
			if info, ok := tasks.Get(w.id); ok && info.State != proc.StateRunning {
				return info.ExitStatus(), false, nil
			}
		case <-time.After(2 * time.Second):
		}
	}
	if outErr != nil {
		return 1, false, outErr
	}
	if errErr != nil {
		return 1, false, errErr
	}
	return exitCode, true, nil
}

func buildPOSIXWrapperScript(shell ShellInfo, baseEnv map[string]envEntry, command, dir string, env []string) string {
	prepared := preparePOSIXShellEnv(shell, env)
	setVars, unsetVars := diffEnv(baseEnv, prepared)
	var sb strings.Builder
	if dir != "" {
		sb.WriteString("cd ")
		sb.WriteString(posixQuote(filepath.ToSlash(dir)))
		sb.WriteString(" || exit 1\n")
	}
	// On Windows MSYS2/Git bash, PATH is colon-separated POSIX form; prepend
	// CYBER_CMD_BIN_DIR in MSYS drive form (/c/...) so a pre-warmed worker picks
	// up initial or updated bridge shim dirs dynamically without restarting.
	if runtime.GOOS == "windows" {
		if binDir := lookupEnvValue(prepared, bridgeBinDirEnv); binDir != "" {
			if msysDir := windowsPathToMSYS(binDir); msysDir != "" {
				sb.WriteString("__cyber_bd=")
				sb.WriteString(posixQuote(msysDir))
				sb.WriteString("\ncase \":$PATH:\" in *\":$__cyber_bd:\"*) ;; *) export PATH=\"$__cyber_bd:$PATH\" ;; esac\n")
			}
		}
	}
	for _, k := range unsetVars {
		if (runtime.GOOS == "windows" && strings.EqualFold(k, "PATH")) || !isPOSIXEnvKey(k) {
			continue
		}
		sb.WriteString("unset ")
		sb.WriteString(k)
		sb.WriteByte('\n')
	}
	for _, kv := range setVars {
		if (runtime.GOOS == "windows" && strings.EqualFold(kv.key, "PATH")) || !isPOSIXEnvKey(kv.key) {
			continue
		}
		sb.WriteString("export ")
		sb.WriteString(kv.key)
		sb.WriteByte('=')
		sb.WriteString(posixQuote(kv.value))
		sb.WriteByte('\n')
	}
	sb.WriteString(command)
	if !strings.HasSuffix(command, "\n") {
		sb.WriteByte('\n')
	}
	return sb.String()
}

func windowsPathToMSYS(path string) string {
	clean := filepath.Clean(path)
	if len(clean) >= 2 && clean[1] == ':' && ((clean[0] >= 'a' && clean[0] <= 'z') || (clean[0] >= 'A' && clean[0] <= 'Z')) {
		return "/" + strings.ToLower(clean[:1]) + filepath.ToSlash(clean[2:])
	}
	return filepath.ToSlash(clean)
}

// sentinelReader streams raw bytes from a persistent OS pipe into dst until
// prefix (and when end != 0, a short tag followed by end) arrives, preserving
// any trailing bytes for the next command.
type sentinelReader struct {
	r       io.Reader
	pending []byte
}

func (s *sentinelReader) streamUntil(prefix []byte, end byte, dst io.Writer) (string, error) {
	buf := s.pending
	s.pending = nil
	tmp := make([]byte, 32<<10)
	for {
		if idx := bytes.Index(buf, prefix); idx >= 0 {
			after := idx + len(prefix)
			if end == 0 {
				if idx > 0 && dst != nil {
					if _, err := dst.Write(buf[:idx]); err != nil {
						return "", err
					}
				}
				if rem := buf[after:]; len(rem) > 0 {
					s.pending = append([]byte(nil), rem...)
				}
				return "", nil
			}
			if endRel := bytes.IndexByte(buf[after:], end); endRel >= 0 {
				if idx > 0 && dst != nil {
					if _, err := dst.Write(buf[:idx]); err != nil {
						return "", err
					}
				}
				tag := string(buf[after : after+endRel])
				if rem := buf[after+endRel+1:]; len(rem) > 0 {
					s.pending = append([]byte(nil), rem...)
				}
				return tag, nil
			}
		} else if safe := len(buf) - (len(prefix) - 1); safe > 0 {
			if dst != nil {
				if _, err := dst.Write(buf[:safe]); err != nil {
					return "", err
				}
			}
			copy(buf, buf[safe:])
			buf = buf[:len(buf)-safe]
		}
		n, err := s.r.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			if len(buf) > 0 && dst != nil {
				_, _ = dst.Write(buf)
			}
			if errors.Is(err, io.EOF) {
				return "", io.ErrUnexpectedEOF
			}
			return "", err
		}
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func indexEnv(env []string) map[string]envEntry {
	out := make(map[string]envEntry, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			out[envKey(k)] = envEntry{key: k, value: v}
		}
	}
	return out
}

func diffEnv(base map[string]envEntry, target []string) (set []envEntry, unset []string) {
	targetMap := indexEnv(target)
	for normKey, targetEntry := range targetMap {
		if baseEntry, ok := base[normKey]; !ok || baseEntry.value != targetEntry.value {
			set = append(set, targetEntry)
		}
	}
	for normKey, baseEntry := range base {
		if _, ok := targetMap[normKey]; !ok {
			unset = append(unset, baseEntry.key)
		}
	}
	return set, unset
}

func isPOSIXEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		if i == 0 && !letter {
			return false
		}
		if i > 0 && !letter && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func posixQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
