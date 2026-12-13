//go:build windows

package terminal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coretool "github.com/chainreactors/cyber/core/tool"
)

func TestWindowsNativePwshAndCmdPipelines(t *testing.T) {
	var streamCanceled atomic.Bool
	var streamLines atomic.Int64

	newTestBashForShell := func(t *testing.T, shell ShellInfo) (*BashTool, string) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "work dir 中文")
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		reg, _ := loadTestRegistry(t, commandBatch(
			coretool.Command{Name: "gogo", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
				if len(e.Args) > 0 {
					switch e.Args[0] {
					case "-args":
						b, _ := json.Marshal(e.Args[1:])
						fmt.Fprintln(e.Stdout, string(b))
						return nil, nil
					case "-json":
						fmt.Fprintln(e.Stdout, `{"ip":"10.0.0.1","port":80,"status":"open"}`)
						fmt.Fprintln(e.Stdout, `{"ip":"10.0.0.2","port":443,"status":"open"}`)
						return nil, nil
					case "-stream":
						streamCanceled.Store(false)
						streamLines.Store(0)
						for i := 1; i <= 300; i++ {
							select {
							case <-ctx.Done():
								streamCanceled.Store(true)
								return nil, ctx.Err()
							default:
							}
							if _, err := fmt.Fprintf(e.Stdout, "item-%d\n", i); err != nil {
								streamCanceled.Store(true)
								return nil, err
							}
							streamLines.Add(1)
							time.Sleep(10 * time.Millisecond)
						}
						return nil, nil
					case "-bin":
						_, err := e.Stdout.Write([]byte{0x00, 0x01, 0xff, 0x41, 0x0a})
						return nil, err
					}
				}
				fmt.Fprintln(e.Stdout, "gogo:"+strings.Join(e.Args, " "))
				return nil, nil
			}},
			coretool.Command{Name: "upper", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				data, err := io.ReadAll(e.Stdin)
				if err != nil {
					return nil, err
				}
				_, err = e.Stdout.Write(bytes.ToUpper(data))
				return nil, err
			}},
			coretool.Command{Name: "binlen", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				data, err := io.ReadAll(e.Stdin)
				if err != nil {
					return nil, err
				}
				fmt.Fprintf(e.Stdout, "len=%d hex=%x\n", len(data), data)
				return nil, nil
			}},
			coretool.Command{Name: "showenv", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				val := ""
				for _, kv := range e.Env {
					if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "MY_VAR") {
						val = v
					}
				}
				fmt.Fprintf(e.Stdout, "dir=%s|var=%s\n", filepath.Base(e.Dir), val)
				return nil, nil
			}},
			coretool.Command{Name: "fail7", Run: func(context.Context, *coretool.Execution) (any, error) {
				return nil, adapterTestExitError{code: 7}
			}},
			newTakeNCommand(3),
		))
		bash := NewBashTool(dir, 15, nil).WithShell(shell)
		bash.SetCommandRegistry(reg)
		t.Cleanup(bash.Close)
		return bash, dir
	}

	for _, psKind := range []string{"pwsh", "powershell"} {
		t.Run(psKind, func(t *testing.T) {
			psBin, err := exec.LookPath(psKind)
			if err != nil {
				t.Skip(psKind + " not installed")
			}
			bash, dir := newTestBashForShell(t, ShellInfo{Kind: psKind, Binary: psBin, POSIX: false})

			// 1. Direct built-in with Windows backslash path & QuoteCommandLine round-trip
			info, out := runAdapterCommand(t, bash, t.Context(), `gogo -f C:\foo\bar.txt`, dir)
			if info.ExitStatus() != 0 || shellOutput(out) != `gogo:-f C:\foo\bar.txt` {
				t.Fatalf("windows path: exit=%d out=%q", info.ExitStatus(), out)
			}
			wantQuoted := []string{`C:\foo bar\config.yaml`, "two words", "a'b"}
			info, out = runAdapterCommand(t, bash, t.Context(), bash.QuoteCommandLine("gogo", append([]string{"-args"}, wantQuoted...)), dir)
			var gotQuoted []string
			if err := json.Unmarshal([]byte(shellOutput(out)), &gotQuoted); err != nil || info.ExitStatus() != 0 || fmt.Sprint(gotQuoted) != fmt.Sprint(wantQuoted) {
				t.Fatalf("%s QuoteCommandLine: exit=%d got=%q want=%q err=%v", psKind, info.ExitStatus(), gotQuoted, wantQuoted, err)
			}

			// 2. Native PowerShell JSON object pipeline -> in-process command
			info, out = runAdapterCommand(t, bash, t.Context(), `gogo -json | ConvertFrom-Json | Where-Object { $_.port -eq 443 } | ForEach-Object { $_.ip } | upper`, dir)
			if info.ExitStatus() != 0 || shellOutput(out) != "10.0.0.2" {
				t.Fatalf("%s json pipeline: exit=%d out=%q", psKind, info.ExitStatus(), out)
			}

			// 3. cd + env propagation
			info, out = runAdapterCommand(t, bash, t.Context(), `$env:MY_VAR = 'hello world'; Set-Location sub; showenv`, dir)
			if info.ExitStatus() != 0 || shellOutput(out) != "dir=sub|var=hello world" {
				t.Fatalf("%s env/cd: exit=%d out=%q", psKind, info.ExitStatus(), out)
			}

			// 4. Exit code propagation & conditional recovery
			info, _ = runAdapterCommand(t, bash, t.Context(), `fail7`, dir)
			if info.ExitStatus() != 7 {
				t.Fatalf("%s fail7 exit=%d, want 7", psKind, info.ExitStatus())
			}
			recoveryCmd := `fail7 2>$null; if ($LASTEXITCODE -ne 0) { gogo recovered }`
			if psKind == "pwsh" {
				recoveryCmd = `fail7 2>$null || gogo recovered`
			}
			info, out = runAdapterCommand(t, bash, t.Context(), recoveryCmd, dir)
			if info.ExitStatus() != 0 || shellOutput(out) != "gogo:recovered" {
				t.Fatalf("%s recovery: exit=%d out=%q", psKind, info.ExitStatus(), out)
			}

			// 5. Broken pipe cancels host goroutine (Windows PowerShell 5.1 terminates
			// upstream native processes with -1 on Select-Object -First N; pwsh 7 exits 0)
			info, out = runAdapterCommand(t, bash, t.Context(), `gogo -stream | Select-Object -First 3`, dir)
			if (psKind == "pwsh" && info.ExitStatus() != 0) || shellOutput(out) != "item-1\nitem-2\nitem-3" {
				t.Fatalf("%s broken pipe: exit=%d out=%q", psKind, info.ExitStatus(), out)
			}
			deadline := time.Now().Add(2 * time.Second)
			for !streamCanceled.Load() && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if !streamCanceled.Load() || streamLines.Load() >= 100 {
				t.Fatalf("%s broken pipe did not cancel host command: canceled=%v lines=%d", psKind, streamCanceled.Load(), streamLines.Load())
			}

			// 6. Lossless binary pipeline (PowerShell 7+ supports raw byte pipes natively)
			if psKind == "pwsh" {
				info, out = runAdapterCommand(t, bash, t.Context(), `gogo -bin | binlen`, dir)
				if info.ExitStatus() != 0 || shellOutput(out) != "len=5 hex=0001ff410a" {
					t.Fatalf("pwsh binary pipe: exit=%d out=%q", info.ExitStatus(), out)
				}
			}

			// 7. Native PowerShell state isolation and explicit exit code
			info, _ = runAdapterCommand(t, bash, t.Context(), `$env:LEAK_PS = 'bad'; Set-Location sub; exit 7`, dir)
			if info.ExitStatus() != 7 {
				t.Fatalf("%s explicit exit 7: got %d", psKind, info.ExitStatus())
			}
			info, out = runAdapterCommand(t, bash, t.Context(), `if ($env:LEAK_PS) { exit 99 }; Split-Path -Leaf (Get-Location).Path`, dir)
			if info.ExitStatus() != 0 || shellOutput(out) != filepath.Base(dir) {
				t.Fatalf("%s state isolation: exit=%d out=%q", psKind, info.ExitStatus(), out)
			}

			// 8. Oversized script (> maxInlineScriptBytes) exercises temp .ps1 path
			pad := strings.Repeat("# padding-comment-line-to-exceed-windows-inline-script-threshold\n", (maxInlineScriptBytes()/65)+4)
			info, out = runAdapterCommand(t, bash, t.Context(), pad+"gogo oversized-ps | upper\n", dir)
			if info.ExitStatus() != 0 || shellOutput(out) != "GOGO:OVERSIZED-PS" {
				t.Fatalf("%s oversized script: exit=%d out=%q", psKind, info.ExitStatus(), out)
			}
		})
	}

	t.Run("cmd", func(t *testing.T) {
		cmdBin, err := exec.LookPath("cmd")
		if err != nil {
			t.Skip("cmd not installed")
		}
		bash, dir := newTestBashForShell(t, ShellInfo{Kind: "cmd", Binary: cmdBin, POSIX: false})

		// 1. Args + empty arg + special chars + CJK + Windows path
		info, out := runAdapterCommand(t, bash, t.Context(), `gogo -args "" "two words" "a&b|c>d^e" "你好世界" "C:\foo\bar"`, dir)
		var got []string
		if err := json.Unmarshal([]byte(shellOutput(out)), &got); err != nil {
			t.Fatalf("cmd args unmarshal: %q (%v)", out, err)
		}
		want := []string{"", "two words", "a&b|c>d^e", "你好世界", `C:\foo\bar`}
		if info.ExitStatus() != 0 || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("cmd args: exit=%d got=%q want=%q", info.ExitStatus(), got, want)
		}

		// 2. mem | findstr | mem pipeline
		info, out = runAdapterCommand(t, bash, t.Context(), `gogo -json | findstr 443 | upper`, dir)
		if info.ExitStatus() != 0 || !strings.Contains(out, `"PORT":443`) {
			t.Fatalf("cmd pipeline: exit=%d out=%q", info.ExitStatus(), out)
		}

		// 3. cd + env propagation
		info, out = runAdapterCommand(t, bash, t.Context(), `set "MY_VAR=hello world" && cd sub && showenv`, dir)
		if info.ExitStatus() != 0 || shellOutput(out) != "dir=sub|var=hello world" {
			t.Fatalf("cmd env/cd: exit=%d out=%q", info.ExitStatus(), out)
		}

		// 4. Exit code + && / ||
		info, out = runAdapterCommand(t, bash, t.Context(), `fail7 2>nul && gogo nope || gogo recovered`, dir)
		if info.ExitStatus() != 0 || shellOutput(out) != "gogo:recovered" {
			t.Fatalf("cmd conditional: exit=%d out=%q", info.ExitStatus(), out)
		}

		// 5. Broken pipe cancels host goroutine
		info, out = runAdapterCommand(t, bash, t.Context(), `gogo -stream | take3`, dir)
		if info.ExitStatus() != 0 || shellOutput(out) != "item-1\nitem-2\nitem-3" {
			t.Fatalf("cmd broken pipe: exit=%d out=%q", info.ExitStatus(), out)
		}
		deadline := time.Now().Add(2 * time.Second)
		for !streamCanceled.Load() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !streamCanceled.Load() || streamLines.Load() >= 100 {
			t.Fatalf("cmd broken pipe did not cancel host command: canceled=%v lines=%d", streamCanceled.Load(), streamLines.Load())
		}

		// 6. Lossless binary pipeline
		info, out = runAdapterCommand(t, bash, t.Context(), `gogo -bin | binlen`, dir)
		if info.ExitStatus() != 0 || shellOutput(out) != "len=5 hex=0001ff410a" {
			t.Fatalf("cmd binary pipe: exit=%d out=%q", info.ExitStatus(), out)
		}

		// 7. QuoteCommandLine round-trip with Windows config paths and spaces
		wantQuoted := []string{`C:\foo bar\config.yaml`, "two words", "a'b"}
		info, out = runAdapterCommand(t, bash, t.Context(), bash.QuoteCommandLine("gogo", append([]string{"-args"}, wantQuoted...)), dir)
		var gotQuoted []string
		if err := json.Unmarshal([]byte(shellOutput(out)), &gotQuoted); err != nil || info.ExitStatus() != 0 || fmt.Sprint(gotQuoted) != fmt.Sprint(wantQuoted) {
			t.Fatalf("cmd QuoteCommandLine: exit=%d got=%q want=%q err=%v", info.ExitStatus(), gotQuoted, wantQuoted, err)
		}

		// 8. Oversized script (> maxInlineScriptBytes) exercises temp .cmd path
		pad := strings.Repeat("rem padding-comment-line-to-exceed-windows-inline-script-threshold\r\n", (maxInlineScriptBytes()/68)+4)
		info, out = runAdapterCommand(t, bash, t.Context(), pad+"gogo oversized-cmd | upper\r\n", dir)
		if info.ExitStatus() != 0 || shellOutput(out) != "GOGO:OVERSIZED-CMD" {
			t.Fatalf("cmd oversized script: exit=%d out=%q", info.ExitStatus(), out)
		}
	})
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
