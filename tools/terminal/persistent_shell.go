package terminal

import (
	"bytes"
	"context"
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

	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/utils/proc"
)

const (
	maxIdlePersistentShells = 2
	busyReplenishDelay      = 150 * time.Millisecond
	extraIdleShellTTL       = 60 * time.Second
	sentinelSep             = '\x1e'
)

func supportsPersistentShell(shell ShellInfo) bool {
	return shell.POSIX && shell.Binary != ""
}

type envEntry struct {
	key, value string
}

type persistentShell struct {
	shell      ShellInfo
	baseEnv    map[string]envEntry
	handle     *managedProcess
	stdinWrite *os.File
	stdout     *sentinelReader
	stderr     *sentinelReader
	exited     chan struct{}
	alive      atomic.Bool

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

func (w *persistentShell) kill() {
	w.stopIdleTimer()
	w.alive.Store(false)
	_ = w.stdinWrite.Close()
	w.handle.Terminate(w.exited)
}

func (w *persistentShell) retire() {
	w.stopIdleTimer()
	w.alive.Store(false)
	_ = w.stdinWrite.Close()
	go func() {
		select {
		case <-w.exited:
		case <-time.After(500 * time.Millisecond):
			w.handle.Terminate(w.exited)
		}
	}()
}

type shellWarmup struct {
	shell   ShellInfo
	done    chan struct{}
	worker  *persistentShell
	err     error
	claimed atomic.Bool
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

// WarmShell asynchronously parks one real persistent OS shell session so
// subsequent commands reuse it immediately without cold-start latency.
func (t *BashTool) WarmShell() {
	t.ensureWarmStandby(nil)
}

// ensureWarmStandby ensures at least one parked persistent shell session is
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
			// POSIX workers apply bridge PATH dynamically per command.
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

// PersistentShellCount reports currently idle parked shell sessions.
func (t *BashTool) PersistentShellCount() int {
	t.shellMu.Lock()
	defer t.shellMu.Unlock()
	return len(t.idleShells)
}

func (t *BashTool) persistentShellPIDs() []int {
	t.shellMu.Lock()
	defer t.shellMu.Unlock()
	pids := make([]int, 0, len(t.idleShells))
	for _, w := range t.idleShells {
		if w.alive.Load() && w.handle != nil && w.handle.PID() > 0 {
			pids = append(pids, w.handle.PID())
		}
	}
	return pids
}

func (t *BashTool) retireIdleShells() {
	t.shellMu.Lock()
	idle := t.idleShells
	t.idleShells = nil
	t.warming = nil
	t.shellMu.Unlock()
	for _, w := range idle {
		w.retire()
	}
}

// acquirePersistentShell schedules a real OS shell session without blocking on
// busy sessions:
//  1. Reuse a ready idle parked session (0ms).
//  2. Join an in-flight warm-up for the same shell if one is already booting.
//  3. Otherwise spawn a fresh real shell session immediately.
func (t *BashTool) acquirePersistentShell(ctx context.Context, targetEnv []string) (*persistentShell, error) {
	t.shellMu.Lock()
	shell := t.shell
	for len(t.idleShells) > 0 {
		n := len(t.idleShells) - 1
		w := t.idleShells[n]
		t.idleShells = t.idleShells[:n]
		w.stopIdleTimer()
		if w.shell == shell && w.alive.Load() {
			t.shellMu.Unlock()
			return w, nil
		}
		t.shellMu.Unlock()
		w.retire()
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
		w.kill()
		if t.hostCtx.Err() == nil {
			t.ensureWarmStandby(nil)
		}
		return
	}
	t.shellMu.Lock()
	if t.shellClosed || w.shell != t.shell || len(t.idleShells) >= maxIdlePersistentShells {
		t.shellMu.Unlock()
		w.retire()
		return
	}
	t.idleShells = append(t.idleShells, w)
	extraSpare := len(t.idleShells) > 1
	t.shellMu.Unlock()

	// Scale back burst spare sessions after idle TTL while keeping the primary
	// parked session alive for instant reuse.
	if extraSpare {
		w.timerMu.Lock()
		w.idleTimer = time.AfterFunc(extraIdleShellTTL, func() {
			t.evictIdleShell(w)
		})
		w.timerMu.Unlock()
	}
}

func (t *BashTool) evictIdleShell(target *persistentShell) {
	t.shellMu.Lock()
	if len(t.idleShells) <= 1 {
		t.shellMu.Unlock()
		return
	}
	for i, w := range t.idleShells {
		if w == target {
			t.idleShells = append(t.idleShells[:i], t.idleShells[i+1:]...)
			t.shellMu.Unlock()
			w.retire()
			return
		}
	}
	t.shellMu.Unlock()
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
	baseEnvList = preparePOSIXShellEnv(shell, baseEnvList)

	var cmd *exec.Cmd
	if shell.Kind == "bash" {
		cmd = exec.Command(shell.Binary, "--noprofile", "--norc", "-c", bashWorkerBootstrap)
	} else {
		cmd = exec.Command(shell.Binary, "-c", shWorkerBootstrap)
	}
	cmd.Dir = t.workDir
	cmd.Env = baseEnvList

	sr, sw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		_ = sr.Close()
		_ = sw.Close()
		return nil, err
	}
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		_ = sr.Close()
		_ = sw.Close()
		_ = outRead.Close()
		_ = outWrite.Close()
		return nil, err
	}
	cmd.Stdin = sr
	cmd.Stdout = outWrite
	cmd.Stderr = errWrite

	handle, err := startManagedProcess(cmd)
	_ = sr.Close()
	_ = outWrite.Close()
	_ = errWrite.Close()
	if err != nil {
		_ = sw.Close()
		_ = outRead.Close()
		_ = errRead.Close()
		return nil, err
	}

	w := &persistentShell{
		shell:      shell,
		baseEnv:    indexEnv(baseEnvList),
		handle:     handle,
		stdinWrite: sw,
		stdout:     &sentinelReader{r: outRead},
		stderr:     &sentinelReader{r: errRead},
		exited:     make(chan struct{}),
	}
	w.alive.Store(true)

	stopHost := context.AfterFunc(t.hostCtx, func() { w.kill() })
	t.shellWG.Add(1)
	go func() {
		defer t.shellWG.Done()
		_ = cmd.Wait()
		w.alive.Store(false)
		close(w.exited)
		stopHost()
		handle.Release()
		_ = sw.Close()
		_ = outRead.Close()
		_ = errRead.Close()
	}()
	return w, nil
}

// persistentShellAttachment leases a parked real OS shell session for one
// managed execution: fast commands return the session to the pool; long-running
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
				w.kill()
				return nil
			}
			return w.handle.Signal(sig)
		}

		// If the command stays busy beyond busyReplenishDelay, proactively park
		// a fresh warm session in the background so the next command never blocks.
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
			exitCode, healthy, runErr := w.run(command, execution.Dir, execution.Env, stdoutDest, stderrDest)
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
			Proc:   &proc.Proc{PID: w.handle.PID()},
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

func (w *persistentShell) run(command, dir string, env []string, stdout, stderr io.Writer) (int, bool, error) {
	id := randomHex(16)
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
	if _, err := w.stdinWrite.Write(payload); err != nil {
		return 1, false, err
	}
	return w.drainCommand(id, stdout, stderr)
}

func (w *persistentShell) drainCommand(id string, stdout, stderr io.Writer) (int, bool, error) {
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
				sb.WriteString("\ncase \":$PATH:\" in *\":$__cyber_bd:\"*) ;; *) export PATH=\"$__cyber_bd:$PATH\" ;; esac\nunset __cyber_bd\n")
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
