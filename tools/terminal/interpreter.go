package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"sync"

	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/utils/proc"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

func (t *BashTool) interpreterAttachment(script *syntax.File, execution *coretool.Execution, options Options) proc.Attachment {
	return proc.AttachFunc(func(ctx context.Context) (*proc.Attached, error) {
		input, inputWriter := io.Pipe()
		output, outputWriter := io.Pipe()
		stdin := io.Reader(input)
		if options.Stdin != nil {
			stdin = options.Stdin
		} else if !options.keepStdin && !options.interactive {
			// Foreground commands have no input producer. Deliver EOF immediately;
			// only explicit background/interactive sessions accept later tmux input.
			_ = inputWriter.Close()
		}
		done := make(chan proc.Result, 1)
		go func() {
			defer outputWriter.Close()
			defer input.Close()
			// An interpreter may return with background handlers still alive.
			// Close admission, cancel and drain them before output or ownership
			// is released; an abandoned command cannot outlive this session.
			runCtx, cancelCommands := context.WithCancel(ctx)
			defer cancelCommands()
			var commandMu sync.Mutex
			var commands sync.WaitGroup
			active, closed := 0, false
			stdout := joinedWriter(outputWriter, options.Stdout)
			stderr := joinedWriter(outputWriter, options.Stderr)
			runner, err := interp.New(
				interp.Dir(execution.Dir),
				interp.Env(expand.ListEnviron(append(os.Environ(), execution.Env...)...)),
				interp.StdIO(stdin, stdout, stderr),
				interp.ExecHandlers(func(_ interp.ExecHandlerFunc) interp.ExecHandlerFunc {
					return func(callCtx context.Context, argv []string) error {
						commandMu.Lock()
						if closed {
							commandMu.Unlock()
							return context.Canceled
						}
						commands.Add(1)
						active++
						commandMu.Unlock()
						defer func() { commandMu.Lock(); active--; commandMu.Unlock(); commands.Done() }()
						hc := interp.HandlerCtx(callCtx)
						id, err := execution.WaitID(callCtx)
						if err != nil {
							return err
						}
						parent := &coretool.Execution{
							ID: id, Dir: hc.Dir, Env: exportedShellEnv(hc.Env), EnvComplete: true,
							Stdin: hc.Stdin, Stdout: hc.Stdout, Stderr: hc.Stderr,
						}
						details, runErr := coretool.RunCommand(callCtx, t.registry, argv, parent)
						if execution.Command == argv[0] {
							execution.SetDetails(details)
						}
						if runErr == nil {
							return nil
						}
						var exit *exec.ExitError
						if errors.As(runErr, &exit) {
							return interp.ExitStatus(exit.ExitCode())
						}
						var coded interface{ ExitCode() int }
						if errors.As(runErr, &coded) {
							return interp.ExitStatus(coded.ExitCode())
						}
						if errors.Is(runErr, exec.ErrNotFound) {
							fmt.Fprintln(hc.Stderr, runErr)
							return interp.ExitStatus(127)
						}
						if callCtx.Err() != nil {
							return callCtx.Err()
						}
						fmt.Fprintln(hc.Stderr, runErr)
						return interp.ExitStatus(1)
					}
				}),
			)
			if err == nil {
				err = runScript(runCtx, runner, script)
			}
			commandMu.Lock()
			closed = true
			abandoned := active > 0
			commandMu.Unlock()
			cancelCommands()
			commands.Wait()
			if abandoned && ctx.Err() == nil {
				fmt.Fprintln(stderr, "shell left unfinished background commands; canceled remaining work")
				err = interp.ExitStatus(125)
			}
			// A child operation can surface context.Canceled for its parent's
			// deadline. Preserve the session's authoritative cancellation cause.
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			status := 0
			var exit interp.ExitStatus
			if errors.As(err, &exit) {
				status = int(exit)
			} else if err != nil {
				status = 1
				if ctx.Err() == nil {
					fmt.Fprintln(stderr, err)
				}
			}
			done <- proc.Result{Err: err, Status: &status}
		}()
		stop := context.AfterFunc(ctx, func() { _ = input.CloseWithError(ctx.Err()) })
		return &proc.Attached{
			Shape:  proc.ShapeFunc,
			Wait:   func() proc.Result { return <-done },
			Output: output, Input: inputWriter,
			Close: func() error { stop(); return inputWriter.Close() },
		}, nil
	})
}

func runScript(ctx context.Context, runner *interp.Runner, script *syntax.File) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("shell interpreter failed: %v", recovered)
		}
	}()
	return runner.Run(ctx, script)
}

func exportedShellEnv(env expand.Environ) []string {
	// Environ.Each may repeat a name: later values shadow earlier ones,
	// including unset and unexported values. Filtering while appending would
	// retain the inherited export even after the shell removed it.
	exported := make(map[string]string)
	env.Each(func(name string, value expand.Variable) bool {
		if value.IsSet() && value.Exported {
			exported[name] = value.String()
		} else {
			delete(exported, name)
		}
		return true
	})
	values := make([]string, 0, len(exported))
	for name, value := range exported {
		values = append(values, name+"="+value)
	}
	sort.Strings(values)
	return values
}
