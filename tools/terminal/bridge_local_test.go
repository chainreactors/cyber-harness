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
	"testing"
	"time"

	"github.com/chainreactors/cyber/core/extension"
	"github.com/chainreactors/cyber/core/hooks"
	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
	toolhooks "github.com/chainreactors/cyber/core/tool/hooks"
)

func TestMain(m *testing.M) {
	HandleShim(testLocalRunners())
	os.Exit(m.Run())
}

func testLocalRunners() map[string]coretool.LocalRunner {
	return map[string]coretool.LocalRunner{
		"local_probe": func(ctx context.Context, rt *coretool.LocalRuntime) error {
			cwd, _ := os.Getwd()
			fmt.Fprintf(os.Stdout, "pid=%d cwd=%s proxy=%s ca=%s args=%s\n",
				os.Getpid(), cwd, rt.ProxyURL, rt.CAPath, strings.Join(rt.Args, ","))
			return nil
		},
		"local_io": func(ctx context.Context, rt *coretool.LocalRuntime) error {
			mode := ""
			if len(rt.Args) > 0 {
				mode = rt.Args[0]
			}
			switch mode {
			case "read":
				for _, p := range rt.Args[1:] {
					var data []byte
					var err error
					if p == "-" {
						data, err = io.ReadAll(os.Stdin)
					} else {
						data, err = os.ReadFile(p)
					}
					if err != nil {
						return err
					}
					fmt.Fprintf(os.Stdout, "[%s]", strings.TrimSpace(string(data)))
				}
				fmt.Fprintln(os.Stdout)
				return nil
			case "write":
				if len(rt.Args) < 3 {
					return fmt.Errorf("usage: local_io write <path> <text>")
				}
				f, err := os.OpenFile(rt.Args[1], os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
				if err != nil {
					// On Unix >(cmd) /dev/fd/N already exists; retry without O_CREATE|O_TRUNC.
					f, err = os.OpenFile(rt.Args[1], os.O_WRONLY, 0)
					if err != nil {
						return err
					}
				}
				defer f.Close()
				_, err = io.WriteString(f, rt.Args[2]+"\n")
				return err
			case "resource":
				name := rt.Args[1]
				// Fetch twice to verify client-side caching.
				a, err := rt.Resource(ctx, name)
				if err != nil {
					return err
				}
				b, err := rt.Resource(ctx, name)
				if err != nil {
					return err
				}
				if !bytes.Equal(a, b) {
					return fmt.Errorf("cached resource mismatch")
				}
				fmt.Fprintf(os.Stdout, "len=%d head=%q\n", len(a), string(a[:min(len(a), 8)]))
				return nil
			case "emit":
				for i := 0; i < 3; i++ {
					if err := rt.EmitArtifact(coretool.LocalArtifact{
						ResultID: fmt.Sprintf("r-%d", i),
						Tool:     "local_io",
						Kind:     "finding",
						Target:   "127.0.0.1",
						Data:     []byte(fmt.Sprintf(`{"seq":%d}`, i)),
					}); err != nil {
						return err
					}
				}
				if err := rt.EmitLoot(coretool.LocalLoot{
					ResultID: "r-0",
					Tool:     "local_io",
					Kind:     "finding",
					Target:   "127.0.0.1",
					Priority: "high",
					Tags:     []string{"verified"},
				}); err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, "emitted")
				return nil
			case "fail":
				return fmt.Errorf("boom-once")
			case "sleep_coop", "sleep_coop_timeout":
				fmt.Fprintln(os.Stdout, "READY")
				<-ctx.Done()
				return ctx.Err()
			case "sleep_stuck":
				fmt.Fprintln(os.Stdout, "STUCK")
				select {}
			case "pause_after_line":
				fmt.Fprintln(os.Stdout, "first-line")
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(3 * time.Second):
					fmt.Fprintln(os.Stdout, "second-line")
					return nil
				}
			default:
				return fmt.Errorf("unknown mode: %s", mode)
			}
		},
	}
}

func TestBridgeLocalProcessIsolationProcSubAndProxyForward(t *testing.T) {
	requirePOSIXShell(t)
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	// Hold an open pipe exclusively in the host process to verify a local shim
	// has its own OS FD table and cannot read host FDs.
	hostR, hostW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hostR.Close()
	defer hostW.Close()
	_, _ = hostW.WriteString("HOST_SECRET_DATA\n")

	var reg *coretool.CommandRegistry
	reg, _ = loadTestRegistry(t, commandBatch(
		coretool.Command{Name: "local_probe", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			sess := coretool.LocalSessionFromContext(ctx)
			if sess == nil || !sess.Supports("local_probe") {
				return nil, fmt.Errorf("expected local session")
			}
			egress := coretool.ResolveExecutionEgress(e, "http://default-proxy:8080")
			return nil, sess.RunLocal(ctx, coretool.LocalSpec{
				Command:  "local_probe",
				Args:     e.Args,
				ProxyURL: egress.ProxyURL,
				CAPath:   egress.CAPath,
			})
		}},
		coretool.Command{Name: "local_io", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			sess := coretool.LocalSessionFromContext(ctx)
			if sess == nil || !sess.Supports("local_io") {
				return nil, fmt.Errorf("expected local session")
			}
			return nil, sess.RunLocal(ctx, coretool.LocalSpec{
				Command: "local_io",
				Args:    e.Args,
			})
		}},
		// Simulates `proxy <url> <cmd> ...`: runs in host, sets per-call egress
		// route, and dispatches to a local-capable command inside the same shim.
		coretool.Command{Name: "proxy", Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
			if len(e.Args) < 2 {
				return nil, fmt.Errorf("usage: proxy <url> <cmd>")
			}
			child := &coretool.Execution{
				ID:          e.ID,
				Dir:         e.Dir,
				Env:         coretool.MergeEnv(e.Env, coretool.EgressEnvironment(e.Args[0], "/tmp/test-ca.pem")),
				EnvComplete: e.EnvComplete,
				Stdin:       e.Stdin,
				Stdout:      e.Stdout,
				Stderr:      e.Stderr,
			}
			return reg.Run(ctx, e.Args[1:], child)
		}},
	))

	bash := NewBashTool(root, 15, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	// 1. Subprocess PID != host PID and native CWD follows `cd`.
	info, out := runAdapterCommand(t, bash, t.Context(), "cd sub && local_probe a b", root)
	if info.ExitStatus() != 0 {
		t.Fatalf("local_probe failed: exit=%d out=%q", info.ExitStatus(), out)
	}
	line := shellOutput(out)
	if strings.Contains(line, "pid="+strconv.Itoa(os.Getpid())+" ") {
		t.Fatalf("local_probe ran in host PID: %q", line)
	}
	if !strings.Contains(line, "proxy=http://default-proxy:8080") || !strings.Contains(line, "args=a,b") {
		t.Fatalf("unexpected local_probe output: %q", line)
	}
	if !strings.Contains(line, filepath.Base(sub)) {
		t.Fatalf("local_probe did not inherit cd cwd: %q", line)
	}

	// 2. Host-side proxy wrapper forwards egress + native args into shim-local runner.
	info, out = runAdapterCommand(t, bash, t.Context(), "proxy http://127.0.0.1:9999 local_probe via-proxy", root)
	if info.ExitStatus() != 0 {
		t.Fatalf("proxy->local_probe failed: exit=%d out=%q", info.ExitStatus(), out)
	}
	if got := shellOutput(out); !strings.Contains(got, "proxy=http://127.0.0.1:9999 ca=/tmp/test-ca.pem args=via-proxy") {
		t.Fatalf("proxy forwarding mismatch: %q", got)
	}

	// 3. Native stdin pipe works directly on os.Stdin in shim.
	info, out = runAdapterCommand(t, bash, t.Context(), "printf 'from-stdin\n' | local_io read -", root)
	if info.ExitStatus() != 0 || shellOutput(out) != "[from-stdin]" {
		t.Fatalf("local stdin pipe: exit=%d out=%q", info.ExitStatus(), out)
	}

	// 4. Native bash process substitution <(cmd) and >(cmd) + proxy->local_io <(cmd).
	if bashPath, err := exec.LookPath("bash"); err == nil && runtime.GOOS != "windows" {
		bash.shell = ShellInfo{Kind: "bash", Binary: bashPath, POSIX: true}

		info, out = runAdapterCommand(t, bash, t.Context(), "local_io read <(echo proc-in-1) <(echo proc-in-2)", root)
		if info.ExitStatus() != 0 || shellOutput(out) != "[proc-in-1][proc-in-2]" {
			t.Fatalf("local <(cmd): exit=%d out=%q", info.ExitStatus(), out)
		}

		info, out = runAdapterCommand(t, bash, t.Context(), "proxy http://127.0.0.1:9999 local_io read <(echo via-proxy-procsub)", root)
		if info.ExitStatus() != 0 || shellOutput(out) != "[via-proxy-procsub]" {
			t.Fatalf("proxy->local <(cmd): exit=%d out=%q", info.ExitStatus(), out)
		}

		outFile := filepath.Join(root, "proc_out.txt")
		info, out = runAdapterCommand(t, bash, t.Context(), fmt.Sprintf("local_io write >(cat > %q) native-proc-out; sleep 0.1; cat %q", outFile, outFile), root)
		if info.ExitStatus() != 0 || shellOutput(out) != "native-proc-out" {
			t.Fatalf("local >(cmd): exit=%d out=%q", info.ExitStatus(), out)
		}

		// Host FD number cannot be read by local shim subprocess.
		info, out = runAdapterCommand(t, bash, t.Context(), fmt.Sprintf("local_io read /dev/fd/%d", hostR.Fd()), root)
		if info.ExitStatus() == 0 || strings.Contains(out, "HOST_SECRET_DATA") {
			t.Fatalf("host FD leaked to local shim: exit=%d out=%q", info.ExitStatus(), out)
		}

		// Early-exiting consumer on <(local_io pause_after_line) must preserve exit 0.
		info, out = runAdapterCommand(t, bash, t.Context(), "head -n 1 <(local_io pause_after_line)", root)
		if info.ExitStatus() != 0 || shellOutput(out) != "first-line" {
			t.Fatalf("early-exiting consumer on local procsub: exit=%d out=%q", info.ExitStatus(), out)
		}
	}
}

func TestBridgeLocalGuardrailsResourcesArtifactsAndCancel(t *testing.T) {
	requirePOSIXShell(t)
	root := t.TempDir()

	hookReg := hooks.New()
	var blocked atomic.Bool
	_ = toolhooks.BeforeCommand.On(hookReg, "test-guardrail", func(_ context.Context, ev toolhooks.CommandEvent) (toolhooks.Admission, error) {
		if ev.Name == "local_io" && len(ev.Args) > 0 && ev.Args[0] == "denied" {
			blocked.Store(true)
			return toolhooks.Admission{Deny: errors.New("blocked by guardrail")}, nil
		}
		return toolhooks.Admission{}, nil
	})

	var completedMu sync.Mutex
	var completedErrs []error
	var artifactsAtComplete int
	var artMu sync.Mutex
	var artifacts []coretool.LocalArtifact
	var loots []coretool.LocalLoot
	var artHadCorrelation bool

	_ = toolhooks.CommandCompleted.On(hookReg, "test-completed", func(_ context.Context, ev toolhooks.CommandCompletion) (struct{}, error) {
		completedMu.Lock()
		completedErrs = append(completedErrs, ev.Err)
		artMu.Lock()
		artifactsAtComplete = len(artifacts)
		artMu.Unlock()
		completedMu.Unlock()
		return struct{}{}, nil
	})

	var resourceCalls atomic.Int32
	bigBlob := bytes.Repeat([]byte("ABCDEFGH"), 512*1024) // 4 MiB binary blob

	reg := coretool.NewCommandRegistry()
	set, err := extension.New(
		extension.Provided[*hooks.Registry](hookReg),
		reg,
		extension.Func{LoadFunc: func(scope *extension.Scope) error {
			return extension.Add(scope, coretool.Command{
				Name: "local_io",
				Run: func(ctx context.Context, e *coretool.Execution) (any, error) {
					sess := coretool.LocalSessionFromContext(ctx)
					if sess == nil || !sess.Supports("local_io") {
						return nil, fmt.Errorf("expected local session")
					}
					runCtx := ctx
					var runCancel context.CancelFunc
					if len(e.Args) > 0 && e.Args[0] == "sleep_coop_timeout" {
						runCtx, runCancel = context.WithTimeout(ctx, 200*time.Millisecond)
						defer runCancel()
					}
					return nil, sess.RunLocal(runCtx, coretool.LocalSpec{
						Command: "local_io",
						Args:    e.Args,
						Resource: func(_ context.Context, name string) ([]byte, error) {
							resourceCalls.Add(1)
							switch name {
							case "big":
								return bigBlob, nil
							case "missing":
								return nil, coretool.ErrLocalResourceNotFound
							default:
								return nil, errors.New("unexpected resource: " + name)
							}
						},
						OnArtifact: func(actx context.Context, art coretool.LocalArtifact) error {
							artMu.Lock()
							artifacts = append(artifacts, art)
							if operation.Correlation(actx) != nil {
								artHadCorrelation = true
							}
							artMu.Unlock()
							return nil
						},
						OnLoot: func(_ context.Context, loot coretool.LocalLoot) error {
							artMu.Lock()
							loots = append(loots, loot)
							artMu.Unlock()
							return nil
						},
					})
				},
			})
		}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.Close(context.Background()) })

	bash := NewBashTool(root, 15, nil)
	bash.SetCommandRegistry(reg)
	defer bash.Close()

	// 1. Guardrail denial happens on host before local execution starts.
	info, out := runAdapterCommand(t, bash, t.Context(), "local_io denied", root)
	if info.ExitStatus() == 0 || !blocked.Load() || !strings.Contains(out, "blocked by guardrail") {
		t.Fatalf("guardrail denial failed: exit=%d blocked=%v out=%q", info.ExitStatus(), blocked.Load(), out)
	}

	// 2. Resource RPC transfers multi-MiB blob and caches on shim (1 host call for 2 shim reads).
	info, out = runAdapterCommand(t, bash, t.Context(), "local_io resource big", root)
	if info.ExitStatus() != 0 || shellOutput(out) != fmt.Sprintf(`len=%d head="ABCDEFGH"`, len(bigBlob)) {
		t.Fatalf("resource RPC: exit=%d out=%q", info.ExitStatus(), out)
	}
	if calls := resourceCalls.Load(); calls != 1 {
		t.Fatalf("resourceCalls = %d, want 1 (shim cache miss)", calls)
	}

	// 3. Artifacts and loots arrive with host correlation BEFORE CommandCompleted fires.
	info, out = runAdapterCommand(t, bash, t.Context(), "local_io emit", root)
	if info.ExitStatus() != 0 || shellOutput(out) != "emitted" {
		t.Fatalf("emit: exit=%d out=%q", info.ExitStatus(), out)
	}
	artMu.Lock()
	gotArts, gotLoots, gotCorr := len(artifacts), len(loots), artHadCorrelation
	artMu.Unlock()
	if gotArts != 3 || gotLoots != 1 || !gotCorr {
		t.Fatalf("artifacts=%d loots=%d correlation=%v", gotArts, gotLoots, gotCorr)
	}
	completedMu.Lock()
	gotAtComplete := artifactsAtComplete
	completedMu.Unlock()
	if gotAtComplete != 3 {
		t.Fatalf("artifacts visible at CommandCompleted = %d, want 3", gotAtComplete)
	}

	// 4. Error from local runner is printed ONCE (not duplicated by host bridge) and propagates to CommandCompleted.
	info, out = runAdapterCommand(t, bash, t.Context(), "local_io fail", root)
	if info.ExitStatus() != 1 {
		t.Fatalf("fail exit=%d, want 1 (out=%q)", info.ExitStatus(), out)
	}
	if count := strings.Count(out, "boom-once"); count != 1 {
		t.Fatalf("stderr error printed %d times, want 1: %q", count, out)
	}

	// 5. Cooperative SIGTERM returns 143.
	info, out = runAdapterCommand(t, bash, t.Context(), `local_io sleep_coop & pid=$!; sleep 0.2; kill -TERM "$pid"; wait "$pid"`, root)
	if info.ExitStatus() != 143 {
		t.Fatalf("local SIGTERM exit=%d out=%q, want 143", info.ExitStatus(), out)
	}

	// 6. Local run timeout preserves context.DeadlineExceeded sentinel error on host.
	completedMu.Lock()
	completedErrs = nil
	completedMu.Unlock()
	if _, err := bash.RunForeground(t.Context(), "local_io sleep_coop_timeout", Options{Timeout: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	completedMu.Lock()
	var sawDeadline bool
	for _, cerr := range completedErrs {
		if errors.Is(cerr, context.DeadlineExceeded) {
			sawDeadline = true
			break
		}
	}
	gotErrs := append([]error(nil), completedErrs...)
	completedMu.Unlock()
	if !sawDeadline {
		t.Fatalf("expected context.DeadlineExceeded in CommandCompleted errors, got %v", gotErrs)
	}

	// 7. Host cancellation preserves context.Canceled sentinel error on cooperative local runners.
	completedMu.Lock()
	completedErrs = nil
	completedMu.Unlock()
	coopCtx, coopCancel := context.WithCancel(t.Context())
	defer coopCancel()
	var (
		coopOutMu   sync.Mutex
		coopOut     strings.Builder
		coopStarted atomic.Bool
	)
	if _, err := bash.RunForeground(coopCtx, "local_io sleep_coop", Options{
		Timeout: 5 * time.Second,
		OnOutput: func(chunk []byte) {
			coopOutMu.Lock()
			coopOut.Write(chunk)
			ready := strings.Contains(coopOut.String(), "READY")
			coopOutMu.Unlock()
			if ready && coopStarted.CompareAndSwap(false, true) {
				coopCancel()
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if !coopStarted.Load() {
		t.Fatalf("sleep_coop never printed READY before exit")
	}
	completedMu.Lock()
	var sawCanceled bool
	for _, cerr := range completedErrs {
		if errors.Is(cerr, context.Canceled) || errors.Is(cerr, context.DeadlineExceeded) {
			sawCanceled = true
			break
		}
	}
	gotErrs = append([]error(nil), completedErrs...)
	completedMu.Unlock()
	if !sawCanceled {
		t.Fatalf("expected context cancellation error in CommandCompleted, got %v", gotErrs)
	}

	// 8. Host cancellation terminates even an unresponsive local runner cleanly.
	tctx, tcancel := context.WithCancel(t.Context())
	defer tcancel()
	var (
		stuckOutMu    sync.Mutex
		stuckOut      strings.Builder
		cancelStarted time.Time
		stuckCanceled atomic.Bool
	)
	if _, err := bash.RunForeground(tctx, "local_io sleep_stuck", Options{
		Timeout: 5 * time.Second,
		OnOutput: func(chunk []byte) {
			stuckOutMu.Lock()
			stuckOut.Write(chunk)
			ready := strings.Contains(stuckOut.String(), "STUCK")
			stuckOutMu.Unlock()
			if ready && stuckCanceled.CompareAndSwap(false, true) {
				stuckOutMu.Lock()
				cancelStarted = time.Now()
				stuckOutMu.Unlock()
				tcancel()
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if !stuckCanceled.Load() {
		t.Fatal("sleep_stuck never printed STUCK before exit")
	}
	stuckOutMu.Lock()
	started := cancelStarted
	stuckOutMu.Unlock()
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("stuck local runner took %s to cancel", elapsed)
	}
}
