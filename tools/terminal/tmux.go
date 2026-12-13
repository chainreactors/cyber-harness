package terminal

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/chainreactors/cyber/agent/inbox"
	procbus "github.com/chainreactors/cyber/core/proc"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/core/truncate"
	"github.com/chainreactors/utils/proc"
)

type tmuxCommand struct {
	bash    *BashTool
	manager *procbus.Manager
	start   func(context.Context, string, Options) (*coretool.Execution, error)
}

const tmuxUsage = `tmux - PTY session manager

  new-session [-d] [-s name] [--timeout duration] "command"
      Create session. -d detached (background). -s session name.

  ls / list-sessions
      List all terminal sessions.

  send-keys -t <id> "text" [Enter]
      Send keystrokes. Append Enter/C-m to send newline.

  capture-pane -t <id> [-p] [-n lines] [-c bytes] [--full]
      Show new output since last read (default incremental).
      -n N: last N lines. -c N: last N bytes. --full: entire buffer.

  kill-session -t <id>
      Terminate session.

  wait-for -t <id> [--timeout duration]
      Block until session completes.`

func NewTmuxCommand(bash *BashTool) coretool.Command {
	runner := &tmuxCommand{bash: bash, manager: bash.Manager(), start: bash.Start}
	return coretool.Command{
		Name: "tmux", Usage: tmuxUsage,
		DescriptionPath: "cyber://skills/runtime/tmux.md",
		Run:             runner.run,
	}
}

func (t *tmuxCommand) run(ctx context.Context, execution *coretool.Execution) (any, error) {
	if execution.ID != "" {
		t.manager.SetKind(execution.ID, tmuxControlKind)
	}
	args := execution.Args
	var result string
	var err error
	if len(args) == 0 {
		result = tmuxUsage
	} else {
		switch args[0] {
		case "new", "new-session":
			result, err = t.cmdNewSession(ctx, args[1:], execution)
		case "ls", "list-sessions":
			result, err = t.cmdListSessions(execution.ID)
		case "send", "send-keys":
			result, err = t.cmdSendKeys(args[1:])
		case "peek", "capture-pane":
			result, err = t.cmdCapturePane(args[1:], execution.ID)
		case "kill", "kill-session":
			result, err = t.cmdKillSession(args[1:])
		case "wait", "wait-for":
			result, err = t.cmdWaitFor(ctx, args[1:])
		default:
			result, err = t.cmdImplicitNewSession(ctx, args, execution)
		}
	}
	if err != nil {
		return nil, err
	}
	if result != "" {
		fmt.Fprint(execution.Stdout, result)
	}
	return nil, nil
}

func (t *tmuxCommand) cmdImplicitNewSession(ctx context.Context, args []string, parent *coretool.Execution) (string, error) {
	execution, err := t.createSession(ctx, args, "", proc.DefaultTimeout, true, parent)
	if err != nil {
		return "", err
	}
	info, _ := execution.Session()
	return fmt.Sprintf("%s: 1 windows (created %s) [detached]\nUse `tmux capture-pane -t %s` to check new output.",
		info.ID, info.StartedAt.Format("Mon Jan 2 15:04:05 2006"), info.ID), nil
}

// new-session [-d] [-s name] [--timeout 30m] "command args..."
func (t *tmuxCommand) cmdNewSession(ctx context.Context, args []string, parent *coretool.Execution) (string, error) {
	var detached bool
	var name, timeoutStr string
	var cmdParts []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-d":
			detached = true
		case "-s":
			if i+1 >= len(args) {
				return "", fmt.Errorf("tmux new-session: -s requires a name")
			}
			i++
			name = args[i]
		case "--timeout":
			if i+1 >= len(args) {
				return "", fmt.Errorf("tmux new-session: --timeout requires a duration")
			}
			i++
			timeoutStr = args[i]
		case "--":
			cmdParts = append(cmdParts, args[i+1:]...)
			i = len(args)
		default:
			cmdParts = append(cmdParts, args[i:]...)
			i = len(args)
		}
	}

	if len(cmdParts) == 0 {
		return "", fmt.Errorf("tmux new-session: missing command")
	}

	timeout := proc.DefaultTimeout
	if timeoutStr != "" {
		d, err := time.ParseDuration(timeoutStr)
		if err != nil {
			return "", fmt.Errorf("tmux new-session: invalid timeout %q: %w", timeoutStr, err)
		}
		timeout = d
	}

	execution, err := t.createSession(ctx, cmdParts, name, timeout, detached, parent)
	if err != nil {
		return "", err
	}

	info, _ := execution.Session()
	if detached {
		return fmt.Sprintf("%s: 1 windows (created %s) [detached]\nUse `tmux capture-pane -t %s` to check new output.",
			info.ID, info.StartedAt.Format("Mon Jan 2 15:04:05 2006"), info.ID), nil
	}
	if ib := inbox.FromContext(ctx); ib != nil {
		return coretool.ResultText(t.bash.waitOrBackground(execution, ctx, ib, 0)), nil
	}

	result, err := t.manager.Wait(ctx, info.ID, timeout)
	if err != nil {
		return "", err
	}
	output := t.manager.PeekOrEmpty(info.ID, 50)
	if result.ExitStatus() != 0 {
		output += fmt.Sprintf("\n[exit code: %d]", result.ExitStatus())
	}
	return output, nil
}

// sessionCommand resolves tmux new-session command parts into a display/shell
// command line and an optional direct argv slice (for attaching interactive
// external commands straight to a real PTY without an intermediate shell).
func sessionCommand(shell ShellInfo, parts []string) (cmdLine string, directArgv []string) {
	if len(parts) > 1 {
		return quoteShellCommandLine(shell, parts[0], parts[1:]), append([]string(nil), parts...)
	}
	cmdLine = parts[0]
	// Only attach directly to a PTY when the single string is a plain command
	// with no shell operators, globs, or variable expansions.
	if !hasShellMeta(cmdLine) {
		if argv, err := coretool.SplitCommandLine(cmdLine); err == nil && len(argv) > 0 && argv[0] != "" && !strings.Contains(argv[0], "=") {
			directArgv = argv
		}
	}
	return cmdLine, directArgv
}

func hasShellMeta(s string) bool {
	if strings.ContainsAny(s, "|&;<>()`*?[{#~!\n\r") {
		return true
	}
	for i := 0; i < len(s)-1; i++ {
		if s[i] == '$' && strings.IndexByte(" \t\r\n'\"", s[i+1]) < 0 {
			return true
		}
	}
	return false
}

// createSession starts the session's command. A detached session outlives the
// tool call that created it, so it hands its lifetime to the process manager;
// a foreground session stays bound to the call, so canceling the call also
// cancels the command.
func (t *tmuxCommand) createSession(ctx context.Context, cmdParts []string, name string, timeout time.Duration, detached bool, parent *coretool.Execution) (*coretool.Execution, error) {
	cmdLine, directArgv := sessionCommand(t.bash.Shell(), cmdParts)
	options := Options{Name: name, Timeout: timeout, TimeoutSet: true, interactive: true, argv: directArgv}
	if parent != nil {
		options.route = parent.Route
	}
	execution, err := t.start(ctx, cmdLine, options)
	if err != nil {
		return nil, err
	}
	if detached {
		execution.DetachParent()
		if parent != nil && parent.OnBackground != nil {
			parent.OnBackground(execution)
		}
		info, _ := execution.Session()
		t.bash.startMonitor(info, execution.Dir, inbox.FromContext(ctx))
	}
	return execution, nil
}

// ls / list-sessions
func (t *tmuxCommand) cmdListSessions(selfID string) (string, error) {
	var items []proc.Info
	for _, it := range t.manager.List() {
		if !isTmuxControlKind(it.Kind) && (selfID == "" || it.ID != selfID) {
			items = append(items, it)
		}
	}
	if len(items) == 0 {
		return "no server running on this host", nil
	}
	sort.Slice(items, func(i, j int) bool { return items[i].StartedAt.Before(items[j].StartedAt) })

	var sb strings.Builder
	for _, it := range items {
		var elapsed time.Duration
		if it.State == proc.StateRunning {
			elapsed = time.Since(it.StartedAt).Round(time.Second)
		} else {
			elapsed = it.EndedAt.Sub(it.StartedAt).Round(time.Second)
		}
		cmd := truncate.Clip(it.Command, 50)
		// tmux style: "session_name: 1 windows (created ...) [state]"
		fmt.Fprintf(&sb, "%s (%s): %s [%s %s] %s\n",
			it.ID, it.Name, cmd, it.State, elapsed, it.StartedAt.Format("Mon Jan 2 15:04:05 2006"))
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// send-keys -t <id> "text" [Enter] [C-m] [C-c]
func (t *tmuxCommand) cmdSendKeys(args []string) (string, error) {
	id, rest := parseTarget(args)
	if id == "" {
		return "", fmt.Errorf("tmux send-keys: -t <id> required")
	}
	if len(rest) == 0 {
		return "", fmt.Errorf("tmux send-keys: keys required")
	}
	info, ok := t.manager.Get(id)
	isTTY := ok && info.Shape == proc.ShapeTTY
	enter := byte('\n')
	if isTTY {
		enter = '\r'
	}

	var buf strings.Builder
	var interrupt bool
	for _, key := range rest {
		switch key {
		case "Enter", "C-m":
			buf.WriteByte(enter)
		case "C-c":
			if !isTTY {
				interrupt = true
				continue
			}
			buf.WriteByte(0x03)
		case "C-d":
			buf.WriteByte(0x04)
		case "C-z":
			buf.WriteByte(0x1a)
		case "Escape":
			buf.WriteByte(0x1b)
		case "Space":
			buf.WriteByte(' ')
		case "Tab":
			buf.WriteByte('\t')
		case "BSpace":
			buf.WriteByte(0x7f)
		default:
			buf.WriteString(key)
		}
	}

	data := buf.String()
	if len(data) > 0 {
		if err := t.manager.Write(id, []byte(data)); err != nil {
			return "", err
		}
	}
	if interrupt {
		if err := t.manager.Stop(id, proc.StopOptions{From: proc.SigInterrupt}); err != nil {
			return "", err
		}
		return fmt.Sprintf("sent C-c to %s", id), nil
	}
	return fmt.Sprintf("sent %d bytes to %s", len(data), id), nil
}

// capture-pane -t <id> [-p] [-n lines] [-c bytes] [--full]
func (t *tmuxCommand) cmdCapturePane(args []string, selfID string) (string, error) {
	id, rest := parseTarget(args)
	if id == "" {
		return "", fmt.Errorf("tmux capture-pane: -t <id> required")
	}

	lines := 0
	bytes := 0
	full := false
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "-p":
		case "--full":
			full = true
		case "--new":
		case "-n":
			if i+1 < len(rest) {
				i++
				_, _ = fmt.Sscanf(rest[i], "%d", &lines)
			}
		case "-c", "--bytes":
			if i+1 < len(rest) {
				i++
				_, _ = fmt.Sscanf(rest[i], "%d", &bytes)
			}
		}
	}
	if full && selfID != "" {
		t.manager.SetKind(selfID, tmuxFullCaptureKind)
	}

	if bytes > 0 {
		output, err := t.manager.PeekBytes(id, bytes)
		if err != nil {
			return "", err
		}
		if output == "" {
			return "(no output yet)", nil
		}
		return output, nil
	}

	if lines > 0 || full {
		if lines <= 0 {
			lines = 30
		}
		output, err := t.manager.Peek(id, lines)
		if err != nil {
			return "", err
		}
		if output == "" {
			return "(no output yet)", nil
		}
		return output, nil
	}

	output, more, err := t.manager.PeekNew(id, 0)
	if err != nil {
		return "", err
	}
	if output == "" {
		return "(no new output since last read; use --full or -n <lines> to re-read)", nil
	}
	if more {
		output += "\n\n[more output available; run `tmux capture-pane -t " + id + "` again]"
	}
	return output, nil
}

// kill-session -t <id>
func (t *tmuxCommand) cmdKillSession(args []string) (string, error) {
	id, _ := parseTarget(args)
	if id == "" {
		return "", fmt.Errorf("tmux kill-session: -t <id> required")
	}
	if err := t.manager.Kill(id); err != nil {
		return "", err
	}
	return fmt.Sprintf("killed session %s", id), nil
}

// wait-for -t <id> [--timeout 60s]
func (t *tmuxCommand) cmdWaitFor(ctx context.Context, args []string) (string, error) {
	id, rest := parseTarget(args)
	if id == "" {
		return "", fmt.Errorf("tmux wait-for: -t <id> required")
	}

	timeout := 60 * time.Second
	for i := 0; i < len(rest); i++ {
		if rest[i] == "--timeout" && i+1 < len(rest) {
			i++
			d, err := time.ParseDuration(rest[i])
			if err != nil {
				return "", fmt.Errorf("tmux wait-for: invalid timeout: %w", err)
			}
			timeout = d
		}
	}

	if ib := inbox.FromContext(ctx); ib != nil {
		if _, ok := t.manager.Get(id); !ok {
			return "", fmt.Errorf("tmux session %s not found", id)
		}
		var expired <-chan time.Time
		if timeout > 0 {
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			expired = timer.C
		}
		select {
		case <-t.manager.Done(id):
		case <-ib.InterruptSignal():
			info, ok := t.manager.Get(id)
			if !ok {
				return "", fmt.Errorf("tmux session %s not found", id)
			}
			if info.State == proc.StateRunning {
				t.bash.startMonitor(info, "", ib)
				return fmt.Sprintf("%s: still running in tmux; foreground wait interrupted. Completion will arrive through Inbox.", id), nil
			}
		case <-ctx.Done():
			return "", ctx.Err()
		case <-expired:
			return fmt.Sprintf("%s: wait timed out; inspect with tmux capture-pane", id), nil
		}
	}
	info, err := t.manager.Wait(ctx, id, timeout)
	if err != nil {
		return "", err
	}
	if info.State == proc.StateRunning {
		return fmt.Sprintf("%s: still running (%s elapsed)",
			info.ID, time.Since(info.StartedAt).Round(time.Second)), nil
	}
	duration := info.EndedAt.Sub(info.StartedAt).Round(time.Second)
	return fmt.Sprintf("%s: %s (exit %d, %s)", info.ID, info.State, info.ExitStatus(), duration), nil
}

func parseTarget(args []string) (string, []string) {
	var id string
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-t" && i+1 < len(args) {
			i++
			id = args[i]
		} else {
			rest = append(rest, args[i])
		}
	}
	return id, rest
}
