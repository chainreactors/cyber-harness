package gogo

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
	gogocore "github.com/chainreactors/gogo/v2/core"
	"github.com/chainreactors/sdk/gogo"
	"github.com/chainreactors/utils/parsers"
)

type Command struct {
	toolargs.Base
	engine *gogo.Engine
}

func New(engine *gogo.Engine) *Command {
	c := &Command{engine: engine}
	c.InitLogger(nil)
	return c
}

func (c *Command) WithLogger(logger telemetry.Logger) *Command {
	c.InitLogger(logger)
	return c
}

func (c *Command) WithProxy(proxy string) *Command {
	c.Proxy = proxy
	return c
}

func (c *Command) WithEvents(events aop.EventPublisher) *Command {
	c.Events = events
	return c
}

func (c *Command) Name() string { return "gogo" }

func (c *Command) Usage() string {
	var options gogocore.Runner
	return toolargs.GoFlagsHelp(c.Name(), &options)
}

func (c *Command) QuickReference() string {
	return `### gogo — host, port, service, and banner discovery
  -i <ip/cidr>   Target (IP, CIDR, or comma-separated). NOT ip:port — use -i IP -p PORT.
  -p <ports>     Runtime port preset/tag/alias, range, or explicit ports (currently observed: top1, top2, top3, all, -; use -P port to list presets)
  -l <file>      Target file (one IP/CIDR per line)
  -t, --thread <n> Concurrent worker count
  -o <format>    Command-line output format (JSON Lines: jl)
  -f <file>      Output filename
  -O <format>    File output format (JSON Lines: jl)
  -C             Disable compressed file output; use for readable JSON Lines
  --path <dir>   Directory for auto-named result files (--af, --hf, smart modes, workflows); defaults to the execution directory
  -j <json-file> Previous-results JSON input file (value required; not output)
  -P port        Print the current runtime port presets
  NOTE: Do not infer top100/top1000/top2k/top12k/full as port presets from another release; use -P port for the current runtime list.
  NOTE: "total ports: 1" means the normalized plan has one port; it does not mean a complete port scan.
  See cyber://skills/cyber/okf/easm/gogo.md for the full command contract.
  -e             Enable exploit/neutron scan
  -v             Enable active fingerprint scan
  Examples:
    gogo -i 10.0.0.1 -p top2
    gogo -i 10.0.0.0/24 -p 80,443,8080
    gogo -l targets.txt -p top2 -ev
    gogo -i 10.0.0.1 -p top2 -o jl
    gogo -i 10.0.0.1 -p top2 -f results.jsonl -O jl -C`
}

func (c *Command) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("gogo", &err)
	args := expandGogoStdinFlags(execution.Args)
	args = toolargs.RewriteFlagValue(args, gogoFormatFlags, gogoValueFlags, "stdin", "-")
	workDir := c.ExecutionDir(ctx, execution.Dir)
	args = normalizeArgs(args, workDir)
	if !toolargs.HasHelpFlag(args, gogoValueFlags) {
		mat, matErr := toolargs.MaterializeStreamFlags(ctx, args, gogoStreamFlags, gogoValueFlags, execution.Stdin)
		if matErr != nil {
			return nil, fmt.Errorf("gogo: %w", matErr)
		}
		defer mat.Cleanup()
		args = mat.Args
		if err := toolargs.ValidateFileFlags(ctx, args, gogoNonStreamFileFlags, gogoValueFlags); err != nil {
			return nil, fmt.Errorf("gogo: %w", err)
		}
		var payloadErr error
		args, payloadErr = resolveAndValidateGogoPayloadFlags(ctx, args, workDir)
		if payloadErr != nil {
			return nil, fmt.Errorf("gogo: %w", payloadErr)
		}
		if mat.AllTargetsEmpty() && !hasExplicitGogoInput(args) {
			return nil, nil
		}
	}
	egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
	args = c.injectProxyURL(args, egress.ProxyURL)

	if toolargs.BoolFlagEnabledWith(args, map[string]bool{"--debug": true}, gogoValueFlags) {
		restoreDebug := telemetry.ActivateDebug(c.Logger)
		defer restoreDebug()
		c.Logger.Debugf("gogo debug enabled")
	}

	var buf syncBuffer
	opts := gogocore.RunOptions{
		Output: &buf,
		BeforeInit: func() error {
			if c.engine != nil {
				c.engine.InstallResourceProvider()
			}
			return nil
		},
		AfterInit: func() error {
			if c.engine == nil {
				return nil
			}
			return c.engine.Init()
		},
		OnResult: func(r *parsers.GOGOResult) {
			c.EmitArtifactCtx(ctx, "gogo", toolpb.ArtifactKindService, r.GetTarget(), r)
		},
	}
	if err := gogocore.RunWithArgs(ctx, args, opts); err != nil {
		fmt.Fprint(execution.Stdout, buf.String())
		return nil, err
	}
	fmt.Fprint(execution.Stdout, buf.String())
	return nil, nil
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (c *Command) injectProxyURL(args []string, proxy string) []string {
	if proxy == "" {
		return args
	}
	if toolargs.HasAnyFlag(args, map[string]bool{"--proxy": true}, gogoValueFlags) {
		return args
	}
	return toolargs.InsertBeforeDoubleDash(args, "--proxy", proxy)
}

// normalizeArgs resolves native file arguments against the task directory and
// defaults --path, the directory of gogo's auto-named result files, to it.
func normalizeArgs(args []string, workDir string) []string {
	args = toolargs.ResolveRelativePaths(args, gogoFileFlags, gogoValueFlags, workDir)
	args = toolargs.ResolveRelativeExistingPaths(args, gogoExistingFileFlags, gogoValueFlags, workDir)
	if workDir == "" || toolargs.HasAnyFlag(args, gogoPathFlags, gogoValueFlags) {
		return args
	}
	return toolargs.InsertBeforeDoubleDash(args, "--path", workDir)
}

func expandGogoStdinFlags(args []string) []string {
	return toolargs.ExpandGoFlagsShortArgs(args, gogoBoolShortFlags, gogoValueFlags, gogoStdinExpand)
}

func resolveAndValidateGogoPayloadFlags(ctx context.Context, args []string, workDir string) ([]string, error) {
	out := append([]string(nil), args...)
	for i := 0; i < len(out); i++ {
		arg := out[i]
		if arg == "--" {
			return out, nil
		}
		var val string
		var inlineEq, matched bool
		if key, v, ok := strings.Cut(arg, "="); ok {
			if key == "--payload" {
				val, inlineEq, matched = v, true, true
			}
		} else if arg == "--payload" && i+1 < len(out) {
			i++
			val, matched = out[i], true
		} else if gogoValueFlags[arg] && i+1 < len(out) {
			i++
		}
		if !matched {
			continue
		}
		if name, pathPart, ok := strings.Cut(val, "="); ok {
			if err := toolargs.ValidateDevicePath(ctx, toolargs.ResolvePath(pathPart, workDir)); err != nil {
				return nil, err
			}
			resolved := toolargs.ResolveExistingPath(pathPart, workDir)
			if resolved != pathPart {
				rewritten := name + "=" + resolved
				if inlineEq {
					out[i] = "--payload=" + rewritten
				} else {
					out[i] = rewritten
				}
			}
		}
	}
	return out, nil
}

func hasExplicitGogoInput(args []string) bool {
	return toolargs.HasAnyFlag(args, gogoExplicitInputFlags, gogoValueFlags)
}

var (
	gogoBoolShortFlags = toolargs.GoFlagsBoolShortFlags(&gogocore.Runner{})
	gogoValueFlags     = toolargs.GoFlagsValueFlags(&gogocore.Runner{})
)

var gogoStdinExpand = map[rune][]string{
	'L': {"-l", "-"},
	'J': {"-j", "-"},
	'W': {"-w", "-"},
}

var gogoFormatFlags = map[string]bool{
	"-F": true, "--format": true,
}

var gogoExplicitInputFlags = map[string]bool{
	"-i": true, "--ip": true,
	"-l": true, "--list": true,
	"-j": true, "--json": true,
	"-F": true, "--format": true,
	"-P": true, "--print": true,
	"-w": true, "--workflow": true,
	"--version": true,
}

var gogoStreamFlags = map[string]toolargs.StreamFlagSpec{
	"-l":             {Mode: toolargs.StreamFlagLines, Target: true},
	"--list":         {Mode: toolargs.StreamFlagLines, Target: true},
	"-j":             {Mode: toolargs.StreamFlagBytes, Target: true},
	"--json":         {Mode: toolargs.StreamFlagBytes, Target: true},
	"-w":             {Mode: toolargs.StreamFlagBytes, Target: true},
	"--workflow":     {Mode: toolargs.StreamFlagBytes, Target: true},
	"-F":             {Mode: toolargs.StreamFlagBytes, Target: true},
	"--format":       {Mode: toolargs.StreamFlagBytes, Target: true},
	"--exclude-file": {Mode: toolargs.StreamFlagLines},
	"--port-config":  {Mode: toolargs.StreamFlagBytes},
	"--ef":           {Mode: toolargs.StreamFlagBytes},
	"--ff":           {Mode: toolargs.StreamFlagBytes},
}

var gogoNonStreamFileFlags = map[string]bool{
	"-f": true, "--file": true,
	"--path": true,
}

var gogoFileFlags = map[string]bool{
	"-f": true, "--file": true,
	"--path": true,
	"-l":     true, "--list": true,
	"-j": true, "--json": true,
	"-F": true, "--format": true,
	"--exclude-file": true,
	"--port-config":  true,
	"--ff":           true,
}

var gogoPathFlags = map[string]bool{"--path": true}

var gogoExistingFileFlags = map[string]bool{
	"-w": true, "--workflow": true,
	"--ef": true,
}
