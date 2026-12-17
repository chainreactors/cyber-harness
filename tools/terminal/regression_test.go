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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chainreactors/cyber/agent/inbox"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/chainreactors/utils/proc"
)

func openFDCount(t *testing.T) int {
	t.Helper()
	for _, dir := range []string{"/dev/fd", "/proc/self/fd"} {
		entries, err := os.ReadDir(dir)
		if err == nil {
			return len(entries)
		}
	}
	t.Skip("open fd inspection unavailable on this platform")
	return 0
}

func TestNativeShellDoesNotLeakOutputPipeFDs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix fd inspection")
	}
	bash := NewBashTool(t.TempDir(), 10, nil)
	defer bash.Close()

	// Warm up one execution so bridge listener and runtime FDs are settled.
	if _, err := bash.RunForeground(t.Context(), "echo warmup", Options{}); err != nil {
		t.Fatal(err)
	}
	before := openFDCount(t)

	const runs = 60
	for i := 0; i < runs; i++ {
		if i%2 == 0 {
			if _, err := bash.RunForeground(t.Context(), "echo ok", Options{}); err != nil {
				t.Fatalf("run %d: %v", i, err)
			}
		} else {
			var out bytes.Buffer
			if _, err := bash.RunForeground(t.Context(), "echo ok", Options{Stdout: &out}); err != nil {
				t.Fatalf("run %d: %v", i, err)
			}
		}
	}
	after := openFDCount(t)
	if delta := after - before; delta > 15 {
		t.Fatalf("open FDs grew by %d after %d commands (before=%d after=%d)", delta, runs, before, after)
	}
}

func TestOrphanBackgroundProcessDoesNotHangAndSharedWriterIsRaceFree(t *testing.T) {
	requirePOSIXShell(t)
	bash := NewBashTool(t.TempDir(), 10, nil)
	defer bash.Close()

	t.Run("merged_stream_orphan", func(t *testing.T) {
		started := time.Now()
		res, err := bash.Execute(t.Context(), bashArgs("sleep 30 & echo done"))
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed > 4*time.Second {
			t.Fatalf("orphan background process stalled Execute for %s", elapsed)
		}
		if !strings.Contains(coretool.ResultText(res), "done") {
			t.Fatalf("result = %q", coretool.ResultText(res))
		}
	})

	t.Run("separate_streams_orphan_and_shared_writer", func(t *testing.T) {
		var shared bytes.Buffer
		started := time.Now()
		_, err := bash.RunForeground(t.Context(), "sleep 30 & printf out; printf err >&2", Options{
			Stdout: &shared,
			Stderr: &shared,
		})
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed > 4*time.Second {
			t.Fatalf("orphan background process stalled RunForeground for %s", elapsed)
		}
		got := shared.String()
		if !strings.Contains(got, "out") || !strings.Contains(got, "err") {
			t.Fatalf("shared output = %q", got)
		}
	})
}

func TestAbandonedStdinPipelineDoesNotDeadlockDrainContext(t *testing.T) {
	requirePOSIXShell(t)
	started := make(chan struct{})
	stopped := make(chan struct{})
	var startOnce sync.Once
	reg, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "block_stdin", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			startOnce.Do(func() { close(started) })
			_, err := io.ReadAll(e.Stdin)
			close(stopped)
			return nil, err
		}},
		coretool.Command{Name: "barrier", Run: func(ctx context.Context, _ *coretool.Execution) (any, error) {
			select {
			case <-started:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	begin := time.Now()
	execution, err := bash.RunForeground(t.Context(), "(sleep 30 | block_stdin) & barrier", Options{Timeout: 8 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(begin); elapsed > 4*time.Second {
		t.Fatalf("abandoned stdin pipeline deadlocked DrainContext for %s", elapsed)
	}
	info, _ := execution.Session()
	if info.ExitStatus() != 125 {
		t.Fatalf("exit status = %d, want 125", info.ExitStatus())
	}
	select {
	case <-stopped:
	default:
		t.Fatal("host command reading stdin did not unwind before RunForeground returned")
	}
}

func TestStdinBackpressureDoesNotBlockCancel(t *testing.T) {
	requirePOSIXShell(t)
	firstReadDone := make(chan struct{})
	canceled := make(chan struct{})
	reg, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "read_once_then_wait", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			buf := make([]byte, 16)
			if _, err := io.ReadFull(e.Stdin, buf); err != nil {
				return nil, err
			}
			close(firstReadDone)
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		}},
	))
	bash := NewBashTool(t.TempDir(), 15, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Flood stdin with >1 MiB (exceeding the 256 KiB credit window) while the
	// command reads only 16 bytes and then waits on ctx.Done().
	done := make(chan error, 1)
	go func() {
		_, err := bash.RunForeground(ctx, "yes 0123456789abcdef0123456789abcdef | read_once_then_wait", Options{})
		done <- err
	}()

	select {
	case <-firstReadDone:
	case <-time.After(5 * time.Second):
		t.Fatal("command did not read initial stdin bytes")
	}
	// Let upstream fill the client credit window completely before canceling.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("frameCancel was blocked by stdin backpressure")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunForeground did not return after cancel")
	}
}

func TestDrainedContextIDIsRejectedAndCanceledCommandDrainsBeforeReturn(t *testing.T) {
	requirePOSIXShell(t)
	var escapedCalls atomic.Int32
	var cleanupDone atomic.Bool
	started := make(chan struct{})
	reg, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "probe", Run: func(_ context.Context, _ *coretool.Execution) (any, error) {
			escapedCalls.Add(1)
			return nil, nil
		}},
		coretool.Command{Name: "slow_cleanup", Run: func(ctx context.Context, _ *coretool.Execution) (any, error) {
			close(started)
			<-ctx.Done()
			time.Sleep(150 * time.Millisecond)
			cleanupDone.Store(true)
			return nil, ctx.Err()
		}},
	))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	if _, err := bash.RunForeground(t.Context(), "probe", Options{}); err != nil {
		t.Fatal(err)
	}
	if escapedCalls.Load() != 1 {
		t.Fatalf("expected 1 normal call, got %d", escapedCalls.Load())
	}

	// Register a context, drain it, then verify acquireContext rejects the stale ID
	// instead of falling back to the unscoped bridge context.
	bridge := bash.Bridge()
	staleID := bridge.RegisterContext(t.Context(), &coretool.Execution{})
	bridge.DrainContext(staleID, nil)
	if _, _, _, _, _, admitted := bridge.acquireContext(staleID); admitted {
		t.Fatal("stale drained ContextID was admitted instead of rejected")
	}
	if _, _, _, _, _, admitted := bridge.acquireContext("nonexistent-id"); admitted {
		t.Fatal("unknown non-empty ContextID was admitted instead of rejected")
	}

	// Verify RunForeground waits for an in-flight canceled command to finish cleanup.
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		cancel()
	}()
	if _, err := bash.RunForeground(ctx, "slow_cleanup", Options{}); err != nil {
		t.Fatal(err)
	}
	if !cleanupDone.Load() {
		t.Fatal("RunForeground returned before canceled host command finished unwinding")
	}
}

func TestQuoteCommandLinePreventsShellInjection(t *testing.T) {
	t.Run("posix_roundtrip", func(t *testing.T) {
		requirePOSIXShell(t)
		dir := t.TempDir()
		pwnFile := filepath.Join(dir, "pwned")
		want := []string{
			"",
			"plain",
			fmt.Sprintf("http://target/?q=$(touch %s)", pwnFile),
			fmt.Sprintf("`touch %s`", pwnFile),
			"{a,b}",
			"*.txt",
			"file?",
			"[a-z]",
			"~root",
			"#not-comment",
			"!bang",
			"VAR=value",
			"two words",
			"a'b",
			`a"b`,
			"line1\nline2",
		}
		var got []string
		reg, _ := loadTestRegistry(t, commandBatch(coretool.Command{
			Name: "capture",
			Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				got = append([]string(nil), e.Args...)
				return nil, nil
			},
		}))
		bash := NewBashTool(dir, 10, nil)
		bash.SetCommandRegistry(reg)
		defer bash.Close()

		line := bash.QuoteCommandLine("capture", want)
		info, out := runAdapterCommand(t, bash, t.Context(), line, dir)
		if info.ExitStatus() != 0 {
			t.Fatalf("quoted command failed: exit=%d out=%q line=%s", info.ExitStatus(), out, line)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("argv mismatch:\n got: %q\nwant: %q\nline: %s", got, want, line)
		}
		if _, err := os.Stat(pwnFile); !os.IsNotExist(err) {
			t.Fatalf("command injection executed: %s exists", pwnFile)
		}
	})

	t.Run("powershell_quoting_rules", func(t *testing.T) {
		pwsh := ShellInfo{Kind: "pwsh", Binary: "pwsh", POSIX: false}
		got := quoteShellCommandLine(pwsh, `C:\Program Files\tool.exe`, []string{"--", "--%", "a'b", "smart\u2019quote", "$(id)"})
		if !strings.HasPrefix(got, "& 'C:\\Program Files\\tool.exe' ") {
			t.Fatalf("spaced executable missing '& ' call operator: %q", got)
		}
		if !strings.Contains(got, "'--'") || !strings.Contains(got, "'--%'") {
			t.Fatalf("PowerShell did not quote '--' / '--%%': %q", got)
		}
		if !strings.Contains(got, "'smart\u2019\u2019quote'") {
			t.Fatalf("PowerShell did not escape Unicode smart quote: %q", got)
		}

		ps5 := ShellInfo{Kind: "powershell", Binary: "powershell", POSIX: false}
		got5 := quoteShellCommandLine(ps5, "gogo", []string{"", `a"b`, `C:\foo bar\`, `C:\foo\`})
		if !strings.Contains(got5, `'""'`) || !strings.Contains(got5, `'a\"b'`) {
			t.Fatalf("PS 5.1 native arg quoting unexpected: %q", got5)
		}
		if !strings.Contains(got5, `'C:\foo bar\\'`) {
			t.Fatalf("PS 5.1 did not double trailing backslash on whitespace arg: %q", got5)
		}
		if !strings.Contains(got5, ` C:\foo\`) {
			t.Fatalf("PS 5.1 altered no-whitespace trailing backslash arg: %q", got5)
		}
		if gotDash := quoteShellCommandLine(pwsh, "-foo", []string{"bar"}); gotDash != "& '-foo' bar" {
			t.Fatalf("PS command starting with '-' = %q", gotDash)
		}
		if gotDigit := quoteShellCommandLine(pwsh, "123", []string{"bar"}); gotDigit != "& '123' bar" {
			t.Fatalf("PS command starting with digit = %q", gotDigit)
		}
		if !strings.Contains(psUTF8Preamble, "Test-Path ('Alias:' + $_.BaseName)") || !strings.Contains(psUTF8Preamble, "$null = $true") {
			t.Fatalf("psUTF8Preamble missing alias guard or $? reset: %q", psUTF8Preamble)
		}
	})

	t.Run("cmd_quoting_and_multiline", func(t *testing.T) {
		cmdShell := ShellInfo{Kind: "cmd", Binary: "cmd.exe", POSIX: false}
		// Must not leave unescaped '"' or unneutralized '%PATH%' inside cmd quotes.
		inj := quoteCmdArgMode(`a" & calc & "b`, false)
		if inj != `"a"\^"" & calc & "\^""b"` {
			t.Fatalf("cmd quote injection escaping = %s", inj)
		}
		pct := quoteCmdArgMode(`%PATH%`, false)
		if pct != `^%"PATH"^%` {
			t.Fatalf("cmd percent escaping = %s", pct)
		}
		bsq := quoteCmdArgMode(`foo\"bar`, false)
		if bsq != `"foo\\"\^""bar"` {
			t.Fatalf("cmd backslash+quote escaping = %s", bsq)
		}
		// Backslashes immediately after '"' or '%' must be placed AFTER the opening '"'
		// so they cannot escape the opening quote for CommandLineToArgvW.
		if got := quoteCmdArgMode(`a"\ hello`, false); got != `"a"\^""\ hello"` {
			t.Fatalf(`quoteCmdArgMode(a"\ hello) = %s`, got)
		}
		if got := quoteCmdArgMode(`a%\ hello`, false); got != `"a"^%"\ hello"` {
			t.Fatalf(`quoteCmdArgMode(a%%\ hello) = %s`, got)
		}
		if got := quoteCmdArgMode(`a"\&calc`, false); got != `"a"\^""\&calc"` {
			t.Fatalf(`quoteCmdArgMode(a"\&calc) = %s`, got)
		}
		// Newlines must be neutralized so they cannot inject commands into cmd.exe.
		if got := quoteCmdArgMode("http://x\r\ncalc.exe", false); strings.ContainsAny(got, "\r\n") || got != `"http://x calc.exe"` {
			t.Fatalf("quoteCmdArgMode did not neutralize newline: %q", got)
		}
		if got := cmdTempScriptCommandLine(`C:\Users\A & B\temp.cmd`); got != `cmd.exe /D /Q /V:OFF /S /C ""C:\Users\A & B\temp.cmd""` {
			t.Fatalf("cmdTempScriptCommandLine = %q", got)
		}
		if got := cmdInlineCommandLine("echo ok"); !strings.Contains(got, "/V:OFF") || !strings.Contains(got, "(chcp 65001 >nul 2>&1 || ver >nul) & echo ok") {
			t.Fatalf("cmdInlineCommandLine = %q", got)
		}
		// Multiline cmd script must use temp .cmd file instead of broken inline cmd /C (...).
		cmd, cleanup, err := buildShellCommand(cmdShell, "echo line1\necho line2", t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		if len(cmd.Args) < 5 || !strings.HasSuffix(cmd.Args[len(cmd.Args)-1], ".cmd") {
			t.Fatalf("multiline cmd did not use temp .cmd script: args=%q", cmd.Args)
		}
	})
}

func TestBridgePreservesCommandInternalDeadlineExceededError(t *testing.T) {
	reg, _ := loadTestRegistry(t, commandBatch(coretool.Command{
		Name: "internal_timeout",
		Run: func(_ context.Context, _ *coretool.Execution) (any, error) {
			return nil, fmt.Errorf("curl: (28) request timed out: %w", context.DeadlineExceeded)
		},
	}))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	var stderrBuf bytes.Buffer
	execRes, err := bash.RunForeground(t.Context(), "internal_timeout", Options{Stderr: &stderrBuf})
	if err != nil {
		t.Fatal(err)
	}
	info, _ := execRes.Session()
	if info.ExitStatus() != 1 {
		t.Fatalf("internal DeadlineExceeded exit status = %d, want 1", info.ExitStatus())
	}
	if !strings.Contains(stderrBuf.String(), "curl: (28) request timed out") {
		t.Fatalf("internal DeadlineExceeded stderr was swallowed: %q", stderrBuf.String())
	}
}

func TestTrapIgnoreIntTimeoutCancelsBridgeCommandAndSendKeysRejectsFinished(t *testing.T) {
	requirePOSIXShell(t)
	bash, reg, state := newAdapterTestBash(t)
	tmux := NewTmuxCommand(bash)
	if _, err := reg.Add(tmux); err != nil {
		t.Fatal(err)
	}

	// Even when the shell ignores SIGINT, session timeout cancels runCtx which
	// cancels the bridge context directly.
	started := time.Now()
	_, err := bash.RunForeground(t.Context(), "trap '' INT; memory_wait", Options{Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("trap '' INT delayed timeout cancellation to %s", elapsed)
	}
	select {
	case <-state.canceled:
	default:
		t.Fatal("host command was not canceled on timeout")
	}

	// send-keys C-c on an already finished session must return an error.
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"new-session", "-d", "-s", "done-sess", "echo ok"},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	<-bash.Manager().Done("done-sess")
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"send-keys", "-t", "done-sess", "C-c"},
		Stdout: io.Discard,
	}); err == nil {
		t.Fatal("send-keys C-c on finished session succeeded instead of erroring")
	}
}

func TestTmuxCompoundScriptDoesNotPolluteKindAndPreQueuedInterruptDoesNotDoubleBackground(t *testing.T) {
	requirePOSIXShell(t)
	bash := NewBashTool(t.TempDir(), 10, nil)
	defer bash.Close()

	holdStarted := make(chan struct{})
	holdRelease := make(chan struct{})
	var holdOnce sync.Once
	reg, _ := loadTestRegistry(t, commandBatch(
		NewTmuxCommand(bash),
		coretool.Command{Name: "hold", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			holdOnce.Do(func() { close(holdStarted) })
			select {
			case <-holdRelease:
				fmt.Fprint(e.Stdout, "held-done")
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	))
	bash.SetCommandRegistry(reg)

	// 1. Compound script calling tmux ls then a long command must NOT be tagged
	// tmux-control: it stays interruptible by Inbox and visible in tmux ls.
	ib := inbox.NewBuffered(16)
	defer ib.Close()
	ctx := inbox.ContextWithInbox(t.Context(), ib)
	resCh := make(chan string, 1)
	go func() {
		r, err := bash.Execute(ctx, bashArgs("tmux ls >/dev/null && hold"))
		if err != nil {
			resCh <- "ERR:" + err.Error()
			return
		}
		resCh <- coretool.ResultText(r)
	}()

	select {
	case <-holdStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("compound script hold did not start")
	}
	msg := inbox.NewUserMessage("interrupt compound")
	msg.Interrupt = true
	if err := ib.Push(msg); err != nil {
		t.Fatal(err)
	}
	select {
	case out := <-resCh:
		if !strings.Contains(out, "background") {
			t.Fatalf("compound script was not backgrounded on Inbox interrupt: %q", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("compound script ignored Inbox interrupt (Kind polluted by tmux ls)")
	}
	close(holdRelease)

	// 2. Pre-queued Inbox interrupt before calling `bash("tmux wait-for -t ...")`
	// must NOT race and double-background the outer tmux wrapper.
	ib2 := inbox.NewBuffered(16)
	defer ib2.Close()
	preMsg := inbox.NewUserMessage("already pending interrupt")
	preMsg.Interrupt = true
	if err := ib2.Push(preMsg); err != nil {
		t.Fatal(err)
	}
	// Start a target session to wait on.
	if _, err := bash.Execute(t.Context(), bashArgs("tmux new-session -d -s target-wait 'sleep 5'")); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bash.Manager().Kill("target-wait") }()

	res, err := bash.Execute(inbox.ContextWithInbox(t.Context(), ib2), bashArgs("tmux wait-for -t target-wait"))
	if err != nil {
		t.Fatal(err)
	}
	if text := coretool.ResultText(res); !strings.Contains(text, "foreground wait interrupted") {
		t.Fatalf("expected tmux wait-for to handle pre-queued interrupt, got: %q", text)
	}
	if ib2.ActiveProducers() != 1 {
		t.Fatalf("pre-queued interrupt caused double-backgrounding: ActiveProducers=%d, want 1", ib2.ActiveProducers())
	}
}

func TestTmuxPTYBuiltInReceivesInteractiveStdin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix pty test")
	}
	shBin, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	bash, _, _ := newAdapterTestBash(t)
	tmux := NewTmuxCommand(bash)
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"new-session", "-d", "-s", "pty-stdin", shBin},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	// Run memory_upper interactively inside the PTY and feed it input via send-keys.
	for _, step := range []struct {
		keys  []string
		delay time.Duration
	}{
		{[]string{"send-keys", "-t", "pty-stdin", "memory_upper", "Enter"}, 250 * time.Millisecond},
		{[]string{"send-keys", "-t", "pty-stdin", "hello-from-pty", "Enter"}, 100 * time.Millisecond},
		{[]string{"send-keys", "-t", "pty-stdin", "C-d"}, 200 * time.Millisecond},
		{[]string{"send-keys", "-t", "pty-stdin", "exit", "Enter"}, 0},
	} {
		if _, err := tmux.Run(t.Context(), &coretool.Execution{Args: step.keys, Stdout: io.Discard}); err != nil {
			t.Fatal(err)
		}
		if step.delay > 0 {
			time.Sleep(step.delay)
		}
	}
	select {
	case <-bash.Manager().Done("pty-stdin"):
	case <-time.After(10 * time.Second):
		t.Fatalf("pty-stdin did not exit: %q", bash.Manager().PeekOrEmpty("pty-stdin", 40))
	}
	if out := bash.Manager().PeekOrEmpty("pty-stdin", 40); !strings.Contains(out, "HELLO-FROM-PTY") {
		t.Fatalf("PTY built-in did not receive interactive stdin: %q", out)
	}
}

func TestBridgeHideCommandsCloseResurrectionSelfHealAndRegistrySwap(t *testing.T) {
	requirePOSIXShell(t)
	reg1, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "visible", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			fmt.Fprintln(e.Stdout, "v1")
			return nil, nil
		}},
		coretool.Command{Name: "secret_ctrl", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			fmt.Fprintln(e.Stdout, "secret-ran")
			return nil, nil
		}},
	))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg1)
	bash.HideCommands("secret_ctrl")
	defer bash.Close()

	// 1. Visible command works; hidden command fails via shell AND direct bridge RPC.
	info, out := runAdapterCommand(t, bash, t.Context(), "visible", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "v1" {
		t.Fatalf("visible failed: exit=%d out=%q", info.ExitStatus(), out)
	}
	info, _ = runAdapterCommand(t, bash, t.Context(), "secret_ctrl", bash.workDir)
	if info.ExitStatus() == 0 {
		t.Fatal("hidden command succeeded via shell")
	}
	// Direct bridge RPC attempt for hidden command must also be rejected (127).
	b := bash.Bridge()
	conn, err := dialBridge(b.addr)
	if err != nil {
		t.Fatal(err)
	}
	fc := &frameConn{conn: conn}
	reqBytes, _ := json.Marshal(bridgeRequest{Token: b.token, Command: "secret_ctrl"})
	if err := fc.send(frameReq, reqBytes); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	exitCode := -1
	for {
		k, payload, rerr := readFrame(reader)
		if rerr != nil {
			break
		}
		if k == frameExit && len(payload) == 1 {
			exitCode = int(payload[0])
			break
		}
	}
	_ = conn.Close()
	if exitCode != 127 {
		t.Fatalf("direct bridge RPC for hidden command exited %d, want 127", exitCode)
	}

	// 2. Deleted shim dir self-heals on next invocation.
	binDir := b.BinDir()
	if err := os.RemoveAll(binDir); err != nil {
		t.Fatal(err)
	}
	info, out = runAdapterCommand(t, bash, t.Context(), "visible", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "v1" {
		t.Fatalf("bridge did not self-heal deleted shim dir: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 3. SetCommandRegistry swaps backing registry on the live bridge.
	reg2, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "visible", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			fmt.Fprintln(e.Stdout, "v2")
			return nil, nil
		}},
	))
	bash.SetCommandRegistry(reg2)
	info, out = runAdapterCommand(t, bash, t.Context(), "visible", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "v2" {
		t.Fatalf("SetCommandRegistry swap did not take effect: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 4. Close() must prevent Openers() from resurrecting a leaked bridge.
	bash.Close()
	_ = bash.bridgeHostEnv()
	if bash.Bridge() != nil {
		t.Fatal("bridgeHostEnv resurrected CommandBridge after Close()")
	}
}

func TestTmuxNewSessionHandlesQuotedExternalAndShellBuiltins(t *testing.T) {
	requirePOSIXShell(t)
	bash := NewBashTool(t.TempDir(), 10, nil)
	defer bash.Close()
	tmux := NewTmuxCommand(bash)

	// 1. Quoted args containing '()' stay direct PTY (ShapeTTY).
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"new-session", "-d", "-s", "quoted-pty", `sh -c 'echo "(quoted-ok)"'`},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	info, ok := bash.Manager().Get("quoted-pty")
	if !ok || info.Shape != proc.ShapeTTY {
		t.Fatalf("quoted external command lost PTY: %+v", info)
	}
	<-bash.Manager().Done("quoted-pty")
	if out := bash.Manager().PeekOrEmpty("quoted-pty", 10); !strings.Contains(out, "(quoted-ok)") {
		t.Fatalf("quoted-pty output = %q", out)
	}

	// 2. Shell builtin (`cd /tmp`) runs via native shell instead of failing exec.LookPath("cd").
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"new-session", "-d", "-s", "builtin-cd", "cd /tmp"},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatalf("tmux new-session with shell builtin failed: %v", err)
	}
	<-bash.Manager().Done("builtin-cd")
	cdInfo, _ := bash.Manager().Get("builtin-cd")
	if cdInfo.ExitStatus() != 0 {
		t.Fatalf("builtin-cd exit status = %d", cdInfo.ExitStatus())
	}

	// 3. Shell-aware extractSimpleCommand, PowerShell builtins, and tmux control classification.
	posix := ShellInfo{Kind: "bash", Binary: "/bin/bash", POSIX: true}
	cmdShell := ShellInfo{Kind: "cmd", Binary: "cmd.exe", POSIX: false}
	pwsh := ShellInfo{Kind: "pwsh", Binary: "pwsh", POSIX: false}

	argv, ok := extractSimpleCommand(`"/path/to/bin" -test.run=^TestChild$`, posix, false)
	if !ok || !slices.Equal(argv, []string{"/path/to/bin", "-test.run=^TestChild$"}) {
		t.Fatalf("extractSimpleCommand trailing $ = %q ok=%v", argv, ok)
	}
	if _, ok := extractSimpleCommand(`echo $HOME`, posix, false); ok {
		t.Fatal("extractSimpleCommand accepted unquoted variable expansion $HOME")
	}
	if _, ok := extractSimpleCommand(`echo "$HOME"`, posix, false); ok {
		t.Fatal("extractSimpleCommand accepted double-quoted variable expansion $HOME")
	}
	if argv, ok := extractSimpleCommand(`"C:\Program Files\tool.exe" "C:\foo\bar"`, cmdShell, false); !ok || !slices.Equal(argv, []string{`C:\Program Files\tool.exe`, `C:\foo\bar`}) {
		t.Fatalf("cmd Windows path parsing = %q ok=%v", argv, ok)
	}
	if _, ok := extractSimpleCommand(`echo %PATH%`, cmdShell, false); ok {
		t.Fatal("cmd extractSimpleCommand accepted %PATH%")
	}
	if _, ok := extractSimpleCommand(`echo "a\"b"`, cmdShell, false); ok {
		t.Fatal("cmd extractSimpleCommand accepted \\\" inside quotes")
	}
	if argv, ok := extractSimpleCommand(`tool 'it''s ok'`, pwsh, false); !ok || !slices.Equal(argv, []string{"tool", "it's ok"}) {
		t.Fatalf("pwsh single-quote doubling = %q ok=%v", argv, ok)
	}
	if _, ok := extractSimpleCommand("echo \"a`nb\"", pwsh, false); ok {
		t.Fatal("pwsh extractSimpleCommand accepted backtick newline escape")
	}
	if !isShellBuiltin(pwsh, "Start-Sleep") || !isShellBuiltin(pwsh, "Get-ChildItem") || !isShellBuiltin(pwsh, "ls") {
		t.Fatal("PowerShell cmdlets/aliases were not recognized as shell builtins")
	}
	if isShellBuiltin(pwsh, "invalid") {
		t.Fatal("unknown non-hyphen command falsely classified as PowerShell builtin")
	}

	reg, _ := loadTestRegistry(t, commandBatch(NewTmuxCommand(bash)))
	bash.SetCommandRegistry(reg)
	if kind := bash.classifyTmuxControl(`tmux capture-pane -t "$ID" --full`, posix); kind != tmuxFullCaptureKind {
		t.Fatalf("classifyTmuxControl with $ID --full = %q, want %q", kind, tmuxFullCaptureKind)
	}
	if kind := bash.classifyTmuxControl(`tmux capture-pane -t ${ID} --full`, posix); kind != tmuxFullCaptureKind {
		t.Fatalf("classifyTmuxControl with unquoted ${ID} --full = %q, want %q", kind, tmuxFullCaptureKind)
	}
	if kind := bash.classifyTmuxControl(`tmux capture-pane -t ${id} --full`, pwsh); kind != tmuxFullCaptureKind {
		t.Fatalf("classifyTmuxControl in pwsh with unquoted ${id} --full = %q, want %q", kind, tmuxFullCaptureKind)
	}
	if kind := bash.classifyTmuxControl(`tmux capture-pane -t ${ID:-$(pwn)} --full`, posix); kind != "" {
		t.Fatalf("classifyTmuxControl must reject command substitution inside ${...}: got %q", kind)
	}
	if kind := bash.classifyTmuxControl(`tmux wait-for -t "$ID"`, posix); kind != tmuxControlKind {
		t.Fatalf("classifyTmuxControl with $ID wait-for = %q, want %q", kind, tmuxControlKind)
	}
	if kind := bash.classifyTmuxControl(`tmux capture-pane -t $(echo id) --full`, posix); kind != "" {
		t.Fatalf("classifyTmuxControl must reject command substitution: got %q", kind)
	}
	if kind := bash.classifyTmuxControl(`$CMD ls`, posix); kind != "" {
		t.Fatalf("classifyTmuxControl must reject variable command name: got %q", kind)
	}
}

func TestBridgeProcessSubstitutionAndLiteralFDArgs(t *testing.T) {
	if runtime.GOOS == "windows" || DetectShell().Kind != "bash" {
		t.Skip("process substitution requires Unix bash")
	}
	reg, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "memory_echo", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			fmt.Fprintln(e.Stdout, strings.Join(e.Args, " "))
			return nil, nil
		}},
		coretool.Command{Name: "readlist", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			for _, arg := range e.Args {
				path := arg
				if _, v, ok := strings.Cut(arg, "="); ok {
					path = v
				}
				path = strings.TrimPrefix(path, "@")
				lines, err := toolargs.ReadTargetLines(ctx, path, e.Stdin)
				if err != nil {
					return nil, err
				}
				fmt.Fprintf(e.Stdout, "[%s]", strings.Join(lines, ","))
			}
			return nil, nil
		}},
	))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	// 1. Direct process substitution <(cmd)
	info, out := runAdapterCommand(t, bash, t.Context(), "readlist <(memory_echo from-procsub)", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "[from-procsub]" {
		t.Fatalf("procsub: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 2. Flag value and curl-style @ prefix process substitution
	info, out = runAdapterCommand(t, bash, t.Context(), "readlist --file=<(memory_echo flag-val) @<(memory_echo at-val)", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "[flag-val][at-val]" {
		t.Fatalf("flag/@ procsub: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 3. /dev/stdin is NOT rewritten via SCM_RIGHTS; target-list commands read from bridge stdin.
	info, out = runAdapterCommand(t, bash, t.Context(), "memory_echo from-dev-stdin | readlist /dev/stdin", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "[from-dev-stdin]" {
		t.Fatalf("/dev/stdin via bridge stdin: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 4. LFI/SSRF payloads and literal /dev/stdin or /dev/fd/N strings must arrive verbatim without crashing.
	payloadCmd := `memory_echo "http://target/read?file=/proc/self/fd/0" "http://target/?p=/dev/stdin" "/dev/stdin" "/dev/fd/1000" "file=/proc/self/fd/63"`
	info, out = runAdapterCommand(t, bash, t.Context(), payloadCmd, bash.workDir)
	wantPayloads := "http://target/read?file=/proc/self/fd/0 http://target/?p=/dev/stdin /dev/stdin /dev/fd/1000 file=/proc/self/fd/63"
	if info.ExitStatus() != 0 || shellOutput(out) != wantPayloads {
		t.Fatalf("literal FD payloads altered or crashed: exit=%d out=%q want=%q", info.ExitStatus(), shellOutput(out), wantPayloads)
	}

	// 5. Unread process substitution must NOT block before invoking command.
	started := time.Now()
	info, _ = runAdapterCommand(t, bash, t.Context(), "memory_echo <(sleep 10)", bash.workDir)
	if info.ExitStatus() != 0 || time.Since(started) > 3*time.Second {
		t.Fatalf("unread procsub blocked or failed: exit=%d elapsed=%s", info.ExitStatus(), time.Since(started))
	}

	// 6. Canceled read on /dev/stdin and <(sleep 30) must unblock promptly on macOS and Linux.
	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{name: "dev_stdin", cmd: "sleep 30 | readlist /dev/stdin"},
		{name: "procsub", cmd: "readlist <(sleep 30)"},
	} {
		t.Run("cancel_"+tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			begin := time.Now()
			if _, err := bash.RunForeground(ctx, tc.cmd, Options{Timeout: 5 * time.Second}); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(begin); elapsed > 3*time.Second {
				t.Fatalf("canceled %s took %s", tc.name, elapsed)
			}
		})
	}
}

func TestTimeoutKillsTrappedShellPromptlyWhileCtrlCStaysPolite(t *testing.T) {
	requirePOSIXShell(t)
	bash := NewBashTool(t.TempDir(), 10, nil)
	defer bash.Close()

	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{name: "ignore_int", cmd: `trap '' INT; sleep 30`},
		{name: "ignore_int_term", cmd: `trap '' INT TERM; sleep 30`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := time.Now()
			execution, err := bash.RunForeground(t.Context(), tc.cmd, Options{
				Timeout:    200 * time.Millisecond,
				TimeoutSet: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(started); elapsed > 2500*time.Millisecond {
				t.Fatalf("trapped shell timeout stalled for %s", elapsed)
			}
			info, _ := execution.Session()
			if info.State != proc.StateKilled {
				t.Fatalf("state = %q, want killed", info.State)
			}
		})
	}

	t.Run("explicit_ctrl_c_delivers_sigint", func(t *testing.T) {
		tmux := NewTmuxCommand(bash)
		if _, err := tmux.Run(t.Context(), &coretool.Execution{
			Args:   []string{"new-session", "-d", "-s", "trap-int", `trap 'echo caught-int; exit 130' INT; echo ready; while true; do sleep 0.05; done`},
			Stdout: io.Discard,
		}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(bash.Manager().PeekOrEmpty("trap-int", 10), "ready") {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if _, err := tmux.Run(t.Context(), &coretool.Execution{
			Args:   []string{"send-keys", "-t", "trap-int", "C-c"},
			Stdout: io.Discard,
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-bash.Manager().Done("trap-int"):
		case <-time.After(3 * time.Second):
			t.Fatal("trap-int did not exit after C-c")
		}
		out := bash.Manager().PeekOrEmpty("trap-int", 20)
		if !strings.Contains(out, "caught-int") {
			t.Fatalf("expected polite SIGINT handler output, got %q", out)
		}
	})
}

func TestPruneOldDirsRespectsMinAge(t *testing.T) {
	base := t.TempDir()
	keep := "keep-current"
	if err := os.Mkdir(filepath.Join(base, keep), 0o700); err != nil {
		t.Fatal(err)
	}
	total := maxRetainedShimDirs + 10
	oldDirs := make([]string, 0, 5)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("dir-%03d", i)
		full := filepath.Join(base, name)
		if err := os.Mkdir(full, 0o700); err != nil {
			t.Fatal(err)
		}
		if i < 5 {
			past := time.Now().Add(-staleShimDirMinAge - time.Minute)
			if err := os.Chtimes(full, past, past); err != nil {
				t.Fatal(err)
			}
			oldDirs = append(oldDirs, full)
		}
	}
	dangling := filepath.Join(base, "dangling-fresh")
	if err := os.Mkdir(dangling, 0o700); err != nil {
		t.Fatal(err)
	}

	pruneOldDirs(base, keep, func(dir string) bool { return dir == dangling })

	if _, err := os.Stat(dangling); !os.IsNotExist(err) {
		t.Fatal("dangling dir was not immediately removed")
	}
	for _, old := range oldDirs {
		if _, err := os.Stat(old); !os.IsNotExist(err) {
			t.Fatalf("old excess dir %s was not evicted", old)
		}
	}
	// All remaining fresh dirs (maxRetainedShimDirs + 5 + keep) must survive.
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	wantRemaining := (total - len(oldDirs)) + 1
	if len(entries) != wantRemaining {
		t.Fatalf("remaining dirs = %d, want %d (fresh active dirs must not be evicted)", len(entries), wantRemaining)
	}
}

func TestStdoutBackpressureDoesNotDeadlockCancelOrDrain(t *testing.T) {
	requirePOSIXShell(t)
	started := make(chan struct{})
	unwound := make(chan struct{})
	var startOnce, unwoundOnce sync.Once
	reg, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "flood_stdout", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			startOnce.Do(func() { close(started) })
			defer unwoundOnce.Do(func() { close(unwound) })
			chunk := bytes.Repeat([]byte("A"), 64<<10)
			for {
				if _, err := e.Stdout.Write(chunk); err != nil {
					return nil, err
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
		}},
	))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := bash.RunForeground(ctx, "flood_stdout | sleep 30", Options{Timeout: 8 * time.Second})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("flood_stdout did not start")
	}
	// Let the pipe and Unix socket buffers fill completely.
	time.Sleep(150 * time.Millisecond)
	begin := time.Now()
	cancel()

	select {
	case <-unwound:
	case <-time.After(3 * time.Second):
		t.Fatal("flood_stdout did not unwind under stdout backpressure")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(begin); elapsed > 3*time.Second {
			t.Fatalf("RunForeground took %s to unwind under stdout backpressure", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunForeground deadlocked under stdout backpressure")
	}

	// Verify SIGTERM directly to a shim blocked in os.Stdout.Write exits with 143
	// instead of zombifying after conn.Close().
	t.Run("shim_sigterm_while_stdout_pipe_blocked", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX SIGTERM test")
		}
		var out bytes.Buffer
		started := time.Now()
		// Start flood_stdout piped into a downstream process that ignores SIGTERM
		// and never reads, kill ONLY the shim with SIGTERM, and record its exit status.
		script := `
(
  flood_stdout &
  shim=$!
  sleep 0.2
  kill -TERM "$shim"
  wait "$shim"
  rc=$?
  echo "SHIM_RC=$rc" >&2
) | (trap '' TERM; sleep 1.2)
`
		var stderr bytes.Buffer
		_, err := bash.RunForeground(t.Context(), script, Options{
			Timeout: 6 * time.Second,
			Stdout:  &out,
			Stderr:  &stderr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed > 4*time.Second {
			t.Fatalf("shim blocked on stdout stalled on SIGTERM for %s", elapsed)
		}
		gotErr := stderr.String()
		if !strings.Contains(gotErr, "SHIM_RC=143") && !strings.Contains(gotErr, "SHIM_RC=130") {
			t.Fatalf("expected shim to exit on SIGTERM without hanging, stderr=%q", gotErr)
		}
	})
}

func TestBridgeCloseWithConcurrentPendingConnection(t *testing.T) {
	reg, _ := loadTestRegistry(t, commandBatch(coretool.Command{
		Name: "noop", Run: func(context.Context, *coretool.Execution) (any, error) { return nil, nil },
	}))
	bridge, err := NewCommandBridge(t.TempDir(), reg)
	if err != nil {
		t.Fatal(err)
	}
	// Dial and stall without sending frameReq (simulating an idle/half-open peer).
	conn, err := dialBridge(bridge.addr)
	if err != nil {
		bridge.Close()
		t.Fatal(err)
	}
	defer conn.Close()
	time.Sleep(30 * time.Millisecond)

	started := time.Now()
	bridge.Close()
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("bridge.Close stalled for %s with pending connection", elapsed)
	}
}

type slowChunkWriter struct {
	delay time.Duration
	buf   bytes.Buffer
}

func (w *slowChunkWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	return w.buf.Write(p)
}

func TestSlowDownstreamWriterIsNotTruncatedByOrphanDrain(t *testing.T) {
	requirePOSIXShell(t)
	bash := NewBashTool(t.TempDir(), 10, nil)
	defer bash.Close()

	// Emit >128 KiB (at least four 32 KiB chunks) and exit immediately; each
	// downstream Write sleeps 350ms (> orphanPumpIdleGrace = 250ms).
	payload := strings.Repeat("0123456789abcdef", 10<<10) // 160 KiB
	slow := &slowChunkWriter{delay: 350 * time.Millisecond}
	_, err := bash.RunForeground(t.Context(), fmt.Sprintf("printf '%%s' '%s'", payload), Options{
		Stdout: slow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if slow.buf.Len() != len(payload) {
		t.Fatalf("slow downstream writer truncated: got %d bytes, want %d", slow.buf.Len(), len(payload))
	}
}

func TestBridgeHostEnvClearsAmbientContextAndPreservesGORACE(t *testing.T) {
	t.Setenv(bridgeCtxEnv, "stale-outer-ctx")
	t.Setenv("GORACE", "halt_on_error=1")

	reg1, _ := loadTestRegistry(t, commandBatch(coretool.Command{
		Name: "cmd_one", Run: func(context.Context, *coretool.Execution) (any, error) { return nil, nil },
	}))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg1)
	defer bash.Close()

	env := bash.bridgeHostEnv()
	foundCtx := false
	for _, kv := range env {
		if kv == bridgeCtxEnv+"=" {
			foundCtx = true
		}
	}
	if !foundCtx {
		t.Fatalf("bridgeHostEnv did not emit explicit empty %s=: %v", bridgeCtxEnv, env)
	}
	gorace := lookupEnvValue(env, "GORACE")
	if !strings.Contains(gorace, "halt_on_error=1") || !strings.Contains(gorace, "atexit_sleep_ms=0") {
		t.Fatalf("bridgeHostEnv clobbered GORACE: %q", gorace)
	}

	// Swapping the registry after initial sync must immediately refresh BinDir shims.
	firstBinDir := bash.Bridge().BinDir()
	reg2, _ := loadTestRegistry(t, commandBatch(coretool.Command{
		Name: "cmd_two", Run: func(context.Context, *coretool.Execution) (any, error) { return nil, nil },
	}))
	bash.SetCommandRegistry(reg2)
	secondBinDir := bash.Bridge().BinDir()
	if secondBinDir == "" || secondBinDir == firstBinDir {
		t.Fatalf("SetCommandRegistry did not re-sync BinDir: before=%q after=%q", firstBinDir, secondBinDir)
	}
	shimName := "cmd_two"
	if runtime.GOOS == "windows" {
		shimName += ".exe"
	}
	if _, err := os.Lstat(filepath.Join(secondBinDir, shimName)); err != nil {
		t.Fatalf("new registry shim %s missing after SetCommandRegistry: %v", shimName, err)
	}
}

func TestBridgeExitCodeDoesNotMaskNonCanceledErrors(t *testing.T) {
	var stderr bytes.Buffer
	code := bridgeExitCode(errors.New("plain failure"), context.Background(), 0, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "plain failure") {
		t.Fatalf("plain failure: code=%d stderr=%q", code, stderr.String())
	}
}

func TestBridgeFDNamespaceIsolationOutputProcSubAndChildCtxStdinTimeout(t *testing.T) {
	if runtime.GOOS == "windows" || DetectShell().Kind != "bash" {
		t.Skip("requires Unix bash")
	}
	// Hold an open pipe exclusively in the HOST process to verify a shim cannot
	// read it by guessing its numeric /dev/fd/N path.
	hostRead, hostWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hostRead.Close()
	defer hostWrite.Close()
	_, _ = hostWrite.WriteString("HOST_SECRET_FD_DATA\n")

	reg, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "readlist", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			for _, arg := range e.Args {
				path := arg
				if _, v, ok := strings.Cut(arg, "@"); ok {
					path = v
				}
				lines, rerr := toolargs.ReadTargetLines(ctx, path, e.Stdin)
				if rerr != nil {
					return nil, rerr
				}
				fmt.Fprintf(e.Stdout, "[%s]", strings.Join(lines, ","))
			}
			return nil, nil
		}},
		coretool.Command{Name: "writeout", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			w, oerr := toolargs.OpenOutput(ctx, e.Args[0], false, e.Stdout, e.Stderr)
			if oerr != nil {
				return nil, oerr
			}
			defer w.Close()
			_, werr := io.WriteString(w, "written-via-output-procsub\n")
			return nil, werr
		}},
		coretool.Command{Name: "stdin_child_timeout", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			childCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
			defer cancel()
			_, rerr := toolargs.ReadTargetLines(childCtx, "-", e.Stdin)
			return nil, rerr
		}},
	))
	bash := NewBashTool(t.TempDir(), 15, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	// 1. /dev/fd/0 routes to execution.Stdin instead of host FD 0.
	info, out := runAdapterCommand(t, bash, t.Context(), "echo piped-fd0 | readlist /dev/fd/0", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "[piped-fd0]" {
		t.Fatalf("/dev/fd/0 via bridge: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 2. Unforwarded host FD number must be rejected (no cross-process FD leak).
	info, out = runAdapterCommand(t, bash, t.Context(), fmt.Sprintf("readlist /dev/fd/%d", hostRead.Fd()), bash.workDir)
	if info.ExitStatus() == 0 || strings.Contains(out, "HOST_SECRET_FD_DATA") {
		t.Fatalf("unforwarded host FD leaked across bridge: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 3. curl --data-urlencode name@<(cmd) form transfers FD via SCM_RIGHTS.
	info, out = runAdapterCommand(t, bash, t.Context(), "readlist payload@<(echo from-name-at)", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "[from-name-at]" {
		t.Fatalf("name@<(cmd) procsub: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 4. Write-end process substitution >(cmd) works via toolargs.OpenOutput (no macOS EACCES).
	outFile := filepath.Join(bash.workDir, "procsub_out.txt")
	info, out = runAdapterCommand(t, bash, t.Context(), fmt.Sprintf("writeout >(cat > %q); sleep 0.1; cat %q", outFile, outFile), bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "written-via-output-procsub" {
		t.Fatalf("output >(cmd) procsub: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 5. Tool-scoped child ctx timeout unblocks bridgeStdinBuffer.ReadContext promptly.
	// Use a FIFO fed by a background sleeper killed immediately after the command
	// returns so bash itself does not wait 10s for an idle upstream pipeline stage.
	started := time.Now()
	info, _ = runAdapterCommand(t, bash, t.Context(), `mkfifo p && (sleep 10 > p) & spid=$!; stdin_child_timeout < p; rc=$?; kill "$spid" 2>/dev/null; wait "$spid" 2>/dev/null; exit "$rc"`, bash.workDir)
	if info.ExitStatus() == 0 {
		t.Fatalf("stdin_child_timeout unexpectedly exited 0")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("tool child ctx timeout stalled on bridgeStdinBuffer for %s", elapsed)
	}

	// 6. Sync self-heals when individual shim entries are deleted inside an existing binDir.
	binDir := bash.Bridge().BinDir()
	if err := os.Remove(filepath.Join(binDir, shimFileName("readlist"))); err != nil {
		t.Fatal(err)
	}
	info, out = runAdapterCommand(t, bash, t.Context(), "echo healed | readlist -", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "[healed]" {
		t.Fatalf("Sync did not self-heal missing shim link inside existing binDir: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 7. resolveBinaryInEnv resolves from execution.Env PATH while skipping binDir.
	customDir := t.TempDir()
	fakeBin := filepath.Join(customDir, "custom_tty_tool")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gotBin := resolveBinaryInEnv("custom_tty_tool", []string{"PATH=" + binDir + string(os.PathListSeparator) + customDir}, binDir)
	if gotBin != fakeBin {
		t.Fatalf("resolveBinaryInEnv = %q, want %q", gotBin, fakeBin)
	}
}

func TestDrainContextBrokenPipeSlowCleanupAndTmuxSubdirAndQuoting(t *testing.T) {
	t.Run("broken_pipe_slow_cleanup_preserves_exit_zero", func(t *testing.T) {
		requirePOSIXShell(t)
		cleanupFinished := make(chan struct{})
		var once sync.Once
		reg, _ := loadTestRegistry(t, commandBatch(
			coretool.Command{Name: "slow_pipe_producer", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
				for i := 0; i < 10000; i++ {
					if _, err := fmt.Fprintf(e.Stdout, "line-%d\n", i); err != nil {
						break
					}
					select {
					case <-ctx.Done():
						time.Sleep(250 * time.Millisecond)
						once.Do(func() { close(cleanupFinished) })
						return nil, ctx.Err()
					default:
					}
					if i%64 == 0 {
						time.Sleep(time.Millisecond)
					}
				}
				time.Sleep(250 * time.Millisecond)
				once.Do(func() { close(cleanupFinished) })
				return nil, ctx.Err()
			}},
		))
		bash := NewBashTool(t.TempDir(), 10, nil)
		bash.SetCommandRegistry(reg)
		defer bash.Close()

		info, out := runAdapterCommand(t, bash, t.Context(), "slow_pipe_producer | head -n 1", bash.workDir)
		if info.ExitStatus() != 0 {
			t.Fatalf("broken-pipe slow cleanup exit status = %d, want 0 (out=%q)", info.ExitStatus(), out)
		}
		if shellOutput(out) != "line-0" {
			t.Fatalf("broken-pipe output = %q, want line-0", out)
		}
		select {
		case <-cleanupFinished:
		default:
			t.Fatal("DrainContext returned before broken-pipe upstream finished cleanup")
		}
	})

	t.Run("tmux_new_session_inherits_cd_workdir", func(t *testing.T) {
		requirePOSIXShell(t)
		root := t.TempDir()
		sub := filepath.Join(root, "nested-subdir")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		bash := NewBashTool(root, 10, nil)
		defer bash.Close()
		reg, _ := loadTestRegistry(t, commandBatch(NewTmuxCommand(bash)))
		bash.SetCommandRegistry(reg)

		info, out := runAdapterCommand(t, bash, t.Context(), `cd nested-subdir && tmux new-session -d -s subpwd "pwd"`, root)
		if info.ExitStatus() != 0 {
			t.Fatalf("tmux new-session in subdir failed: exit=%d out=%q", info.ExitStatus(), out)
		}
		select {
		case <-bash.Manager().Done("subpwd"):
		case <-time.After(5 * time.Second):
			t.Fatal("subpwd tmux session did not exit")
		}
		got := strings.TrimSpace(bash.Manager().PeekOrEmpty("subpwd", 20))
		if !sameFilePath(got, sub) {
			t.Fatalf("tmux new-session pwd = %q, want %q", got, sub)
		}
	})

	t.Run("windows_quoting_and_dotted_binary_exts", func(t *testing.T) {
		// PowerShell must quote -flag: so parameter binding cannot merge the next token.
		if isSafeUnquotedPowerShell("-flag:") || isSafeUnquotedPowerShell("--opt:val") {
			t.Fatal("isSafeUnquotedPowerShell accepted colon-bearing flag")
		}
		if got := quotePowerShellArg("-flag:", false); got != "'-flag:'" {
			t.Fatalf("quotePowerShellArg(-flag:) = %q", got)
		}
		// Cmd batch mode escapes '%' as '%%' inside quotes.
		if got := quoteCmdArgMode("%PATH%", true); got != `"%%PATH%%"` {
			t.Fatalf("quoteCmdArgMode(batch %%PATH%%) = %q", got)
		}
		// Oversized cmd QuoteCommandLine switches to batch mode escaping.
		bigVal := "%PATH% " + strings.Repeat("x", maxInlineScriptBytes()+64)
		quotedBig := quoteShellCommandLine(ShellInfo{Kind: "cmd", Binary: "cmd.exe"}, "tool", []string{bigVal})
		if !strings.Contains(quotedBig, "%%PATH%%") {
			t.Fatalf("oversized cmd line did not switch to batch %% escaping")
		}
		// Dotted binary names such as python3.11 still append PATHEXT entries.
		exts := windowsResolveExts("python3.11", ".COM;.EXE;.BAT;.CMD")
		if !slices.Equal(exts, []string{"", ".COM", ".EXE", ".BAT", ".CMD"}) {
			t.Fatalf("windowsResolveExts(python3.11) = %q", exts)
		}
		if extsExe := windowsResolveExts("tool.exe", ".COM;.EXE"); !slices.Equal(extsExe, []string{""}) {
			t.Fatalf("windowsResolveExts(tool.exe) = %q", extsExe)
		}
	})
}

func TestBridgeContextTokenBindingPreventsScopeEscapeAndImpersonation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell env override syntax")
	}
	reg, _ := loadTestRegistry(t, commandBatch(coretool.Command{
		Name: "ctxprobe",
		Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			fmt.Fprintln(e.Stdout, "ran")
			return nil, nil
		},
	}))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	// 1. Clearing CYBER_CMD_CTX inside a scoped shell must fail authentication
	// instead of downgrading to the unscoped bridge context.
	info, out := runAdapterCommand(t, bash, t.Context(), `CYBER_CMD_CTX="" ctxprobe`, bash.workDir)
	if info.ExitStatus() == 0 || strings.Contains(out, "ran") {
		t.Fatalf("CYBER_CMD_CTX='' unexpectedly bypassed context token binding: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 2. Forging another active ContextID with the current context's token must fail.
	b := bash.Bridge()
	otherID := b.RegisterContext(t.Context(), nil)
	defer b.DrainContext(otherID, nil)
	info2, out2 := runAdapterCommand(t, bash, t.Context(), fmt.Sprintf(`CYBER_CMD_CTX=%q ctxprobe`, otherID), bash.workDir)
	if info2.ExitStatus() == 0 || strings.Contains(out2, "ran") {
		t.Fatalf("forged CYBER_CMD_CTX=%q unexpectedly succeeded: exit=%d out=%q", otherID, info2.ExitStatus(), out2)
	}

	// 3. Normal scoped call still succeeds.
	info3, out3 := runAdapterCommand(t, bash, t.Context(), `ctxprobe`, bash.workDir)
	if info3.ExitStatus() != 0 || shellOutput(out3) != "ran" {
		t.Fatalf("normal scoped call failed: exit=%d out=%q", info3.ExitStatus(), out3)
	}
}

func TestBridgeAttachedShortFlagProcSubEarlyExitAndSIGTERM(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process substitution and SIGTERM test")
	}
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}

	reg, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{
			Name: "fdread",
			Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
				if len(e.Args) == 0 {
					return nil, fmt.Errorf("missing arg")
				}
				arg := e.Args[0]
				if len(arg) > 2 && arg[0] == '-' {
					arg = arg[2:]
				}
				data, rerr := toolargs.ReadInputBytes(ctx, arg, e.Stdin)
				if rerr != nil {
					return nil, rerr
				}
				_, _ = e.Stdout.Write(data)
				return nil, nil
			},
		},
		coretool.Command{
			Name: "stream_pause",
			Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
				fmt.Fprintln(e.Stdout, "first-line")
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(3 * time.Second):
					fmt.Fprintln(e.Stdout, "second-line")
					return nil, nil
				}
			},
		},
		coretool.Command{
			Name: "coop_term",
			Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
				fmt.Fprintln(e.Stdout, "READY")
				<-ctx.Done()
				return nil, ctx.Err()
			},
		},
	))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg)
	bash.shell = ShellInfo{Kind: "bash", Binary: bashPath, POSIX: true}
	defer bash.Close()

	// 1. Attached short-flag process substitution (-l<(printf ...)) forwards FD cleanly.
	info, out := runAdapterCommand(t, bash, t.Context(), `fdread -l<(printf 'attached-ok\n')`, bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "attached-ok" {
		t.Fatalf("attached short-flag procsub = exit=%d out=%q", info.ExitStatus(), out)
	}

	// 2. Early-exiting consumer on process substitution (head -n 1 <(stream_pause))
	// must NOT fail with exit 125 when upstream pauses >100ms before next write.
	info2, out2 := runAdapterCommand(t, bash, t.Context(), `head -n 1 <(stream_pause)`, bash.workDir)
	if info2.ExitStatus() != 0 || shellOutput(out2) != "first-line" {
		t.Fatalf("early-exiting consumer procsub = exit=%d out=%q", info2.ExitStatus(), out2)
	}

	// 3. Cooperative SIGTERM returns 143 (not 130).
	info3, out3 := runAdapterCommand(t, bash, t.Context(), `coop_term & pid=$!; sleep 0.2; kill -TERM "$pid"; wait "$pid"`, bash.workDir)
	if info3.ExitStatus() != 143 {
		t.Fatalf("cooperative SIGTERM = exit=%d out=%q, want exit 143", info3.ExitStatus(), out3)
	}
}

func TestShellExtractionWindowsCaseAndReservedShellFiltering(t *testing.T) {
	posix := ShellInfo{Kind: "bash", Binary: "/bin/bash", POSIX: true}
	pwsh := ShellInfo{Kind: "pwsh", Binary: "pwsh.exe", POSIX: false}
	cmdShell := ShellInfo{Kind: "cmd", Binary: "cmd.exe", POSIX: false}

	// PowerShell doubled double-quotes, array commas, --%, --, and -param:.
	if argv, ok := extractSimpleCommand(`tool "a""b"`, pwsh, false); !ok || !slices.Equal(argv, []string{"tool", `a"b`}) {
		t.Fatalf(`pwsh doubled double-quote = %q ok=%v`, argv, ok)
	}
	for _, reject := range []string{`tool a,b`, `tool --% foo`, `tool -- foo`, `tool -param:val`} {
		if argv, ok := extractSimpleCommand(reject, pwsh, false); ok {
			t.Fatalf("pwsh extractSimpleCommand(%q) unexpectedly accepted: %q", reject, argv)
		}
	}
	// cmd.exe doubled double-quotes and @ suppression prefix.
	for _, reject := range []string{`tool "a""b"`, `@echo hi`} {
		if argv, ok := extractSimpleCommand(reject, cmdShell, false); ok {
			t.Fatalf("cmd extractSimpleCommand(%q) unexpectedly accepted: %q", reject, argv)
		}
	}
	// POSIX reserved words must be recognized as shell builtins.
	for _, kw := range []string{"time", "if", "for", "while", "until", "case", "coproc", "[[", "function"} {
		if !isShellBuiltin(posix, kw) {
			t.Fatalf("isShellBuiltin(posix, %q) = false, want true", kw)
		}
	}

	// Windows .exe and case-insensitivity in isBridgeCommandForShell & classifyTmuxControl,
	// plus reservedShellNames exclusion in commandNames & isBridgeCommand.
	reg, _ := loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "tmux", Run: func(context.Context, *coretool.Execution) (any, error) { return nil, nil }},
		coretool.Command{Name: "gogo", Run: func(context.Context, *coretool.Execution) (any, error) { return nil, nil }},
		coretool.Command{Name: "bash", Run: func(context.Context, *coretool.Execution) (any, error) { return nil, nil }},
	))
	bash := NewBashTool(t.TempDir(), 10, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	if slices.Contains(bash.commandNames(), "bash") {
		t.Fatalf("commandNames() leaked reserved shell name bash: %q", bash.commandNames())
	}
	if bash.isBridgeCommandForShell("bash", posix) || bash.isBridgeCommandForShell("BASH.EXE", pwsh) {
		t.Fatal("isBridgeCommandForShell accepted reserved shell name")
	}
	if !bash.isBridgeCommandForShell("gogo.exe", pwsh) || !bash.isBridgeCommandForShell("GOGO.EXE", cmdShell) {
		t.Fatal("isBridgeCommandForShell missed Windows .exe / case-insensitive bridge command")
	}
	if kind := bash.classifyTmuxControl(`TMUX.EXE capture-pane -t s1 --full`, pwsh); kind != tmuxFullCaptureKind {
		t.Fatalf("classifyTmuxControl(TMUX.EXE --full) = %q, want %q", kind, tmuxFullCaptureKind)
	}
	if kind := bash.classifyTmuxControl(`tmux.exe ls`, cmdShell); kind != tmuxControlKind {
		t.Fatalf("classifyTmuxControl(tmux.exe ls) = %q, want %q", kind, tmuxControlKind)
	}
}

func TestPipeDrainReaderDoesNotConsumeHardBudgetDuringSlowDownstreamWrites(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	pr := newPipeDrainReader(r)
	defer pr.closeNow()

	// Simulate an active downstream writer (readState == 0: not blocked in f.Read)
	// while the child shell has exited and an orphan still holds the write end open.
	pr.readState.Store(0)
	drainDone := make(chan error, 1)
	go func() {
		drainDone <- pr.drainAfterExit()
	}()

	// Wait longer than orphanPumpIdleGrace: drainAfterExit must NOT close the pipe
	// while readState == 0 (caller is busy writing to a slow downstream sink).
	select {
	case err := <-drainDone:
		t.Fatalf("drainAfterExit closed pipe prematurely while readState == 0: err=%v", err)
	case <-time.After(orphanPumpIdleGrace + 150*time.Millisecond):
	}

	// Once the reader blocks on the quiet pipe (readState > 0), drainAfterExit
	// should close it after orphanPumpIdleGrace.
	pr.readState.Store(time.Now().UnixNano())
	select {
	case err := <-drainDone:
		if err != nil && !errors.Is(err, os.ErrClosed) {
			t.Fatalf("drainAfterExit error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drainAfterExit did not close quiet pipe once reader blocked")
	}
}
