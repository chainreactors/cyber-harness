package gogo

import (
	"bytes"
	"context"
	"fmt"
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
  --af           Auto-generate a hidden compressed .dat output file in --path (defaults to the execution directory; prefer -f <file> -O jl -C for readable output)
  --path <dir>   Output directory for auto-generated files (--af / --hf); defaults to the execution directory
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
	args := normalizeArgs(execution.Args, c.ExecutionDir(execution.Dir))
	egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
	args = c.injectProxyURL(args, egress.ProxyURL)

	if toolargs.BoolFlagEnabled(args, "--debug") {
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
	if toolargs.HasFlag(args, "--proxy") {
		return args
	}
	return append(args, "--proxy", proxy)
}

// normalizeArgs resolves native file arguments against the task directory and
// pins auto-generated output files to workDir when --path is omitted.
func normalizeArgs(args []string, workDir string) []string {
	args = toolargs.ResolveRelativePaths(args, gogoFileFlags, workDir)
	return ensureAutoFilePath(args, workDir)
}

var gogoFileFlags = map[string]bool{
	"-f": true, "--file": true,
	"--path": true,
	"-l":     true, "-L": true, "--list": true,
	"-j": true, "--json": true,
	"-F": true, "--format": true,
	"--exclude-file": true,
	"--port-config":  true,
	"--ef":           true, "--ff": true,
}
