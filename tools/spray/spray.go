package spray

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
  -l <file>      URL list file (one URL per line)
  -D             Brute-force paths using the built-in default dictionary
  -d <file>      Custom dictionary file for path discovery (repeatable)
  --finger       Enable active fingerprint detection
  --common       Enable common file probing
  --crawl        Enable web crawling
  --active       Enable active finger path probing
  --filter <expr> Custom filter expression (e.g. 'current.Status == 404')
  -j             JSON Lines output on stdout
  -f <file>      Output filename (writes JSON Lines by default; name .jsonl and parse line-by-line)
  -o <mode>      Console output mode (tree, full, or comma-separated fields — NOT a filename)
  -t <n> / -T <s> Threads per pool (default 20) / request timeout in seconds (default 5)
  Examples:
    spray -u http://target.example --finger
    spray -l urls.txt --finger --common -f results.jsonl
    spray -u http://target.example -D -f paths.jsonl`
}

func (c *Command) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("spray", &err)
	args := toolargs.ExpandGoFlagsShortArgs(execution.Args, sprayBoolShortFlags, sprayValueFlags, nil)
	debug := toolargs.BoolFlagEnabledWith(args, map[string]bool{"--debug": true}, sprayValueFlags)
	if debug {
		restoreDebug := telemetry.ActivateDebug(c.Logger)
		defer restoreDebug()
		c.Logger.Debugf("spray debug enabled")
	}
	if toolargs.HasHelpFlag(args, sprayValueFlags) {
		fmt.Fprint(execution.Stdout, c.Usage())
		return nil, nil
	}
	args = toolargs.RewriteFlagValue(args, sprayFormatFlags, sprayValueFlags, "stdin", "-")
	workDir := c.ExecutionDir(ctx, execution.Dir)
	args = toolargs.ResolveRelativePaths(args, sprayFileFlags, sprayValueFlags, workDir)
	args = toolargs.ResolveRelativeExistingPaths(args, sprayExistingFileFlags, sprayValueFlags, workDir)
	mat, matErr := toolargs.MaterializeStreamFlags(ctx, args, sprayStreamFlags, sprayValueFlags, execution.Stdin)
	if matErr != nil {
		return nil, fmt.Errorf("spray: %w", matErr)
	}
	defer mat.Cleanup()
	args = mat.Args
	if err := toolargs.ValidateFileFlags(ctx, args, sprayNonStreamFileFlags, sprayValueFlags); err != nil {
		return nil, fmt.Errorf("spray: %w", err)
	}
	if mat.AllTargetsEmpty() && !hasExplicitSprayInput(args) {
		return nil, nil
	}
	defaultConfig := toolargs.ResolvePath(".spray.yaml", workDir)
	if !hasExplicitSprayInput(args) && !fileExists(defaultConfig) {
		return nil, fmt.Errorf("spray: no input targets specified (use -u, -l, -i, --raw, or --resume)")
	}
	release, err := acquireSprayWithNotice(ctx, execution.Stderr)
	if err != nil {
		return nil, err
	}
	defer release()
	var buf bytes.Buffer
	var hits atomic.Int64
	var scanned bool
	var stats spraycore.RunnerStats
	jsonOut := toolargs.BoolFlagEnabledWith(args, map[string]bool{"-j": true, "--json": true}, sprayValueFlags)
	if c.engine != nil {
		c.engine.InstallResourceProvider()
	}
	egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
	args = c.injectProxyURL(args, egress.ProxyURL)
	runOpts := spraycore.RunOptions{
		Output:        &buf,
		DefaultConfig: defaultConfig,
		BeforePrepare: func(option *spraycore.Option) error {
			if c.engine != nil {
				c.engine.InstallResourceProvider()
			}
			if option != nil {
				option.Quiet = !debug
				// Prevent upstream spray BuildTasks from falling back to host
				// os.Stdin via files.HasStdin() when no input target was supplied.
				if len(option.URL) == 0 && option.URLFile == "" && option.RawFile == "" && len(option.CIDRs) == 0 && option.ResumeFrom == "" {
					return fmt.Errorf("no input targets specified (use -u, -l, -i, --raw, or --resume)")
				}
			}
			return nil
		},
		AfterPrepare: func(option *spraycore.Option) error {
			scanned = true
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
			if r != nil && r.Source != parsers.InitIndexSource && r.Source != parsers.InitRandomSource {
				hits.Add(1)
			}
			c.EmitArtifactCtx(ctx, "spray", toolpb.ArtifactKindWeb, r.UrlString, r)
			if debug {
				// spray core prints results itself when not quiet
				return
			}
			writeResult(execution.Stdout, r, jsonOut)
		},
		OnFinish: func(s spraycore.RunnerStats, _ error) {
			stats = s
		},
	}
	if err := spraycore.RunWithArgs(ctx, withDefaultScannerFlags(args), runOpts); err != nil {
		fmt.Fprint(execution.Stdout, buf.String())
		return nil, fmt.Errorf("spray: %w", err)
	}
	fmt.Fprint(execution.Stdout, buf.String())
	if scanned && hits.Load() == 0 {
		summary := execution.Stdout
		if jsonOut {
			summary = execution.Stderr
		}
		if summary != nil {
			fmt.Fprint(summary, formatZeroHitSummary(stats))
		}
	}
	return nil, nil
}

func formatZeroHitSummary(stats spraycore.RunnerStats) string {
	line := fmt.Sprintf("[spray] completed: 0 hits, requests=%d, errors=%d", stats.Requests, stats.Errors)
	if stats.InitFailures > 0 {
		line += fmt.Sprintf(", init_failures=%d", stats.InitFailures)
	}
	if len(stats.ErrorSamples) > 0 {
		line += " (samples: " + strings.Join(stats.ErrorSamples, "; ") + ")"
	}
	return line + "\n"
}

var sprayWaitNoticeDelay = 2 * time.Second

func acquireSprayWithNotice(ctx context.Context, stderr io.Writer) (func(), error) {
	if stderr == nil || sprayWaitNoticeDelay <= 0 {
		return scanengine.AcquireSpray(ctx)
	}
	done := make(chan struct{})
	var noticeWg sync.WaitGroup
	noticeWg.Add(1)
	go func() {
		defer noticeWg.Done()
		timer := time.NewTimer(sprayWaitNoticeDelay)
		defer timer.Stop()
		select {
		case <-done:
		case <-ctx.Done():
		case <-timer.C:
			_, _ = io.WriteString(stderr, "[spray] waiting for another spray scan to finish...\n")
		}
	}()
	release, err := scanengine.AcquireSpray(ctx)
	close(done)
	noticeWg.Wait()
	return release, err
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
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
	if toolargs.HasAnyFlag(args, map[string]bool{"--proxy": true}, sprayValueFlags) {
		return args
	}
	return toolargs.InsertBeforeDoubleDash(args, "--proxy", proxy)
}

func withDefaultScannerFlags(args []string) []string {
	args = withDefaultBoolFlag(args, "--no-bar")
	args = withDefaultBoolFlag(args, "--no-stat")
	return withDefaultClient(args)
}

func withDefaultClient(args []string) []string {
	if toolargs.HasAnyFlag(args, map[string]bool{"-C": true, "--client": true}, sprayValueFlags) {
		return args
	}
	return toolargs.InsertBeforeDoubleDash(args, "--client", "req")
}

func withDefaultBoolFlag(args []string, flag string) []string {
	if toolargs.HasAnyFlag(args, map[string]bool{flag: true}, sprayValueFlags) {
		return args
	}
	return toolargs.InsertBeforeDoubleDash(args, flag)
}

func hasExplicitSprayInput(args []string) bool {
	return toolargs.HasAnyFlag(args, sprayExplicitInputFlags, sprayValueFlags)
}

var (
	sprayBoolShortFlags = toolargs.GoFlagsBoolShortFlags(&spraycore.Option{})
	sprayValueFlags     = toolargs.GoFlagsValueFlags(&spraycore.Option{})
)

var sprayFormatFlags = map[string]bool{
	"-F": true, "--format": true,
}

var sprayExplicitInputFlags = map[string]bool{
	"-u": true, "--url": true,
	"-l": true, "--list": true,
	"-i": true, "--cidr": true,
	"--raw": true, "--resume": true,
	"-c": true, "--config": true,
	"-F": true, "--format": true,
	"--print": true, "--init": true, "--version": true,
}

var sprayStreamFlags = map[string]toolargs.StreamFlagSpec{
	"-l":            {Mode: toolargs.StreamFlagLines, Target: true},
	"--list":        {Mode: toolargs.StreamFlagLines, Target: true},
	"--raw":         {Mode: toolargs.StreamFlagBytes, Target: true},
	"--resume":      {Mode: toolargs.StreamFlagBytes, Target: true},
	"-F":            {Mode: toolargs.StreamFlagBytes, Target: true},
	"--format":      {Mode: toolargs.StreamFlagBytes, Target: true},
	"-c":            {Mode: toolargs.StreamFlagBytes, Suffix: ".yaml"},
	"--config":      {Mode: toolargs.StreamFlagBytes, Suffix: ".yaml"},
	"--baseline":    {Mode: toolargs.StreamFlagLines},
	"-d":            {Mode: toolargs.StreamFlagLines},
	"--dict":        {Mode: toolargs.StreamFlagLines},
	"-r":            {Mode: toolargs.StreamFlagBytes},
	"--rules":       {Mode: toolargs.StreamFlagBytes},
	"-R":            {Mode: toolargs.StreamFlagBytes},
	"--append-rule": {Mode: toolargs.StreamFlagBytes},
	"--append":      {Mode: toolargs.StreamFlagLines},
	"--finger-file": {Mode: toolargs.StreamFlagBytes, Suffix: ".yaml"},
}

var sprayNonStreamFileFlags = map[string]bool{
	"-f": true, "--file": true,
	"--dump-file":      true,
	"--extract-config": true,
	"--poc-config":     true,
}

var sprayFileFlags = map[string]bool{
	"--resume": true, "-c": true, "--config": true,
	"-l": true, "--list": true, "--baseline": true, "--raw": true,
	"-f": true, "--file": true, "--dump-file": true,
	"-F": true, "--format": true,
	"--extract-config": true, "--poc-config": true,
}

var sprayExistingFileFlags = map[string]bool{
	"-d": true, "--dict": true,
	"-r": true, "--rules": true,
	"-R": true, "--append-rule": true,
	"--append":      true,
	"--finger-file": true,
}
