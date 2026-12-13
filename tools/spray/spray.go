package spray

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	scanengine "github.com/chainreactors/cyber/tools/scan/engine"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/chainreactors/sdk/spray"
	spraycore "github.com/chainreactors/spray/core"
	"github.com/chainreactors/utils/parsers"
)

type Command struct {
	toolargs.Base
	engine *spray.Engine
}

func New(engine *spray.Engine) *Command {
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

func (c *Command) Name() string { return "spray" }

func (c *Command) Usage() string {
	return sprayHelp()
}

func (c *Command) QuickReference() string {
	return `### spray — web probing, fingerprints, common files, and crawl
  -u <url>       Target URL (required unless -l is used)
  -l <file>      URL list file
  --finger       Enable active fingerprint detection
  --crawl        Enable web crawling
  --active       Enable active finger path probing
  -d <file>      Dictionary file for path discovery
  -j             JSON output
  Examples:
    spray -u http://target.example
    spray -u http://target.example --finger
    spray -l urls.txt --finger --crawl`
}

func (c *Command) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("spray", &err)
	args := execution.Args
	debug := toolargs.BoolFlagEnabled(args, "--debug")
	if debug {
		restoreDebug := telemetry.ActivateDebug(c.Logger)
		defer restoreDebug()
		c.Logger.Debugf("spray debug enabled")
	}
	for _, arg := range execution.Args {
		if arg == "-h" || arg == "--help" {
			fmt.Fprint(execution.Stdout, c.Usage())
			return nil, nil
		}
	}
	release, err := scanengine.AcquireSpray(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	args = toolargs.ResolveRelativePaths(args, sprayFileFlags, c.ExecutionDir(execution.Dir))
	args, stdinURLs, err := consumeStdinListFlag(args, execution.Stdin)
	if err != nil {
		return nil, fmt.Errorf("spray: %w", err)
	}
	var buf bytes.Buffer
	jsonOut := toolargs.BoolFlagEnabled(args, "-j") || toolargs.BoolFlagEnabled(args, "--json")
	if c.engine != nil {
		c.engine.InstallResourceProvider()
	}
	egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
	args = c.injectProxyURL(args, egress.ProxyURL)
	runOpts := spraycore.RunOptions{
		Output:        &buf,
		DefaultConfig: ".spray.yaml",
		BeforePrepare: func(option *spraycore.Option) error {
			if c.engine != nil {
				c.engine.InstallResourceProvider()
			}
			if option != nil {
				option.Quiet = !debug
				if len(stdinURLs) > 0 {
					option.URL = append(option.URL, stdinURLs...)
				}
			}
			return nil
		},
		AfterPrepare: func(option *spraycore.Option) error {
			if c.engine == nil {
				return nil
			}
			if err := c.engine.Init(); err != nil {
				return err
			}
			if debug {
				telemetry.EnableLogsDebug()
			}
			if option != nil && option.ActivePlugin {
				option.ActivePlugin = false
				option.ActivePlugin = true
			}
			return nil
		},
		OnResult: func(r *parsers.SprayResult) {
			c.EmitArtifactCtx(ctx, "spray", toolpb.ArtifactKindWeb, r.UrlString, r)
			if debug {
				// spray core prints results itself when not quiet
				return
			}
			writeResult(execution.Stdout, r, jsonOut)
		},
	}
	if err := spraycore.RunWithArgs(ctx, withDefaultScannerFlags(args), runOpts); err != nil {
		fmt.Fprint(execution.Stdout, buf.String())
		return nil, fmt.Errorf("spray: %w", err)
	}
	fmt.Fprint(execution.Stdout, buf.String())
	return nil, nil
}

func writeResult(w io.Writer, result *parsers.SprayResult, jsonOutput bool) {
	if result == nil {
		return
	}
	line := result.String()
	if jsonOutput {
		line = result.ToJson()
	}
	if line != "" {
		fmt.Fprintln(w, line)
	}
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

func withDefaultScannerFlags(args []string) []string {
	args = withDefaultBoolFlag(args, "--no-bar")
	args = withDefaultBoolFlag(args, "--no-stat")
	return withDefaultClient(args)
}

func withDefaultClient(args []string) []string {
	for _, arg := range args {
		if arg == "-C" || strings.HasPrefix(arg, "-C=") || arg == "--client" || strings.HasPrefix(arg, "--client=") {
			return args
		}
	}
	return append(args, "--client", "req")
}

func withDefaultBoolFlag(args []string, flag string) []string {
	for _, arg := range args {
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return args
		}
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, args...)
	out = append(out, flag)
	return out
}

func consumeStdinListFlag(args []string, stdin io.Reader) ([]string, []string, error) {
	var urls []string
	var readOnce bool
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		isStdin := false
		if key, val, ok := strings.Cut(arg, "="); ok && (key == "-l" || key == "--list") && (val == "-" || val == "/dev/stdin") {
			isStdin = true
		} else if (arg == "-l" || arg == "--list") && i+1 < len(args) && (args[i+1] == "-" || args[i+1] == "/dev/stdin") {
			isStdin = true
			i++
		}
		if isStdin {
			if !readOnce {
				lines, err := readLines(stdin)
				if err != nil {
					return nil, nil, err
				}
				urls = lines
				readOnce = true
			}
			continue
		}
		out = append(out, arg)
	}
	return out, urls, nil
}

func readLines(r io.Reader) ([]string, error) {
	if r == nil {
		return nil, fmt.Errorf("stdin is unavailable for '-' input")
	}
	var lines []string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
	}
	return lines, scanner.Err()
}

var sprayFileFlags = map[string]bool{
	"--resume": true, "-c": true, "--config": true,
	"-l": true, "--list": true, "--raw": true,
	"-d": true, "--dict": true, "-r": true, "--rules": true,
	"-R": true, "--append-rule": true, "--append": true,
	"-f": true, "--file": true, "--dump-file": true, "--extract-config": true,
}
