package terminal

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/utils/proc"
)

func TestPersistentBridgeReusesShimDirAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	cmds := commandBatch(
		coretool.Command{Name: "gogo", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			fmt.Fprintln(e.Stdout, "gogo:"+strings.Join(e.Args, " "))
			return nil, nil
		}},
		coretool.Command{Name: "spray", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			fmt.Fprintln(e.Stdout, "spray:"+strings.Join(e.Args, " "))
			return nil, nil
		}},
	)
	reg1, _ := loadTestRegistry(t, cmds)
	bash1 := NewBashTool(dir, 10, nil)
	bash1.SetCommandRegistry(reg1)
	if bash1.Bridge() == nil {
		t.Fatal("bridge was not started eagerly on SetCommandRegistry")
	}
	if _, err := bash1.RunForeground(t.Context(), "gogo ping", Options{}); err != nil {
		t.Fatal(err)
	}
	binDir1 := bash1.Bridge().BinDir()
	if binDir1 == "" {
		t.Fatal("persistent shim dir is empty")
	}
	shimName := "gogo"
	if runtime.GOOS == "windows" {
		shimName += ".exe"
	}
	stat1, err := os.Stat(binDir1 + string(os.PathSeparator) + shimName)
	if err != nil {
		t.Fatalf("expected shim link %s: %v", shimName, err)
	}
	bash1.Close()

	// Directory and links must persist after Close so restarts avoid re-creating
	// links and re-triggering AV scans.
	if _, err := os.Stat(binDir1 + string(os.PathSeparator) + shimName); err != nil {
		t.Fatalf("persistent shim link was deleted on Close: %v", err)
	}

	reg2, _ := loadTestRegistry(t, cmds)
	bash2 := NewBashTool(dir, 10, nil)
	defer bash2.Close()
	bash2.SetCommandRegistry(reg2)
	if _, err := bash2.RunForeground(t.Context(), "gogo ping", Options{}); err != nil {
		t.Fatal(err)
	}
	binDir2 := bash2.Bridge().BinDir()
	if binDir2 != binDir1 {
		t.Fatalf("restart did not reuse persistent shim dir: got %q, want %q", binDir2, binDir1)
	}
	stat2, err := os.Stat(binDir2 + string(os.PathSeparator) + shimName)
	if err != nil {
		t.Fatalf("stat after restart: %v", err)
	}
	if !os.SameFile(stat1, stat2) {
		t.Fatal("persistent shim link was recreated instead of reused")
	}
}

func TestDirectBuiltinRunsUniformlyThroughShell(t *testing.T) {
	var gotArgs []string
	var ranPID int
	reg, _ := loadTestRegistry(t, commandBatch(coretool.Command{
		Name: "gogo",
		Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			ranPID = os.Getpid()
			gotArgs = append([]string(nil), e.Args...)
			fmt.Fprint(e.Stdout, "ok:"+strings.Join(e.Args, ","))
			return nil, nil
		},
	}))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	var out bytes.Buffer
	execution, err := bash.RunForeground(t.Context(), "gogo -i 10.0.0.1 -p top2", Options{Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	// Command handler still executes inside the host process via CommandBridge.
	if ranPID != os.Getpid() {
		t.Fatalf("bridge callback did not run in host process: pid=%d host=%d", ranPID, os.Getpid())
	}
	info, ok := execution.Session()
	if !ok || info.ExitStatus() != 0 {
		t.Fatalf("unexpected session state: %+v", info)
	}
	if out.String() != "ok:-i,10.0.0.1,-p,top2" {
		t.Fatalf("stdout = %q", out.String())
	}
	if len(gotArgs) != 4 || gotArgs[0] != "-i" || gotArgs[1] != "10.0.0.1" {
		t.Fatalf("args = %q", gotArgs)
	}
}

func TestRealBashComplexPipelinesAndBrokenPipe(t *testing.T) {
	if !DetectShell().POSIX {
		t.Skip("POSIX shell unavailable; active shell is " + DetectShell().Kind)
	}
	var streamCanceled atomic.Bool
	var streamLines atomic.Int64
	reg, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "memory_echo", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			fmt.Fprintln(e.Stdout, strings.Join(e.Args, " "))
			return nil, nil
		}},
		coretool.Command{Name: "memory_upper", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			data, err := io.ReadAll(e.Stdin)
			if err != nil {
				return nil, err
			}
			_, err = e.Stdout.Write(bytes.ToUpper(data))
			return nil, err
		}},
		coretool.Command{Name: "memory_fail", Run: func(context.Context, *coretool.Execution) (any, error) {
			return nil, adapterTestExitError{code: 7}
		}},
		coretool.Command{Name: "memory_stream", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			streamCanceled.Store(false)
			streamLines.Store(0)
			for i := 1; i <= 500; i++ {
				select {
				case <-ctx.Done():
					streamCanceled.Store(true)
					return nil, ctx.Err()
				default:
				}
				if _, err := fmt.Fprintf(e.Stdout, "line-%d\n", i); err != nil {
					streamCanceled.Store(true)
					return nil, err
				}
				streamLines.Add(1)
				time.Sleep(10 * time.Millisecond)
			}
			return nil, nil
		}},
	))
	bash := NewBashTool(t.TempDir(), 15, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	t.Run("pipefail", func(t *testing.T) {
		if bash.Shell().Kind != "bash" {
			t.Skip("set -o pipefail requires bash")
		}
		info, _ := runAdapterCommand(t, bash, t.Context(), "set -o pipefail; memory_fail | memory_upper", bash.workDir)
		if info.ExitStatus() != 7 {
			t.Fatalf("pipefail exit=%d, want 7", info.ExitStatus())
		}
	})

	t.Run("process_substitution", func(t *testing.T) {
		if bash.Shell().Kind != "bash" {
			t.Skip("process substitution requires bash")
		}
		info, out := runAdapterCommand(t, bash, t.Context(), "cat <(memory_echo left) <(memory_echo right) | memory_upper", bash.workDir)
		if info.ExitStatus() != 0 || shellOutput(out) != "LEFT\nRIGHT" {
			t.Fatalf("process substitution: exit=%d out=%q", info.ExitStatus(), out)
		}
	})

	t.Run("nested_subshell_and_xargs", func(t *testing.T) {
		info, out := runAdapterCommand(t, bash, t.Context(), `sh -c 'memory_echo from_nested_sh | memory_upper'`, bash.workDir)
		if info.ExitStatus() != 0 || shellOutput(out) != "FROM_NESTED_SH" {
			t.Fatalf("nested sh: exit=%d out=%q", info.ExitStatus(), out)
		}
		if bash.Shell().Kind == "bash" {
			// Guards against Windows System32\bash.exe (WSL stub) shadowing Win32 bash.
			info, out = runAdapterCommand(t, bash, t.Context(), `bash -c 'sh -c "memory_echo from_nested_bash | memory_upper"'`, bash.workDir)
			if info.ExitStatus() != 0 || shellOutput(out) != "FROM_NESTED_BASH" {
				t.Fatalf("nested bash: exit=%d out=%q", info.ExitStatus(), out)
			}
		}
	})

	t.Run("broken_pipe_cancels_host_command", func(t *testing.T) {
		info, out := runAdapterCommand(t, bash, t.Context(), "memory_stream | head -n 3", bash.workDir)
		if info.ExitStatus() != 0 || shellOutput(out) != "line-1\nline-2\nline-3" {
			t.Fatalf("broken pipe: exit=%d out=%q", info.ExitStatus(), out)
		}
		deadline := time.Now().Add(2 * time.Second)
		for !streamCanceled.Load() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !streamCanceled.Load() || streamLines.Load() >= 200 {
			t.Fatalf("broken pipe did not cancel host command promptly: canceled=%v lines=%d", streamCanceled.Load(), streamLines.Load())
		}
	})
}

func TestTmuxPTYSessionInvokesBridgeCommands(t *testing.T) {
	shellBin := ""
	var sendCmd string
	if runtime.GOOS == "windows" {
		shellBin = "cmd.exe"
		sendCmd = "memory_echo from-tmux-pty | memory_upper"
	} else {
		p, err := exec.LookPath("sh")
		if err != nil {
			t.Skip("sh unavailable")
		}
		shellBin = p
		sendCmd = "memory_echo from-tmux-pty | memory_upper"
	}

	bash, _, _ := newAdapterTestBash(t)
	tmux := NewTmuxCommand(bash)
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"new-session", "-d", "-s", "pty-bridge", shellBin},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	info, ok := bash.Manager().Get("pty-bridge")
	if !ok || info.Shape != proc.ShapeTTY || info.Proc == nil {
		t.Fatalf("expected real PTY session, got %+v", info)
	}
	for _, keys := range [][]string{
		{"send-keys", "-t", "pty-bridge", sendCmd, "Enter"},
		{"send-keys", "-t", "pty-bridge", "exit", "Enter"},
	} {
		if _, err := tmux.Run(t.Context(), &coretool.Execution{Args: keys, Stdout: io.Discard}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-bash.Manager().Done("pty-bridge"):
	case <-time.After(10 * time.Second):
		t.Fatalf("tmux PTY shell did not exit: %q", bash.Manager().PeekOrEmpty("pty-bridge", 40))
	}
	output := bash.Manager().PeekOrEmpty("pty-bridge", 40)
	if !strings.Contains(output, "FROM-TMUX-PTY") {
		t.Fatalf("tmux PTY shell could not invoke bridge command: %q", output)
	}
}

func TestManagerOpenersInheritBridgeCommands(t *testing.T) {
	bash, _, _ := newAdapterTestBash(t)
	openers := bash.Manager().Openers()
	opener := openers["command"]
	if opener == nil {
		t.Fatal("command opener missing")
	}
	res, err := opener(t.Context(), proc.OpenSpec{
		Kind:    "command",
		Name:    "web-pty-bridge",
		Command: "memory_echo from-web-pty | memory_upper",
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-bash.Manager().Done(res.Info.ID):
	case <-time.After(10 * time.Second):
		t.Fatalf("opener command did not complete: %q", bash.Manager().PeekOrEmpty(res.Info.ID, 40))
	}
	output := bash.Manager().PeekOrEmpty(res.Info.ID, 40)
	if !strings.Contains(output, "FROM-WEB-PTY") {
		t.Fatalf("Web PTY opener could not invoke bridge command: %q", output)
	}
}

func TestPersistentTmuxShellReusesWorkerAndIsolatesState(t *testing.T) {
	if !supportsPersistentShell(DetectShell()) {
		t.Skip("active shell does not use persistent worker: " + DetectShell().Kind)
	}
	bash, _, _ := newAdapterTestBash(t)
	bash.WarmShell()
	deadline := time.Now().Add(5 * time.Second)
	for bash.PersistentShellCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if bash.PersistentShellCount() != 1 {
		t.Fatalf("WarmShell did not create idle persistent tmux worker: count=%d", bash.PersistentShellCount())
	}
	tmux := NewTmuxCommand(bash)
	var lsOut bytes.Buffer
	if _, err := tmux.Run(t.Context(), &coretool.Execution{Args: []string{"ls"}, Stdout: &lsOut}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lsOut.String(), "no server running") {
		t.Fatalf("tmux ls should hide internal shell worker, got %q", lsOut.String())
	}

	// Run one initial command so bridge PATH is synchronized, then capture the
	// persistent tmux worker and verify subsequent commands reuse the exact same PID.
	if bash.Shell().POSIX {
		info, out := runAdapterCommand(t, bash, t.Context(), "memory_echo init | memory_upper", bash.workDir)
		if info.ExitStatus() != 0 || shellOutput(out) != "INIT" {
			t.Fatalf("initial command failed: exit=%d out=%q", info.ExitStatus(), out)
		}
	}

	// Verify worker lives inside procbus.Manager (tmux) with real PID, while `tmux ls` hides it.
	var workerID string
	var workerPID int
	for _, info := range bash.Manager().List() {
		if info.Kind == persistentShellKind && info.State == proc.StateRunning {
			workerID = info.ID
			if info.Proc != nil {
				workerPID = info.Proc.PID
			}
		}
	}
	if workerID == "" || workerPID <= 0 {
		t.Fatalf("persistent shell worker missing from tmux manager: %+v", bash.Manager().List())
	}
	lsOut.Reset()
	if _, err := tmux.Run(t.Context(), &coretool.Execution{Args: []string{"ls"}, Stdout: &lsOut}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(lsOut.String(), workerID) || strings.Contains(lsOut.String(), "shell-") {
		t.Fatalf("tmux ls leaked internal shell worker: %q", lsOut.String())
	}

	// Run multiple commands (including `exit 7` and env/cwd mutation) and verify
	// the exact same tmux worker session stays alive and isolates state.
	if bash.Shell().POSIX {
		info, _ := runAdapterCommand(t, bash, t.Context(), "export LEAK_VAR=bad; cd /; exit 7", bash.workDir)
		if info.ExitStatus() != 7 {
			t.Fatalf("exit 7 returned %d", info.ExitStatus())
		}
		info, out := runAdapterCommand(t, bash, t.Context(), `printf '%s|%s' "${LEAK_VAR:-clean}" "$(pwd)"`, bash.workDir)
		if info.ExitStatus() != 0 || !strings.HasPrefix(shellOutput(out), "clean|") {
			t.Fatalf("state leaked across persistent shell runs: exit=%d out=%q", info.ExitStatus(), out)
		}
		info, out = runAdapterCommand(t, bash, t.Context(), "memory_echo reused | memory_upper", bash.workDir)
		if info.ExitStatus() != 0 || shellOutput(out) != "REUSED" {
			t.Fatalf("reused command failed: exit=%d out=%q", info.ExitStatus(), out)
		}
	}

	afterInfo, ok := bash.Manager().Get(workerID)
	if !ok || afterInfo.State != proc.StateRunning || afterInfo.Proc == nil || afterInfo.Proc.PID != workerPID {
		t.Fatalf("persistent tmux worker was not reused: before=(%s,%d) after=%+v", workerID, workerPID, afterInfo)
	}
}

func TestPersistentTmuxShellRecoversAfterCancel(t *testing.T) {
	if !DetectShell().POSIX {
		t.Skip("POSIX shell unavailable")
	}
	bash, _, _ := newAdapterTestBash(t)
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	_, _ = bash.RunForeground(ctx, "sleep 30", Options{})

	// Next command must seamlessly spawn a fresh persistent tmux worker.
	info, out := runAdapterCommand(t, bash, t.Context(), "memory_echo recovered | memory_upper", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "RECOVERED" {
		t.Fatalf("recovery after cancel failed: exit=%d out=%q", info.ExitStatus(), out)
	}
}

func TestPersistentTmuxSchedulerAutoScalesWithoutBlocking(t *testing.T) {
	if !DetectShell().POSIX {
		t.Skip("POSIX shell unavailable")
	}
	bash, _, state := newAdapterTestBash(t)
	bash.WarmShell()

	// Wait until the parked tmux session is ready and capture its PID.
	deadline := time.Now().Add(5 * time.Second)
	for bash.PersistentShellCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	var parkedPID int
	for _, info := range bash.Manager().List() {
		if info.Kind == persistentShellKind && info.State == proc.StateRunning && info.Proc != nil {
			parkedPID = info.Proc.PID
		}
	}
	if parkedPID <= 0 {
		t.Fatalf("expected parked tmux shell with real PID, got %+v", bash.Manager().List())
	}

	// 1. Start a blocking command on the parked tmux session (occupies parkedPID).
	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	exec1, err := bash.Start(ctx1, "memory_wait", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if info1, ok := exec1.Session(); !ok || info1.Proc == nil || info1.Proc.PID != parkedPID {
		t.Fatalf("expected first command to reuse parked tmux session PID %d, got %+v", parkedPID, info1)
	}
	select {
	case <-state.started:
	case <-time.After(5 * time.Second):
		t.Fatal("blocking command did not start")
	}

	// 2. While command 1 is still blocking, command 2 must NOT block: the
	// scheduler must auto-spawn/use a second real tmux session immediately.
	t2 := time.Now()
	info2, out2 := runAdapterCommand(t, bash, t.Context(), "printf nonblocking", bash.workDir)
	elapsed2 := time.Since(t2)
	if info2.ExitStatus() != 0 || shellOutput(out2) != "nonblocking" {
		t.Fatalf("concurrent command failed: exit=%d out=%q", info2.ExitStatus(), out2)
	}
	if info2.Proc == nil || info2.Proc.PID <= 0 || info2.Proc.PID == parkedPID {
		t.Fatalf("concurrent command did not run on a distinct real tmux session: cmd1PID=%d cmd2=%+v", parkedPID, info2)
	}
	if elapsed2 > 2*time.Second {
		t.Fatalf("concurrent command appears to have blocked: elapsed=%v", elapsed2)
	}

	// 3. After command 2 completes, its session is parked idle; command 3 must
	// reuse command 2's PID instantly while command 1 is STILL blocked!
	info3, out3 := runAdapterCommand(t, bash, t.Context(), "memory_echo reused2 | memory_upper", bash.workDir)
	if info3.ExitStatus() != 0 || shellOutput(out3) != "REUSED2" {
		t.Fatalf("third command failed: exit=%d out=%q", info3.ExitStatus(), out3)
	}
	if info3.Proc == nil || info3.Proc.PID != info2.Proc.PID {
		t.Fatalf("third command did not reuse idle second tmux session: want PID %d, got %+v", info2.Proc.PID, info3)
	}

	// 4. Interrupt command 1 via tmux send-keys C-c and confirm it stops promptly.
	tmux := NewTmuxCommand(bash)
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"send-keys", "-t", exec1.ID, "C-c"},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatalf("tmux send-keys C-c: %v", err)
	}
	select {
	case <-bash.Manager().Done(exec1.ID):
	case <-time.After(5 * time.Second):
		t.Fatal("command 1 did not stop after tmux send-keys C-c")
	}
}

func TestPersistentTmuxWarmupJoinAvoidsDoubleBoot(t *testing.T) {
	if !DetectShell().POSIX {
		t.Skip("POSIX shell unavailable")
	}
	bash, _, _ := newAdapterTestBash(t)
	// Fire WarmShell() and immediately run a fast command before WarmShell completes.
	bash.WarmShell()
	info, out := runAdapterCommand(t, bash, t.Context(), "printf joined", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "joined" {
		t.Fatalf("warmup join failed: exit=%d out=%q", info.ExitStatus(), out)
	}
	// Only 1 persistent shell session should have been created (joined, not doubled).
	workers := 0
	for _, s := range bash.Manager().List() {
		if s.Kind == persistentShellKind {
			workers++
		}
	}
	if workers != 1 {
		t.Fatalf("expected warmup join to create exactly 1 parked tmux worker, got %d", workers)
	}
}

func newTakeNCommand(n int) coretool.Command {
	return coretool.Command{
		Name: fmt.Sprintf("take%d", n),
		Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			sc := bufio.NewScanner(e.Stdin)
			for i := 0; i < n && sc.Scan(); i++ {
				fmt.Fprintln(e.Stdout, sc.Text())
			}
			return nil, nil
		},
	}
}
