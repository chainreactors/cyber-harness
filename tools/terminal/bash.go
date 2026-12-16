package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	aop "github.com/chainreactors/cyber/aop"

	"github.com/chainreactors/cyber/agent/inbox"
	"github.com/chainreactors/cyber/core/hooks"
	"github.com/chainreactors/cyber/core/operation"
	procbus "github.com/chainreactors/cyber/core/proc"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/core/truncate"

	"github.com/chainreactors/cyber/pkg/output"
	"github.com/chainreactors/utils/proc"
)

const (
	defaultTimeout          = 600
	unlimitedTimeout        = time.Duration(1<<63 - 1)
	streamInterval          = 100 * time.Millisecond
	monitorInterval         = 10 * time.Second
	completionRetryInterval = 10 * time.Millisecond
)

// Options controls one foreground execution without mutating the
// BashTool defaults. Runner/WebAgent transports use this entry point while the
// agent-facing Execute method applies the explicit wait/background contract.
type Options struct {
	interactive bool
	keepStdin   bool
	argv        []string
	route       coretool.Egress
	Name        string
	WorkDir     string
	Env         map[string]string
	Timeout     time.Duration
	TimeoutSet  bool
	OnOutput    func([]byte)
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
}

type BashTool struct {
	baseEnv        map[string]string
	hooks          *hooks.Registry
	processMu      sync.Mutex
	processClosed  bool
	processWG      sync.WaitGroup
	workDir        string
	timeout        int
	shell          ShellInfo
	egressProxy    string
	egressProxyCA  string
	egressResolver func(context.Context) (proxyURL, caPath string, release func())
	tasks          *procbus.Manager
	registry       coretool.CommandExecutor
	bridgeMu       sync.Mutex
	bridge         *CommandBridge
	bridgeClosed   bool
	shellMu        sync.RWMutex
	hiddenCommands map[string]struct{}
	maxTimeout     time.Duration
	closeOnce      sync.Once
	monitored      sync.Map // tmux session ID -> notification already installed
}

func NewBashTool(workDir string, timeout int, registry *hooks.Registry) *BashTool {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	tool := &BashTool{
		workDir: workDir,
		timeout: timeout,
		shell:   DetectShell(),
		hooks:   registry,
		tasks:   procbus.NewManager(),
	}
	tool.tasks.SetEnvProvider(tool.bridgeHostEnv)
	return tool
}

func (t *BashTool) Manager() *procbus.Manager { return t.tasks }
func (t *BashTool) Shell() ShellInfo {
	t.shellMu.RLock()
	defer t.shellMu.RUnlock()
	return t.shell
}
func (t *BashTool) WithShell(s ShellInfo) *BashTool {
	t.shellMu.Lock()
	t.shell = s
	t.shellMu.Unlock()
	return t
}
func (t *BashTool) SetEgressProxy(proxy string)    { t.egressProxy = proxy }
func (t *BashTool) SetEgressProxyCA(caPath string) { t.egressProxyCA = caPath }
func (t *BashTool) SetEgressResolver(fn func(context.Context) (string, string, func())) {
	t.egressResolver = fn
}

// SetCommandRegistry supplies the profile-owned command boundary before use
// and starts the persistent command bridge listener immediately. Shim link
// synchronization happens once all extensions finish registering commands
// (on first command/PTY use), avoiding partial intermediate directories.
func (t *BashTool) SetCommandRegistry(registry coretool.CommandExecutor) {
	t.bridgeMu.Lock()
	t.registry = registry
	b := t.bridge
	closed := t.bridgeClosed
	t.bridgeMu.Unlock()
	if b != nil {
		b.SetRegistry(registry)
		if !closed && b.BinDir() != "" {
			_, _ = t.ensureBridge()
		}
		return
	}
	if registry != nil && !closed {
		_, _ = t.startBridge()
	}
}

func (t *BashTool) startBridge() (*CommandBridge, error) {
	t.bridgeMu.Lock()
	defer t.bridgeMu.Unlock()
	if t.bridgeClosed || t.registry == nil {
		return nil, nil
	}
	if t.bridge != nil {
		return t.bridge, nil
	}
	b, err := newCommandBridge(t.workDir, t.registry, t.isCommandAllowed)
	if err != nil {
		return nil, err
	}
	t.bridge = b
	return b, nil
}

func (t *BashTool) ensureBridge() (*CommandBridge, error) {
	b, err := t.startBridge()
	if err != nil || b == nil {
		return b, err
	}
	if _, err := b.Sync(t.commandNames()); err != nil {
		return b, err
	}
	return b, nil
}

// Bridge returns the persistent command bridge, if initialized.
func (t *BashTool) Bridge() *CommandBridge {
	t.bridgeMu.Lock()
	defer t.bridgeMu.Unlock()
	return t.bridge
}

func (t *BashTool) bridgeHostEnv() []string {
	env := t.runEnv(nil)
	if b, _ := t.ensureBridge(); b != nil {
		env = b.Env(env, "")
	}
	if shell := t.Shell(); shell.POSIX {
		env = preparePOSIXShellEnv(shell, env)
	}
	return env
}

func (t *BashTool) WithForegroundTimeoutCeiling(max time.Duration) *BashTool {
	t.maxTimeout = max
	return t
}

func (t *BashTool) Name() string { return "bash" }
func (t *BashTool) Close() {
	t.closeOnce.Do(func() {
		t.processMu.Lock()
		t.processClosed = true
		t.processMu.Unlock()
		t.tasks.Shutdown()
		t.processWG.Wait()
		t.bridgeMu.Lock()
		t.bridgeClosed = true
		b := t.bridge
		t.bridge = nil
		t.bridgeMu.Unlock()
		if b != nil {
			b.Close()
		}
	})
}

// HideCommands removes control-only commands from Bash discovery and bridge execution.
// Profiles configure this before publishing the Bash tool.
func (t *BashTool) HideCommands(names ...string) {
	t.bridgeMu.Lock()
	if t.hiddenCommands == nil {
		t.hiddenCommands = make(map[string]struct{}, len(names))
	}
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			t.hiddenCommands[name] = struct{}{}
		}
	}
	needSync := !t.bridgeClosed && t.bridge != nil && t.bridge.BinDir() != ""
	t.bridgeMu.Unlock()
	if needSync {
		_, _ = t.ensureBridge()
	}
}

func (t *BashTool) isCommandAllowed(name string) bool {
	if isReservedShellName(name) {
		return false
	}
	t.bridgeMu.Lock()
	_, hidden := t.hiddenCommands[name]
	t.bridgeMu.Unlock()
	return !hidden
}

func (t *BashTool) commandNames() []string {
	t.bridgeMu.Lock()
	reg := t.registry
	var hidden map[string]struct{}
	if len(t.hiddenCommands) > 0 {
		hidden = make(map[string]struct{}, len(t.hiddenCommands))
		for k := range t.hiddenCommands {
			hidden[k] = struct{}{}
		}
	}
	t.bridgeMu.Unlock()
	if reg == nil {
		return nil
	}
	names := reg.Names()
	visible := make([]string, 0, len(names))
	for _, name := range names {
		if isReservedShellName(name) {
			continue
		}
		if _, isHidden := hidden[name]; !isHidden {
			visible = append(visible, name)
		}
	}
	return visible
}

func (t *BashTool) WithEgressProxy(proxy string) *BashTool {
	t.egressProxy = proxy
	return t
}

func (t *BashTool) WithEgressProxyCA(caPath string) *BashTool {
	t.egressProxyCA = caPath
	return t
}

func (t *BashTool) WithEgressResolver(fn func(context.Context) (string, string, func())) *BashTool {
	t.egressResolver = fn
	return t
}

func (t *BashTool) Description() string {
	shellName := t.Shell().Kind
	if shellName == "" {
		shellName = "sh"
	}
	desc := fmt.Sprintf("Execute a command in the host's native %s shell and return its output.", shellName)
	if names := t.commandNames(); len(names) > 0 {
		desc += " Built-in commands (" + strings.Join(names, ", ") + ") are directly available on PATH and work in native pipelines, redirections, scripts, and subprocesses."
	}
	return desc
}

type BashArgs struct {
	Command string `json:"command" jsonschema:"description=The command to execute in the host native shell. Built-in commands (scan, gogo, tmux, etc.) are available directly on PATH and compose with pipes, redirects, and scripts."`
	Wait    int    `json:"wait,omitempty" jsonschema:"minimum=0,description=Foreground wait in seconds. 0 waits until completion unless interrupted by Inbox. A positive value moves a still-running command to background after that many seconds without canceling it. Interruption also releases the wait; the same tmux session continues."`
	Timeout int    `json:"timeout,omitempty" jsonschema:"minimum=0,description=Maximum total command runtime in seconds. 0 means unlimited when explicitly provided. Omit to use the default (600s). The timeout continues to apply after a command moves to background."`

	timeoutSet bool
}

// UnmarshalJSON preserves the distinction between an omitted timeout (use the
// tool default) and an explicit timeout of zero (no command deadline).
func (a *BashArgs) UnmarshalJSON(data []byte) error {
	var raw struct {
		Command string `json:"command"`
		Wait    int    `json:"wait"`
		Timeout *int   `json:"timeout"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	a.Command = raw.Command
	a.Wait = raw.Wait
	a.Timeout = 0
	a.timeoutSet = raw.Timeout != nil
	if raw.Timeout != nil {
		a.Timeout = *raw.Timeout
	}
	return nil
}

func (a BashArgs) TimeoutSpecified() bool {
	return a.timeoutSet || a.Timeout != 0
}

func (a BashArgs) Validate() error {
	if a.Wait < 0 {
		return fmt.Errorf("wait must be greater than or equal to 0")
	}
	if a.Timeout < 0 {
		return fmt.Errorf("timeout must be greater than or equal to 0")
	}
	return nil
}

func (t *BashTool) Definition() *aop.ToolDefinition {
	return coretool.Def("bash", t.Description(), BashArgs{})
}

func (t *BashTool) Execute(ctx context.Context, arguments string) (*aop.ToolResult, error) {
	args, err := coretool.ParseArgs[BashArgs](arguments)
	if err != nil {
		return nil, err
	}
	if err := args.Validate(); err != nil {
		return nil, err
	}

	command := args.Command
	if strings.TrimSpace(command) == "" {
		return nil, fmt.Errorf("empty command")
	}
	if isOnlyCommentsOrBlank(command) {
		return coretool.TextResult("ok"), nil
	}
	if progress := operation.InvocationFromContext(ctx).Progress; progress != nil {
		options := Options{WorkDir: operation.WorkDirFromContext(ctx, ""), OnOutput: progress}
		if args.TimeoutSpecified() {
			options.Timeout = time.Duration(args.Timeout) * time.Second
			options.TimeoutSet = true
		}
		return t.RunForegroundTool(ctx, command, options)
	}

	options := Options{WorkDir: operation.WorkDirFromContext(ctx, ""), keepStdin: args.Wait > 0}
	if args.TimeoutSpecified() {
		options.Timeout = time.Duration(args.Timeout) * time.Second
		options.TimeoutSet = true
	}
	execution, err := t.Start(ctx, command, options)
	if err != nil {
		return nil, err
	}
	return t.waitOrBackground(execution, ctx, inbox.FromContext(ctx), time.Duration(args.Wait)*time.Second), nil
}

// RunForeground executes command through the same tmux/registered-command
// router used by the bash agent tool, streams raw output, and waits for the
// final session state. Non-zero exits are represented by Info.ExitStatus() rather
// than returned as transport errors.
func (t *BashTool) RunForeground(ctx context.Context, command string, options Options) (*coretool.Execution, error) {
	if strings.TrimSpace(command) == "" {
		return nil, fmt.Errorf("empty command")
	}
	if options.WorkDir == "" {
		options.WorkDir = operation.WorkDirFromContext(ctx, "")
	}
	if isOnlyCommentsOrBlank(command) {
		if options.OnOutput != nil {
			options.OnOutput([]byte("ok"))
		}
		return &coretool.Execution{Command: command}, nil
	}

	execution, err := t.Start(ctx, command, options)
	if err != nil {
		return nil, err
	}

	offset := int64(0)
	flush := func() error {
		for {
			data, next, readErr := t.tasks.ReadBytesFrom(execution.ID, offset, 0)
			if readErr != nil {
				return readErr
			}
			offset = next
			if len(data) > 0 && options.OnOutput != nil {
				options.OnOutput(data)
			}
			if len(data) == 0 {
				return nil
			}
		}
	}

	ticker := time.NewTicker(streamInterval)
	defer ticker.Stop()
	done := t.tasks.Done(execution.ID)
	for {
		select {
		case <-done:
			if err := flush(); err != nil {
				return nil, err
			}
			if err := execution.WaitProcessCompletion(context.WithoutCancel(ctx)); err != nil {
				return nil, err
			}
			return execution, nil
		case <-ctx.Done():
			_ = execution.Kill()
			<-done
			if err := flush(); err != nil {
				return nil, err
			}
			if err := execution.WaitProcessCompletion(context.WithoutCancel(ctx)); err != nil {
				return nil, err
			}
			return execution, nil
		case <-ticker.C:
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
}

// RunForegroundTool executes a command in the foreground and returns the
// collected ToolResult (bounded text and media), streaming raw
// output through options.OnOutput. Transports that must remain foreground
// (AOP tool.call) use this instead of Execute.
func (t *BashTool) RunForegroundTool(ctx context.Context, command string, options Options) (*aop.ToolResult, error) {
	if t.maxTimeout > 0 && options.Timeout > t.maxTimeout {
		return nil, fmt.Errorf("foreground bash timeout %s exceeds runner ceiling %s", options.Timeout, t.maxTimeout)
	}
	execution, err := t.RunForeground(ctx, command, options)
	if err != nil {
		return nil, err
	}
	result := t.collectResult(execution)
	return result, nil
}

// QuoteCommandLine formats a command and arguments for the active native shell.
func (t *BashTool) QuoteCommandLine(name string, args []string) string {
	return quoteShellCommandLine(t.Shell(), name, args)
}

// start creates one tmux-managed session for a command:
//  1. Interactive single external command (`tmux new-session bash`) -> real PTY with bridge env.
//  2. Everything else -> real native OS shell with bridge links on PATH.
func (t *BashTool) start(ctx context.Context, command string, options Options) (*coretool.Execution, error) {
	if strings.TrimSpace(command) == "" {
		return nil, fmt.Errorf("empty command")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := options.Timeout
	if timeout < 0 {
		return nil, fmt.Errorf("timeout must be greater than or equal to 0")
	}
	if timeout == 0 && !options.TimeoutSet {
		timeout = time.Duration(t.timeout) * time.Second
	}
	if timeout == 0 {
		timeout = unlimitedTimeout
	}
	workDir := options.WorkDir
	if workDir == "" {
		workDir = t.workDir
	}

	bridge, bridgeErr := t.ensureBridge()
	if bridgeErr != nil {
		return nil, bridgeErr
	}
	env := mergeEnv(os.Environ(), t.runEnv(options.Env))
	shell := t.Shell()

	if options.interactive && len(options.argv) > 0 && !t.isBridgeCommandForShell(options.argv[0], shell) && !isShellBuiltin(shell, options.argv[0]) {
		ttyEnv := env
		if shell.POSIX {
			ttyEnv = withLogicalPWD(ttyEnv, workDir)
		}
		binary := options.argv[0]
		if shell.POSIX && shell.Binary != "" && (strings.EqualFold(binary, shell.Kind) || strings.EqualFold(binary, shell.Kind+".exe")) {
			binary = shell.Binary
		}
		execution := coretool.NewExecution(t.tasks, command, options.argv[1:], workDir, ttyEnv)
		execution.Route = options.route
		attachment := proc.AttachFunc(func(runCtx context.Context) (*proc.Attached, error) {
			ctxID := bindBridgeEnv(runCtx, bridge, execution)
			if shell.POSIX {
				execution.Env = preparePOSIXShellEnv(shell, execution.Env)
			}
			resolvedBinary := resolveBinaryInEnv(binary, execution.Env, bridge.BinDir())
			attached, err := proc.TTY(proc.ProcOptions{
				Binary: resolvedBinary, Args: options.argv[1:], Dir: workDir, Env: execution.Env, EnvMode: proc.EnvReplace,
			}).Start(runCtx)
			if err != nil {
				bridge.DrainContext(ctxID, nil)
				return nil, err
			}
			origWait := attached.Wait
			attached.Wait = func() proc.Result {
				res := origWait()
				bridge.DrainContext(ctxID, func() {
					if attached.Signal != nil {
						_ = attached.Signal(proc.SigKill)
					}
				})
				return res
			}
			return attached, nil
		})
		info, err := t.tasks.Start(ctx, procSpec(options.Name, command, timeout), attachment)
		if err != nil {
			return nil, err
		}
		execution.BindID(info.ID)
		return execution, nil
	}

	execution := coretool.NewExecution(t.tasks, command, nil, workDir, env)
	execution.Route = options.route
	sessionSpec := procSpec(options.Name, command, timeout)
	if !options.interactive {
		if kind := t.classifyTmuxControl(command, shell); kind != "" {
			sessionSpec.Kind = kind
		}
	}
	sessionSpec.OutputFile = filepath.Join(workDir, ".cyber", "output", strings.ReplaceAll(aop.EnvelopeID(), ":", "-")+".log")
	sessionSpec.OutputFileAfterBytes = truncate.DefaultMaxBytes
	sessionSpec.OutputFileAfterLines = truncate.DefaultMaxLines

	attachment := t.nativeShellAttachment(ctx, command, execution, options, bridge)
	info, err := t.tasks.Start(ctx, sessionSpec, attachment)
	if err != nil {
		return nil, err
	}
	execution.BindID(info.ID)
	return execution, nil
}

func bindBridgeEnv(ctx context.Context, bridge *CommandBridge, execution *coretool.Execution) string {
	if bridge == nil || execution == nil {
		return ""
	}
	ctxID := bridge.RegisterContext(ctx, execution)
	execution.Env = bridge.Env(execution.Env, ctxID)
	return ctxID
}

// resolveBinaryInEnv resolves a bare executable name against env's PATH (ignoring
// the bridge shim directory) so proc.TTY honors session PATH additions such as
// Git\usr\bin\sh.exe on Windows instead of relying on the host process's PATH.
func resolveBinaryInEnv(binary string, env []string, skipDir string) string {
	if binary == "" || strings.ContainsAny(binary, `/\`) {
		return binary
	}
	pathVal := lookupEnvValue(env, "PATH")
	if pathVal == "" {
		return binary
	}
	exts := []string{""}
	if runtime.GOOS == "windows" {
		exts = windowsResolveExts(binary, lookupEnvValue(env, "PATHEXT"))
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		if skipDir != "" && (sameFilePath(dir, skipDir) || cleanDirEqual(dir, skipDir)) {
			continue
		}
		for _, ext := range exts {
			candidate := filepath.Join(dir, binary+ext)
			info, err := os.Stat(candidate)
			if err != nil || info.IsDir() {
				continue
			}
			if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
				continue
			}
			return candidate
		}
	}
	return binary
}

func windowsResolveExts(binary, pathext string) []string {
	var pathExts []string
	for _, ext := range strings.Split(pathext, ";") {
		ext = strings.TrimSpace(ext)
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		pathExts = append(pathExts, ext)
	}
	if len(pathExts) == 0 {
		pathExts = []string{".COM", ".EXE", ".BAT", ".CMD"}
	}
	if binExt := filepath.Ext(binary); binExt != "" {
		for _, ext := range pathExts {
			if strings.EqualFold(binExt, ext) {
				return []string{""}
			}
		}
		// Dotted binary names such as "python3.11" have a non-PATHEXT extension:
		// try the literal name first, then append PATHEXT entries.
		return append([]string{""}, pathExts...)
	}
	return pathExts
}

func cleanDirEqual(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// procSpec is the registry-level half of a bash invocation: identity and
// deadline. What the unit actually is -- a terminal, a pipe, a function -- is
// the attachment's business.
func procSpec(name, command string, timeout time.Duration) proc.Spec {
	return proc.Spec{Name: name, Command: command, Timeout: timeout, StripANSI: true}
}

func isWindowsCommandMatch(shell ShellInfo) bool {
	return runtime.GOOS == "windows" || shell.Kind == "cmd" || shell.Kind == "pwsh" || shell.Kind == "powershell"
}

func stripWindowsExeSuffix(name string) string {
	if len(name) > 4 && strings.EqualFold(name[len(name)-4:], ".exe") {
		return name[:len(name)-4]
	}
	return name
}

func (t *BashTool) isBridgeCommand(name string) bool {
	return t.isBridgeCommandForShell(name, t.Shell())
}

func (t *BashTool) isBridgeCommandForShell(name string, shell ShellInfo) bool {
	if name == "" || strings.ContainsAny(name, `/\`) {
		return false
	}
	winMatch := isWindowsCommandMatch(shell)
	lookup := name
	if winMatch {
		lookup = stripWindowsExeSuffix(lookup)
	}
	if lookup == "" || isReservedShellName(lookup) {
		return false
	}
	t.bridgeMu.Lock()
	reg := t.registry
	var hidden map[string]struct{}
	if len(t.hiddenCommands) > 0 {
		hidden = make(map[string]struct{}, len(t.hiddenCommands))
		for k := range t.hiddenCommands {
			hidden[k] = struct{}{}
		}
	}
	t.bridgeMu.Unlock()
	if reg == nil {
		return false
	}
	if !winMatch {
		if _, isHidden := hidden[lookup]; isHidden {
			return false
		}
		return reg.Has(lookup)
	}
	for _, registered := range reg.Names() {
		if !strings.EqualFold(registered, lookup) {
			continue
		}
		if _, isHidden := hidden[registered]; isHidden {
			return false
		}
		return !isReservedShellName(registered)
	}
	return false
}

func (t *BashTool) classifyTmuxControl(command string, shell ShellInfo) string {
	if !t.isBridgeCommandForShell("tmux", shell) {
		return ""
	}
	argv, ok := extractSimpleCommand(command, shell, true)
	if !ok || len(argv) == 0 {
		return ""
	}
	cmdName := argv[0]
	if isWindowsCommandMatch(shell) {
		if !strings.EqualFold(stripWindowsExeSuffix(cmdName), "tmux") {
			return ""
		}
	} else if cmdName != "tmux" {
		return ""
	}
	if len(argv) >= 2 && (argv[1] == "capture-pane" || argv[1] == "peek") && slices.Contains(argv[2:], "--full") {
		return tmuxFullCaptureKind
	}
	return tmuxControlKind
}

// Session kinds tagged synchronously at start time for pure top-level tmux
// control invocations so compound scripts never inherit control-command policy.
const (
	tmuxControlKind     = "tmux-control"
	tmuxFullCaptureKind = "tmux-capture-full"
)

func isTmuxControlKind(kind string) bool {
	return kind == tmuxControlKind || kind == tmuxFullCaptureKind
}

func joinedWriter(session, extra io.Writer) io.Writer {
	if extra == nil || extra == session {
		return session
	}
	return io.MultiWriter(session, extra)
}

func (t *BashTool) waitOrBackground(execution *coretool.Execution, ctx context.Context, targetInbox inbox.Inbox, wait time.Duration) *aop.ToolResult {
	done := t.tasks.Done(execution.ID)
	var interrupt <-chan struct{}
	if targetInbox != nil {
		if info, ok := t.tasks.Get(execution.ID); !ok || !isTmuxControlKind(info.Kind) {
			interrupt = targetInbox.InterruptSignal()
		}
	}
	var waitTimer *time.Timer
	var waitDone <-chan time.Time
	if wait > 0 {
		waitTimer = time.NewTimer(wait)
		waitDone = waitTimer.C
		defer waitTimer.Stop()
	}
	select {
	case <-done:
		return t.collectResult(execution)
	case <-waitDone:
		return t.background(execution, targetInbox, fmt.Sprintf("after waiting %s", wait))
	case <-interrupt:
		if ctx.Err() != nil {
			_ = execution.Kill()
			<-done
			return t.collectResult(execution)
		}
		return t.background(execution, targetInbox, "because an interrupting Inbox message arrived")
	case <-ctx.Done():
		_ = execution.Kill()
		<-done
		return t.collectResult(execution)
	}
}

func (t *BashTool) background(execution *coretool.Execution, targetInbox inbox.Inbox, reason string) *aop.ToolResult {
	info, ok := t.tasks.Get(execution.ID)
	if !ok || info.State != proc.StateRunning {
		return t.collectResult(execution)
	}
	if !execution.DetachParent() {
		// The owner already canceled; do not claim a canceled process survives.
		<-t.tasks.Done(execution.ID)
		return t.collectResult(execution)
	}
	t.startMonitor(info, execution.Dir, targetInbox)
	return coretool.TextResult(fmt.Sprintf(
		"Command moved to background %s. It is still managed by tmux.\nsession id=%s name=%s\nUse `tmux capture-pane -t %s` to inspect output or `tmux kill-session -t %s` to stop. Completion is delivered to the calling Inbox when present.",
		reason, info.ID, info.Name, info.ID, info.ID) + t.outputFileHint(info.ID, execution.Dir))
}

func (t *BashTool) collectResult(execution *coretool.Execution) *aop.ToolResult {
	// A completed native session still has completion hooks and process control
	// to drain. Returning earlier cancels the tool's scope while observers are
	// recording the successful process, spuriously turning it into cancellation.
	if info, ok := t.tasks.Get(execution.ID); ok && info.State != proc.StateRunning {
		_ = execution.WaitProcessCompletion(context.Background())
	}
	info, _ := t.tasks.Get(execution.ID)
	fullCapture := info.Kind == tmuxFullCaptureKind
	data, total, _ := t.tasks.SnapshotBytes(execution.ID, 0)
	raw := strings.TrimRight(string(data), "\r\n")
	truncateOptions := truncate.Options{}
	if fullCapture {
		const markerHeadroom = 8 * 1024
		if data, _, err := t.tasks.SnapshotBytes(execution.ID, 512*1024+markerHeadroom); err == nil {
			raw = string(data)
		}
		truncateOptions = truncate.Options{MaxLines: 1 << 30, MaxBytes: 512*1024 + markerHeadroom}
	}
	r := truncate.Tail(output.StripANSI(raw), truncateOptions)
	text := r.Content
	if r.Truncated || total > int64(len(data)) {
		startLine := r.TotalLines - r.OutputLines + 1
		text += fmt.Sprintf(
			"\n\n[truncated: showing lines %d-%d of %d (%s of %s). Use tmux read to access earlier output.]",
			startLine, r.TotalLines, r.TotalLines, truncate.FormatSize(r.OutputBytes), truncate.FormatSize(r.TotalBytes))
	}
	text += t.outputFileHint(execution.ID, execution.Dir)
	if info.Reason != "" {
		text += fmt.Sprintf("\n[command stopped: %s]", info.Reason)
	}
	if info.ExitStatus() != 0 && info.State != proc.StateRunning {
		text += fmt.Sprintf("\n[exit code: %d]", info.ExitStatus())
	}
	result := coretool.TextResult(text)
	result.IsError = info.Reason != "" || (info.ExitStatus() != 0 && info.State != proc.StateRunning)
	return result
}

func (t *BashTool) runEnv(overrides map[string]string) []string {
	values := make(map[string]string)
	for key, value := range t.baseEnv {
		values[key] = value
	}
	for _, item := range coretool.EgressEnvironment(t.egressProxy, t.egressProxyCA) {
		if key, value, ok := strings.Cut(item, "="); ok {
			values[key] = value
		}
	}
	for key, value := range overrides {
		values[key] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+values[key])
	}
	return out
}

func (t *BashTool) outputFileHint(id, workDir string) string {
	if path, err := t.tasks.OutputFile(id); path != "" {
		if relative, relErr := filepath.Rel(workDir, path); relErr == nil {
			path = relative
		}
		return fmt.Sprintf("\n\n[Full command output saved to %s. Read this file with offset/limit.]", path)
	} else if err != nil {
		return fmt.Sprintf("\n\n[Could not save full command output: %v. Earlier output is available only while retained by tmux.]", err)
	}
	return ""
}

func (t *BashTool) startMonitor(info proc.Info, workDir string, targetInbox inbox.Inbox) {
	if targetInbox == nil {
		return
	}
	if _, loaded := t.monitored.LoadOrStore(info.ID, struct{}{}); loaded {
		return
	}
	producer := targetInbox.RegisterProducer("bash:" + info.ID)
	t.tasks.Monitor(info.ID, monitorInterval, func(output string) {
		output = truncate.Tail(strings.ToValidUTF8(output, "�"), truncate.Options{}).Content
		msg := inbox.NewMessage(inbox.OriginSession, "user",
			fmt.Sprintf("<session_output id=%q name=%q>\n%s\n</session_output>", info.ID, info.Name, output))
		msg.Priority = inbox.PriorityLow
		// Incremental output is best-effort. Completion below is high priority
		// and retried so a full inbox cannot make a background task disappear.
		_ = targetInbox.Push(msg)
	})
	go func() {
		if producer != nil {
			defer producer.Done()
		}
		<-t.tasks.Done(info.ID)
		final, ok := t.tasks.Get(info.ID)
		if !ok {
			return
		}
		tail := truncate.Tail(strings.ToValidUTF8(t.tasks.PeekOrEmpty(info.ID, 20), "�"), truncate.Options{MaxLines: 20}).Content
		msg := inbox.NewMessage(inbox.OriginSession, "user", FormatCompletion(final, tail)+t.outputFileHint(final.ID, workDir))
		msg.Priority = inbox.PriorityHigh
		pushCompletion(targetInbox, msg)
	}()
}

func pushCompletion(targetInbox inbox.Inbox, msg inbox.Message) {
	for {
		err := targetInbox.Push(msg)
		switch {
		case err == nil, errors.Is(err, inbox.ErrInboxClosed):
			return
		case !errors.Is(err, inbox.ErrInboxFull):
			return
		}
		if targetInbox.Closed() {
			return
		}
		time.Sleep(completionRetryInterval)
	}
}

func isOnlyCommentsOrBlank(cmdLine string) bool {
	for _, line := range strings.Split(cmdLine, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			return false
		}
	}
	return true
}

// WithEnvironment sets the composition's child-process environment. Call only
// during construction; per-invocation overrides remain owned by the caller.
func (t *BashTool) WithEnvironment(values map[string]string) *BashTool {
	t.baseEnv = make(map[string]string, len(values))
	for key, value := range values {
		t.baseEnv[key] = value
	}
	return t
}
