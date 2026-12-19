package terminal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

func TestNativeShellIsolatesStateAndRecoversAfterCancel(t *testing.T) {
	if !DetectShell().POSIX {
		t.Skip("POSIX shell unavailable")
	}
	bash, _, _ := newAdapterTestBash(t)

	// Mutations and non-zero exits stay scoped to one OS shell execution.
	info, _ := runAdapterCommand(t, bash, t.Context(), "export LEAK_VAR=bad; cd /; exit 7", bash.workDir)
	if info.ExitStatus() != 7 {
		t.Fatalf("exit 7 returned %d", info.ExitStatus())
	}
	info, out := runAdapterCommand(t, bash, t.Context(), `printf '%s|%s' "${LEAK_VAR:-clean}" "$(pwd)"`, bash.workDir)
	if info.ExitStatus() != 0 || !strings.HasPrefix(shellOutput(out), "clean|") {
		t.Fatalf("state leaked across shell runs: exit=%d out=%q", info.ExitStatus(), out)
	}

	// Timeout / cancellation tears down the process tree without affecting subsequent commands.
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	_, _ = bash.RunForeground(ctx, "sleep 30", Options{})

	info, out = runAdapterCommand(t, bash, t.Context(), "memory_echo recovered | memory_upper", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "RECOVERED" {
		t.Fatalf("recovery after cancel failed: exit=%d out=%q", info.ExitStatus(), out)
	}
}

func TestTmuxDirectPipelineAndNestedBridge(t *testing.T) {
	bash, reg, state := newAdapterTestBash(t)
	tmux := NewTmuxCommand(bash)
	if _, err := reg.Add(coretool.Command{Name: "tmux", Usage: tmux.Usage, Run: tmux.Run}); err != nil {
		t.Fatal(err)
	}

	// 1. tmux new-session -d directly running a compound built-in pipeline
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"new-session", "-d", "-s", "direct-pipe", "memory_echo alpha beta | memory_upper"},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bash.Manager().Done("direct-pipe"):
	case <-time.After(10 * time.Second):
		t.Fatalf("direct-pipe did not finish: %q", bash.Manager().PeekOrEmpty("direct-pipe", 40))
	}
	var capOut bytes.Buffer
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"capture-pane", "-t", "direct-pipe"},
		Stdout: &capOut,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(capOut.String(), "ALPHA BETA") {
		t.Fatalf("capture-pane direct-pipe = %q", capOut.String())
	}

	// 2. tmux new-session -d running a blocking built-in, interrupted via tmux send-keys C-c
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"new-session", "-d", "-s", "wait-cc", "memory_wait"},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-state.started:
	case <-time.After(10 * time.Second):
		t.Fatal("wait-cc built-in did not start")
	}
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"send-keys", "-t", "wait-cc", "C-c"},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-state.canceled:
	case <-time.After(10 * time.Second):
		t.Fatal("tmux send-keys C-c did not cancel host built-in")
	}
	select {
	case <-bash.Manager().Done("wait-cc"):
	case <-time.After(10 * time.Second):
		t.Fatal("wait-cc session did not exit after C-c")
	}

	// 3. Nested tmux invocation running inside a detached tmux session via bridge
	if _, err := tmux.Run(t.Context(), &coretool.Execution{
		Args:   []string{"new-session", "-d", "-s", "nested-tmux", "tmux capture-pane -t direct-pipe --full"},
		Stdout: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bash.Manager().Done("nested-tmux"):
	case <-time.After(10 * time.Second):
		t.Fatalf("nested-tmux did not finish: %q", bash.Manager().PeekOrEmpty("nested-tmux", 40))
	}
	if out := bash.Manager().PeekOrEmpty("nested-tmux", 40); !strings.Contains(out, "ALPHA BETA") {
		t.Fatalf("nested tmux via bridge output = %q", out)
	}
}

func TestManagerShellOpenerInheritsBridgeCommands(t *testing.T) {
	bash, _, _ := newAdapterTestBash(t)
	opener := bash.Manager().Openers()["shell"]
	if opener == nil {
		t.Fatal("shell opener missing")
	}
	res, err := opener(t.Context(), proc.OpenSpec{
		Kind: "shell",
		Name: "web-shell-bridge",
	})
	if err != nil {
		t.Skipf("interactive shell opener unavailable: %v", err)
	}
	t.Cleanup(func() { _ = bash.Manager().Kill(res.Info.ID) })

	enter := "\n"
	if res.Info.Shape == proc.ShapeTTY {
		enter = "\r"
	}
	cmd := "memory_echo from-web-shell | memory_upper" + enter + "exit" + enter
	if err := bash.Manager().Write(res.Info.ID, []byte(cmd)); err != nil {
		t.Fatalf("write to shell opener: %v", err)
	}
	select {
	case <-bash.Manager().Done(res.Info.ID):
	case <-time.After(15 * time.Second):
		t.Fatalf("shell opener did not exit: %q", bash.Manager().PeekOrEmpty(res.Info.ID, 40))
	}
	if out := bash.Manager().PeekOrEmpty(res.Info.ID, 40); !strings.Contains(out, "FROM-WEB-SHELL") {
		t.Fatalf("Web PTY shell opener could not invoke bridge command: %q", out)
	}
}

func TestPOSIXShAndComplexShellScenarios(t *testing.T) {
	shBin, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	shells := []ShellInfo{{Kind: "sh", Binary: shBin, POSIX: true}}
	if detected := DetectShell(); detected.Kind == "bash" && detected.Binary != "" {
		shells = append(shells, detected)
	}

	const largeChunks = 160
	largeLine := strings.Repeat("0123456789abcdef", 64) + "\n" // 1025 bytes
	var wantLargeSum string
	{
		h := sha256.New()
		for i := 0; i < largeChunks; i++ {
			_, _ = io.WriteString(h, largeLine)
		}
		wantLargeSum = hex.EncodeToString(h.Sum(nil))
	}

	for _, sh := range shells {
		t.Run(sh.Kind, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "work dir 中文")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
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
				coretool.Command{Name: "memory_mix", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
					fmt.Fprintln(e.Stdout, "OUT:1")
					fmt.Fprintln(e.Stderr, "ERR:1")
					fmt.Fprintln(e.Stdout, "OUT:2")
					fmt.Fprintln(e.Stderr, "ERR:2")
					return nil, nil
				}},
				coretool.Command{Name: "memory_sep", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
					// Emit raw 0x1e bytes alongside text to verify sentinelReader does not false-trigger.
					_, err := e.Stdout.Write([]byte("before\x1emiddle\x1e__CYBER_FAKE__\x1eafter\n"))
					return nil, err
				}},
				coretool.Command{Name: "memory_large", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
					for i := 0; i < largeChunks; i++ {
						if _, err := io.WriteString(e.Stdout, largeLine); err != nil {
							return nil, err
						}
					}
					return nil, nil
				}},
				coretool.Command{Name: "memory_pwd", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
					fmt.Fprintln(e.Stdout, filepath.Base(e.Dir))
					return nil, nil
				}},
			))
			bash := NewBashTool(root, 20, nil).WithShell(sh)
			bash.SetCommandRegistry(reg)
			defer bash.Close()

			// 1. Workdir with spaces + CJK
			info, out := runAdapterCommand(t, bash, t.Context(), "memory_pwd", root)
			if info.ExitStatus() != 0 || shellOutput(out) != "work dir 中文" {
				t.Fatalf("space/CJK workdir: exit=%d out=%q", info.ExitStatus(), out)
			}

			// 2. Multi-line here-doc with quotes, $, backslashes, blank lines
			heredocScript := "memory_upper <<'EOF'\nline 1 $HOME 'single' \"double\" \\slash\n\nline 3 中文\nEOF"
			info, out = runAdapterCommand(t, bash, t.Context(), heredocScript, root)
			wantHeredoc := "LINE 1 $HOME 'SINGLE' \"DOUBLE\" \\SLASH\n\nLINE 3 中文"
			if info.ExitStatus() != 0 || shellOutput(out) != wantHeredoc {
				t.Fatalf("heredoc: exit=%d out=%q want=%q", info.ExitStatus(), out, wantHeredoc)
			}

			// 3. while-read loop + shell function + command substitution + trap EXIT
			complexScript := `
fn() {
  memory_echo "$1" | memory_upper
}
trap 'memory_echo done-trap' EXIT
printf 'one\ntwo\nthree\n' | while IFS= read -r item; do
  val=$(fn "$item")
  printf '[%s]\n' "$val"
done
`
			info, out = runAdapterCommand(t, bash, t.Context(), complexScript, root)
			wantComplex := "[ONE]\n[TWO]\n[THREE]\ndone-trap"
			if info.ExitStatus() != 0 || shellOutput(out) != wantComplex {
				t.Fatalf("loop+func+trap: exit=%d out=%q want=%q", info.ExitStatus(), out, wantComplex)
			}

			// 4. Separate stdout/stderr + 2>&1 redirection
			var stdoutBuf, stderrBuf bytes.Buffer
			execMix, err := bash.RunForeground(t.Context(), "memory_mix", Options{
				WorkDir: root,
				Stdout:  &stdoutBuf,
				Stderr:  &stderrBuf,
			})
			if err != nil {
				t.Fatal(err)
			}
			if s, _ := execMix.Session(); s.ExitStatus() != 0 || shellOutput(stdoutBuf.String()) != "OUT:1\nOUT:2" || shellOutput(stderrBuf.String()) != "ERR:1\nERR:2" {
				t.Fatalf("stdout/stderr split: exit=%d out=%q err=%q", s.ExitStatus(), stdoutBuf.String(), stderrBuf.String())
			}

			// 5. Raw 0x1e sentinel-like bytes in payload must pass through intact
			var sepOut bytes.Buffer
			execSep, err := bash.RunForeground(t.Context(), "memory_sep", Options{WorkDir: root, Stdout: &sepOut})
			if err != nil {
				t.Fatal(err)
			}
			if s, _ := execSep.Session(); s.ExitStatus() != 0 || sepOut.String() != "before\x1emiddle\x1e__CYBER_FAKE__\x1eafter\n" {
				t.Fatalf("sentinel byte payload corrupted: exit=%d out=%q", s.ExitStatus(), sepOut.String())
			}

			// 6. Large streaming output (>160 KiB) lossless verification
			var largeOut bytes.Buffer
			execLarge, err := bash.RunForeground(t.Context(), "memory_large", Options{WorkDir: root, Stdout: &largeOut})
			if err != nil {
				t.Fatal(err)
			}
			gotSum := sha256.Sum256(largeOut.Bytes())
			if s, _ := execLarge.Session(); s.ExitStatus() != 0 || hex.EncodeToString(gotSum[:]) != wantLargeSum {
				t.Fatalf("large stream mismatch: exit=%d bytes=%d got=%s want=%s",
					s.ExitStatus(), largeOut.Len(), hex.EncodeToString(gotSum[:]), wantLargeSum)
			}

			// 7. Oversized script (> maxInlineScriptBytes) via nativeShellAttachment temp-script path
			pad := strings.Repeat("# padding-comment-line-to-exceed-inline-script-threshold\n", (maxInlineScriptBytes()/56)+4)
			bigScript := pad + "memory_echo oversized-ok | memory_upper\n"
			var bigOut bytes.Buffer
			execBig, err := bash.RunForeground(t.Context(), bigScript, Options{
				WorkDir: root,
				Stdin:   strings.NewReader(""), // exercises nativeShellAttachment + temp script
				Stdout:  &bigOut,
			})
			if err != nil {
				t.Fatal(err)
			}
			if s, _ := execBig.Session(); s.ExitStatus() != 0 || shellOutput(bigOut.String()) != "OVERSIZED-OK" {
				t.Fatalf("oversized script: exit=%d out=%q", s.ExitStatus(), bigOut.String())
			}
		})
	}
}

func TestBridgeBurstConcurrencyAndDynamicRegistry(t *testing.T) {
	if !DetectShell().POSIX {
		t.Skip("POSIX shell unavailable")
	}
	bash, reg, _ := newAdapterTestBash(t)

	// 1. Burst concurrency: 8 simultaneous pipelines over the shared CommandBridge
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cmd := fmt.Sprintf("memory_echo burst-%d | memory_upper", idx)
			var out bytes.Buffer
			ex, err := bash.RunForeground(t.Context(), cmd, Options{Stdout: &out})
			if err != nil {
				errs <- fmt.Errorf("worker %d: %w", idx, err)
				return
			}
			info, _ := ex.Session()
			want := fmt.Sprintf("BURST-%d", idx)
			if info.ExitStatus() != 0 || shellOutput(out.String()) != want {
				errs <- fmt.Errorf("worker %d: exit=%d out=%q want=%q", idx, info.ExitStatus(), out.String(), want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// 2. Dynamic command registration & retraction
	handle, err := reg.Add(coretool.Command{
		Name: "dyn_late",
		Run: func(_ context.Context, e *coretool.Execution) (any, error) {
			fmt.Fprintln(e.Stdout, "late:"+strings.Join(e.Args, ","))
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	info, out := runAdapterCommand(t, bash, t.Context(), "dyn_late a b | memory_upper", bash.workDir)
	if info.ExitStatus() != 0 || shellOutput(out) != "LATE:A,B" {
		t.Fatalf("dynamically added command failed: exit=%d out=%q", info.ExitStatus(), out)
	}

	if err := handle.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	info, _ = runAdapterCommand(t, bash, t.Context(), "dyn_late after-retract", bash.workDir)
	if info.ExitStatus() == 0 {
		t.Fatal("retracted command still succeeded")
	}
}

func TestPruneOldDirsReclaimsDeletedReplacedAndLegacyShimDirs(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "shims")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}

	// Simulate an ephemeral go-build test binary owning two shim directories.
	orphanParent := filepath.Join(root, "go-build-ephemeral")
	if err := os.MkdirAll(orphanParent, 0o700); err != nil {
		t.Fatal(err)
	}
	orphanExe := filepath.Join(orphanParent, "pkg.test.exe")
	if err := os.WriteFile(orphanExe, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	replacedExe := filepath.Join(root, "cyber-scan.exe")
	if err := os.WriteFile(replacedExe, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveExe := filepath.Join(root, "live.exe")
	if err := os.WriteFile(liveExe, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}

	makeShimDir := func(name, exe string, cmds ...string) string {
		t.Helper()
		dir := filepath.Join(base, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeShimTarget(dir, exe); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range cmds {
			if err := linkShim(exe, dir, cmd); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	dirOrphanA := makeShimDir("orphan-a", orphanExe, "gogo", "spray")
	dirOrphanB := makeShimDir("orphan-b", orphanExe, "gogo")
	dirReplaced := makeShimDir("replaced", replacedExe, "gogo")
	dirLive := makeShimDir("live", liveExe, "curl")
	dirKeep := makeShimDir("keep", orphanExe, "scan")

	dirLegacyFresh := filepath.Join(base, "legacy-fresh")
	dirLegacyOld := filepath.Join(base, "legacy-old")
	for _, dir := range []string{dirLegacyFresh, dirLegacyOld} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-staleShimDirMinAge - time.Minute)
	if err := os.Chtimes(dirLegacyOld, past, past); err != nil {
		t.Fatal(err)
	}

	// While all source executables exist and match, only the expired legacy dir is removed.
	pruneOldDirs(base, "keep", isStaleShimDir)
	for _, dir := range []string{dirOrphanA, dirOrphanB, dirReplaced, dirLive, dirKeep, dirLegacyFresh} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("live dir %s was removed prematurely: %v", filepath.Base(dir), err)
		}
	}
	if _, err := os.Stat(dirLegacyOld); !os.IsNotExist(err) {
		t.Fatalf("expired legacy dir was not removed (err=%v)", err)
	}

	// Deleting the ephemeral binary (including its parent dir) reclaims all sibling shim dirs immediately,
	// while keepKey is always preserved.
	if err := os.RemoveAll(orphanParent); err != nil {
		t.Fatal(err)
	}
	// Replacing replacedExe with a new file makes hardlink shims point to the old inode.
	if err := os.Remove(replacedExe); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replacedExe, []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}

	pruneOldDirs(base, "keep", isStaleShimDir)
	for _, dir := range []string{dirOrphanA, dirOrphanB} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("orphan dir %s was not removed (err=%v)", filepath.Base(dir), err)
		}
	}
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(dirReplaced); !os.IsNotExist(err) {
			t.Fatalf("replaced-binary hardlink dir was not removed (err=%v)", err)
		}
	}
	for _, dir := range []string{dirLive, dirKeep, dirLegacyFresh} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("dir %s should have survived: %v", filepath.Base(dir), err)
		}
	}
}
