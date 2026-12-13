package terminal

import (
	"bufio"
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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coretool "github.com/chainreactors/cyber/core/tool"
)

// TestComplexShellPerfReport runs realistic, complex multi-stage shell stress
// and latency/throughput scenarios across the active OS shells.
// Opt-in via CYBER_PERF_REPORT=1 so normal `go test` runs remain fast.
func TestComplexShellPerfReport(t *testing.T) {
	if os.Getenv("CYBER_PERF_REPORT") != "1" {
		t.Skip("set CYBER_PERF_REPORT=1 to run the complex shell performance report")
	}

	var floodCanceled atomic.Bool
	var floodLines atomic.Int64

	// Deterministic 20 MiB pattern and its expected SHA-256 digest.
	const streamTotalBytes = 20 << 20
	pattern := bytes.Repeat([]byte{0x00, 0x01, 0xfe, 0xff, 'A', 'Z', '\n', '\r'}, 4096) // 32 KiB chunk
	wantHash := func() string {
		h := sha256.New()
		rem := streamTotalBytes
		for rem > 0 {
			n := len(pattern)
			if n > rem {
				n = rem
			}
			_, _ = h.Write(pattern[:n])
			rem -= n
		}
		return hex.EncodeToString(h.Sum(nil))
	}()

	makeRegistry := func(t *testing.T) *coretool.CommandRegistry {
		t.Helper()
		reg, _ := loadTestRegistry(t, commandBatch(
			coretool.Command{Name: "gogo", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				fmt.Fprintln(e.Stdout, "gogo:"+strings.Join(e.Args, " "))
				return nil, nil
			}},
			coretool.Command{Name: "mem_echo", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				fmt.Fprintln(e.Stdout, strings.Join(e.Args, " "))
				return nil, nil
			}},
			coretool.Command{Name: "mem_upper", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				data, err := io.ReadAll(e.Stdin)
				if err != nil {
					return nil, err
				}
				_, err = e.Stdout.Write(bytes.ToUpper(data))
				return nil, err
			}},
			coretool.Command{Name: "mem_count", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				sc := bufio.NewScanner(e.Stdin)
				sc.Buffer(make([]byte, 64<<10), 4<<20)
				n := 0
				for sc.Scan() {
					if strings.TrimSpace(sc.Text()) != "" {
						n++
					}
				}
				fmt.Fprintln(e.Stdout, n)
				return nil, sc.Err()
			}},
			coretool.Command{Name: "mem_filter", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				needle := ""
				if len(e.Args) > 0 {
					needle = e.Args[0]
				}
				sc := bufio.NewScanner(e.Stdin)
				sc.Buffer(make([]byte, 64<<10), 4<<20)
				bw := bufio.NewWriterSize(e.Stdout, 64<<10)
				for sc.Scan() {
					line := sc.Text()
					if needle == "" || strings.Contains(line, needle) {
						_, _ = bw.WriteString(line)
						_ = bw.WriteByte('\n')
					}
				}
				_ = bw.Flush()
				return nil, sc.Err()
			}},
			coretool.Command{Name: "gen_jsonl", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				n := 1000
				if len(e.Args) > 0 {
					if parsed, err := strconv.Atoi(e.Args[0]); err == nil && parsed > 0 {
						n = parsed
					}
				}
				bw := bufio.NewWriterSize(e.Stdout, 64<<10)
				for i := 0; i < n; i++ {
					port := 80
					status := "open"
					switch i % 3 {
					case 1:
						port = 443
					case 2:
						port = 22
						status = "closed"
					}
					_, _ = fmt.Fprintf(bw, "{\"ip\":\"10.0.%d.%d\",\"port\":%d,\"status\":\"%s\"}\n", (i/250)%250, (i%250)+1, port, status)
				}
				return nil, bw.Flush()
			}},
			coretool.Command{Name: "gen_seq", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				start, end := 1, 100
				if len(e.Args) >= 2 {
					start, _ = strconv.Atoi(e.Args[0])
					end, _ = strconv.Atoi(e.Args[1])
				}
				bw := bufio.NewWriterSize(e.Stdout, 64<<10)
				for i := start; i <= end; i++ {
					_, _ = fmt.Fprintf(bw, "host-%06d\n", i)
				}
				return nil, bw.Flush()
			}},
			coretool.Command{Name: "mem_work", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				id := "0"
				if len(e.Args) > 0 {
					id = e.Args[0]
				}
				fmt.Fprintf(e.Stdout, "worker-%s\n", id)
				return nil, nil
			}},
			coretool.Command{Name: "mem_bytes", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				rem := streamTotalBytes
				if len(e.Args) > 0 {
					if parsed, err := strconv.Atoi(e.Args[0]); err == nil && parsed > 0 {
						rem = parsed
					}
				}
				for rem > 0 {
					n := len(pattern)
					if n > rem {
						n = rem
					}
					if _, err := e.Stdout.Write(pattern[:n]); err != nil {
						return nil, err
					}
					rem -= n
				}
				return nil, nil
			}},
			coretool.Command{Name: "mem_sha256", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				h := sha256.New()
				n, err := io.Copy(h, e.Stdin)
				if err != nil {
					return nil, err
				}
				fmt.Fprintf(e.Stdout, "%d:%s\n", n, hex.EncodeToString(h.Sum(nil)))
				return nil, nil
			}},
			coretool.Command{Name: "mem_flood", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
				floodCanceled.Store(false)
				floodLines.Store(0)
				total := 1000000
				if len(e.Args) > 0 {
					if parsed, err := strconv.Atoi(e.Args[0]); err == nil && parsed > 0 {
						total = parsed
					}
				}
				for i := 1; i <= total; i++ {
					select {
					case <-ctx.Done():
						floodCanceled.Store(true)
						return nil, ctx.Err()
					default:
					}
					if _, err := fmt.Fprintf(e.Stdout, "flood-%07d\n", i); err != nil {
						floodCanceled.Store(true)
						return nil, err
					}
					floodLines.Add(1)
					if i%100 == 0 {
						time.Sleep(time.Millisecond)
					}
				}
				return nil, nil
			}},
			coretool.Command{Name: "mem_env", Run: func(_ context.Context, e *coretool.Execution) (any, error) {
				var myVar, bar string
				for _, kv := range e.Env {
					k, v, ok := strings.Cut(kv, "=")
					if !ok {
						continue
					}
					if strings.EqualFold(k, "MY_VAR") {
						myVar = v
					}
					if strings.EqualFold(k, "BAR") {
						bar = v
					}
				}
				fmt.Fprintf(e.Stdout, "dir=%s|MY_VAR=%s|BAR=%s\n", filepath.Base(e.Dir), myVar, bar)
				return nil, nil
			}},
			newTakeNCommand(5),
		))
		return reg
	}

	var shells []ShellInfo
	if runtime.GOOS == "windows" {
		if def := DetectShell(); def.POSIX {
			shells = append(shells, def)
		}
		if p, err := exec.LookPath("pwsh"); err == nil {
			shells = append(shells, ShellInfo{Kind: "pwsh", Binary: p, POSIX: false})
		}
		if p, err := exec.LookPath("cmd"); err == nil {
			shells = append(shells, ShellInfo{Kind: "cmd", Binary: p, POSIX: false})
		}
	} else {
		shells = append(shells, DetectShell())
	}

	exePath, _ := os.Executable()
	var exeMB float64
	if st, err := os.Stat(exePath); err == nil {
		exeMB = float64(st.Size()) / (1024 * 1024)
	}
	t.Logf("Host: %s/%s | exe=%s (%.1f MB)", runtime.GOOS, runtime.GOARCH, exePath, exeMB)

	for _, sh := range shells {
		t.Run(sh.Kind, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			bash := NewBashTool(dir, 60, nil).WithShell(sh)
			bash.SetCommandRegistry(makeRegistry(t))
			defer bash.Close()

			// Warm up shim dir once and report sync time
			tSync := time.Now()
			if _, err := bash.ensureBridge(); err != nil {
				t.Fatal(err)
			}
			t.Logf("[%s] binary=%s | shimDir=%s (sync=%v)", sh.Kind, sh.Binary, bash.Bridge().BinDir(), time.Since(tSync).Round(time.Microsecond))

			// 1. Direct built-in through unified shell path (10 iterations)
			const directIters = 10
			t0 := time.Now()
			for i := 0; i < directIters; i++ {
				info, out := runAdapterCommand(t, bash, t.Context(), "gogo -i 10.0.0.1 -p top2", dir)
				if info.ExitStatus() != 0 || shellOutput(out) != "gogo:-i 10.0.0.1 -p top2" {
					t.Fatalf("direct builtin: exit=%d out=%q", info.ExitStatus(), out)
				}
			}
			dt := time.Since(t0)
			t.Logf("  01_direct_builtin_unified (10x)      total=%-8v avg=%v/op", dt.Round(time.Millisecond), (dt / directIters).Round(time.Microsecond))

			runCase := func(label, script string, verify func(exit int, out string) string) {
				start := time.Now()
				info, out := runAdapterCommand(t, bash, t.Context(), script, dir)
				elapsed := time.Since(start)
				note := verify(info.ExitStatus(), out)
				t.Logf("  %-36s elapsed=%-8v %s", label, elapsed.Round(time.Millisecond), note)
			}

			switch sh.Kind {
			case "bash", "sh":
				runCase("02_single_shim_in_shell", `gogo -i 10.0.0.1 -p top2 | cat`, func(exit int, out string) string {
					if exit != 0 || shellOutput(out) != "gogo:-i 10.0.0.1 -p top2" {
						t.Fatalf("exit=%d out=%q", exit, out)
					}
					return "ok"
				})
				runCase("03_deep_6stage_mixed_pipeline",
					`set -o pipefail; gen_jsonl 3000 | awk '/"open"/{print}' | mem_filter '"port":443' | sort | mem_upper | uniq | tee stage6.txt | wc -l`,
					func(exit int, out string) string {
						if exit != 0 || shellOutput(out) != "1000" {
							t.Fatalf("6-stage: exit=%d out=%q", exit, out)
						}
						return "rows=1000"
					})
				runCase("04_serial_loop_20_shims",
					`for i in $(seq 1 20); do mem_echo "row-$i"; done | mem_count`,
					func(exit int, out string) string {
						if exit != 0 || shellOutput(out) != "20" {
							t.Fatalf("serial 20: exit=%d out=%q", exit, out)
						}
						return "calls=21 (20 loop + 1 count)"
					})
				runCase("05_parallel_fanout_16x8",
					`seq 1 16 | xargs -P 8 -I {} mem_work {} | sort | mem_count`,
					func(exit int, out string) string {
						if exit != 0 || shellOutput(out) != "16" {
							t.Fatalf("parallel 16: exit=%d out=%q", exit, out)
						}
						return "workers=16 concurrency=8"
					})
				if sh.Kind == "bash" {
					runCase("06_process_subst_comm_3000",
						`comm -12 <(gen_seq 1 1500 | mem_upper | sort) <(gen_seq 751 2250 | mem_upper | sort) | mem_count`,
						func(exit int, out string) string {
							if exit != 0 || shellOutput(out) != "750" {
								t.Fatalf("proc subst: exit=%d out=%q", exit, out)
							}
							return "overlap=750"
						})
				}
				t20Direct := time.Now()
				info20d, out20d := runAdapterCommand(t, bash, t.Context(), `mem_bytes 20971520 | mem_sha256`, dir)
				d20d := time.Since(t20Direct)
				want20 := fmt.Sprintf("%d:%s", streamTotalBytes, wantHash)
				if info20d.ExitStatus() != 0 || shellOutput(out20d) != want20 {
					t.Fatalf("20MB direct stream: exit=%d out=%q want=%q", info20d.ExitStatus(), out20d, want20)
				}
				t.Logf("  %-36s elapsed=%-8v throughput=%.1f MB/s sha256=MATCH", "07a_throughput_20MB_mem_mem", d20d.Round(time.Millisecond), 20.0/d20d.Seconds())

				t20 := time.Now()
				info20, out20 := runAdapterCommand(t, bash, t.Context(), `mem_bytes 20971520 | cat | mem_sha256`, dir)
				d20 := time.Since(t20)
				if info20.ExitStatus() != 0 || shellOutput(out20) != want20 {
					t.Fatalf("20MB stream: exit=%d out=%q want=%q", info20.ExitStatus(), out20, want20)
				}
				mbps := 20.0 / d20.Seconds()
				t.Logf("  %-36s elapsed=%-8v throughput=%.1f MB/s sha256=MATCH", "07b_throughput_20MB_mem_os_mem", d20.Round(time.Millisecond), mbps)

				runCase("08_broken_pipe_1M_head5", `mem_flood 1000000 | head -n 5`, func(exit int, out string) string {
					if exit != 0 || len(strings.Split(shellOutput(out), "\n")) != 5 {
						t.Fatalf("broken pipe: exit=%d out=%q", exit, out)
					}
					deadline := time.Now().Add(2 * time.Second)
					for !floodCanceled.Load() && time.Now().Before(deadline) {
						time.Sleep(5 * time.Millisecond)
					}
					if !floodCanceled.Load() {
						t.Fatalf("host flood was not canceled (lines=%d)", floodLines.Load())
					}
					return fmt.Sprintf("canceled=true hostLines=%d/1000000", floodLines.Load())
				})

				runCase("09_nested_subshells_env_cwd",
					`OUT=$(MY_VAR="a b|c&d" bash -c 'cd sub; BAR="$MY_VAR::inner" sh -c "mem_env | mem_upper"'); printf '%s\n' "$OUT"`,
					func(exit int, out string) string {
						want := "DIR=SUB|MY_VAR=A B|C&D|BAR=A B|C&D::INNER"
						if exit != 0 || shellOutput(out) != want {
							t.Fatalf("nested: exit=%d out=%q want=%q", exit, out, want)
						}
						return "nested_depth=3 ok"
					})

			case "pwsh":
				runCase("02_single_shim_in_shell", `gogo -i 10.0.0.1 -p top2 | ForEach-Object { $_ }`, func(exit int, out string) string {
					if exit != 0 || shellOutput(out) != "gogo:-i 10.0.0.1 -p top2" {
						t.Fatalf("exit=%d out=%q", exit, out)
					}
					return "ok"
				})
				runCase("03_deep_ps_json_pipeline_3000",
					`gen_jsonl 3000 | ConvertFrom-Json | Where-Object { $_.status -eq 'open' -and $_.port -eq 443 } | ForEach-Object { $_.ip } | mem_upper | Set-Content stage6.txt; (Get-Content stage6.txt).Count`,
					func(exit int, out string) string {
						if exit != 0 || shellOutput(out) != "1000" {
							t.Fatalf("pwsh json 3000: exit=%d out=%q", exit, out)
						}
						return "rows=1000"
					})
				runCase("04_serial_loop_20_shims",
					`1..20 | ForEach-Object { mem_echo "row-$_" } | mem_count`,
					func(exit int, out string) string {
						if exit != 0 || shellOutput(out) != "20" {
							t.Fatalf("pwsh serial 20: exit=%d out=%q", exit, out)
						}
						return "calls=21"
					})
				runCase("05_parallel_fanout_16x8",
					`1..16 | ForEach-Object -Parallel { mem_work $_ } -ThrottleLimit 8 | mem_count`,
					func(exit int, out string) string {
						if exit != 0 || shellOutput(out) != "16" {
							t.Fatalf("pwsh parallel 16: exit=%d out=%q", exit, out)
						}
						return "workers=16 concurrency=8"
					})
				t20 := time.Now()
				info20, out20 := runAdapterCommand(t, bash, t.Context(), `mem_bytes 20971520 | mem_sha256`, dir)
				d20 := time.Since(t20)
				want20 := fmt.Sprintf("%d:%s", streamTotalBytes, wantHash)
				if info20.ExitStatus() != 0 || shellOutput(out20) != want20 {
					t.Fatalf("pwsh 20MB stream: exit=%d out=%q want=%q", info20.ExitStatus(), out20, want20)
				}
				t.Logf("  %-36s elapsed=%-8v throughput=%.1f MB/s sha256=MATCH", "07_throughput_20MB_mem_mem", d20.Round(time.Millisecond), 20.0/d20.Seconds())

				runCase("08_broken_pipe_1M_first5", `mem_flood 1000000 | Select-Object -First 5`, func(exit int, out string) string {
					if exit != 0 || len(strings.Split(shellOutput(out), "\n")) != 5 {
						t.Fatalf("pwsh broken pipe: exit=%d out=%q", exit, out)
					}
					deadline := time.Now().Add(2 * time.Second)
					for !floodCanceled.Load() && time.Now().Before(deadline) {
						time.Sleep(5 * time.Millisecond)
					}
					if !floodCanceled.Load() {
						t.Fatalf("pwsh host flood was not canceled (lines=%d)", floodLines.Load())
					}
					return fmt.Sprintf("canceled=true hostLines=%d/1000000", floodLines.Load())
				})

				runCase("09_nested_pwsh_cmd_env_cwd",
					`$env:MY_VAR = 'hello world'; Set-Location sub; $env:BAR = 'nested_ps'; cmd /D /Q /C "mem_env | mem_upper"`,
					func(exit int, out string) string {
						want := "DIR=SUB|MY_VAR=HELLO WORLD|BAR=NESTED_PS"
						if exit != 0 || shellOutput(out) != want {
							t.Fatalf("pwsh nested: exit=%d out=%q want=%q", exit, out, want)
						}
						return "nested pwsh->cmd->mem ok"
					})

			case "cmd":
				runCase("02_single_shim_in_shell", `gogo -i 10.0.0.1 -p top2 | findstr gogo`, func(exit int, out string) string {
					if exit != 0 || shellOutput(out) != "gogo:-i 10.0.0.1 -p top2" {
						t.Fatalf("exit=%d out=%q", exit, out)
					}
					return "ok"
				})
				runCase("03_deep_cmd_pipeline_3000",
					`gen_jsonl 3000 | findstr /C:"open" | mem_filter 443 | mem_upper | mem_count`,
					func(exit int, out string) string {
						if exit != 0 || shellOutput(out) != "1000" {
							t.Fatalf("cmd 3000: exit=%d out=%q", exit, out)
						}
						return "rows=1000"
					})
				runCase("04_serial_loop_20_shims",
					`(for /L %i in (1,1,20) do @mem_echo row-%i) | mem_count`,
					func(exit int, out string) string {
						if exit != 0 || shellOutput(out) != "20" {
							t.Fatalf("cmd serial 20: exit=%d out=%q", exit, out)
						}
						return "calls=21"
					})
				t20 := time.Now()
				info20, out20 := runAdapterCommand(t, bash, t.Context(), `mem_bytes 20971520 | mem_sha256`, dir)
				d20 := time.Since(t20)
				want20 := fmt.Sprintf("%d:%s", streamTotalBytes, wantHash)
				if info20.ExitStatus() != 0 || shellOutput(out20) != want20 {
					t.Fatalf("cmd 20MB stream: exit=%d out=%q want=%q", info20.ExitStatus(), out20, want20)
				}
				t.Logf("  %-36s elapsed=%-8v throughput=%.1f MB/s sha256=MATCH", "07_throughput_20MB_mem_mem", d20.Round(time.Millisecond), 20.0/d20.Seconds())

				runCase("08_broken_pipe_1M_take5", `mem_flood 1000000 | take5`, func(exit int, out string) string {
					if exit != 0 || len(strings.Split(shellOutput(out), "\n")) != 5 {
						t.Fatalf("cmd broken pipe: exit=%d out=%q", exit, out)
					}
					deadline := time.Now().Add(2 * time.Second)
					for !floodCanceled.Load() && time.Now().Before(deadline) {
						time.Sleep(5 * time.Millisecond)
					}
					if !floodCanceled.Load() {
						t.Fatalf("cmd host flood was not canceled (lines=%d)", floodLines.Load())
					}
					return fmt.Sprintf("canceled=true hostLines=%d/1000000", floodLines.Load())
				})

				runCase("09_nested_cmd_env_cwd",
					`set "MY_VAR=hello world" && set "BAR=nested_cmd" && cd sub && cmd /D /Q /C "mem_env | mem_upper"`,
					func(exit int, out string) string {
						want := "DIR=SUB|MY_VAR=HELLO WORLD|BAR=NESTED_CMD"
						if exit != 0 || shellOutput(out) != want {
							t.Fatalf("cmd nested: exit=%d out=%q want=%q", exit, out, want)
						}
						return "nested cmd->cmd->mem ok"
					})
			}
		})
	}
}
