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

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/resources"
	scanengine "github.com/chainreactors/cyber/tools/scan/engine"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/chainreactors/logs"
	"github.com/chainreactors/sdk/spray"
	spraycore "github.com/chainreactors/spray/core"
	spraypkg "github.com/chainreactors/spray/pkg"
	"github.com/chainreactors/utils/parsers"
	gkcfg "github.com/gookit/config/v2"
	yamldrv "github.com/gookit/config/v2/yaml"
)

type Command struct {
	toolargs.Base
	engine    *spray.Engine
	resources func(string) []byte
}

func New(engine *spray.Engine) *Command {
	c := &Command{engine: engine}
	c.InitLogger(nil)
	return c
}

func (c *Command) WithResourceProvider(provider func(string) []byte) *Command {
	c.resources = provider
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
	if sess := coretool.LocalSessionFromContext(ctx); sess != nil && sess.Supports("spray") {
		egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
		return nil, sess.RunLocal(ctx, coretool.LocalSpec{
			Command:    "spray",
			Args:       execution.Args,
			ProxyURL:   egress.ProxyURL,
			Resource:   sprayResourceHandler(c.resources),
			OnArtifact: c.LocalArtifactHandler(),
		})
	}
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
	stdin := toolargs.CacheStdin(execution.Stdin)
	args, cleanupCfg, cfgErr := materializeSprayConfigStreams(ctx, args, workDir, stdin)
	if cfgErr != nil {
		return nil, fmt.Errorf("spray: %w", cfgErr)
	}
	defer cleanupCfg()
	origArgs := args
	rewritten, emptyTarget, cleanup, matErr := toolargs.MaterializeDashStdin(ctx, args, sprayDashFlags, sprayDashLineFlags, sprayDashTargetFlags, sprayValueFlags, stdin)
	if matErr != nil {
		return nil, fmt.Errorf("spray: %w", matErr)
	}
	defer cleanup()
	args = rewritten
	if err := toolargs.ValidateHostFileFlags(ctx, args, sprayHostCheckedFlags, sprayValueFlags, workDir); err != nil {
		return nil, fmt.Errorf("spray: %w", err)
	}
	if emptyTarget && !toolargs.HasNonDashFlag(origArgs, sprayExplicitInputFlags, sprayValueFlags) {
		return nil, nil
	}
	release, err := scanengine.AcquireSpray(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var buf bytes.Buffer
	var hits atomic.Int64
	var scanned bool
	var stats spraycore.RunnerStats
	jsonOut := toolargs.BoolFlagEnabledWith(args, map[string]bool{"-j": true, "--json": true}, sprayValueFlags)
	versionOut := toolargs.BoolFlagEnabledWith(args, map[string]bool{"--version": true}, sprayValueFlags)
	logOut := execution.Stdout
	if jsonOut && !debug && !versionOut {
		logOut = execution.Stderr
	}
	if c.engine != nil {
		c.engine.InstallResourceProvider()
	}
	egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
	args = c.injectProxyURL(args, egress.ProxyURL)
	runOpts := spraycore.RunOptions{
		Output:        &buf,
		DefaultConfig: toolargs.ResolvePath(".spray.yaml", workDir),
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
			hits.Add(1)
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
	resetSprayConfigState()
	if err := spraycore.RunWithArgs(ctx, withDefaultScannerFlags(args), runOpts); err != nil {
		if logOut != nil {
			fmt.Fprint(logOut, buf.String())
		}
		return nil, fmt.Errorf("spray: %w", err)
	}
	if logOut != nil {
		fmt.Fprint(logOut, buf.String())
	}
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

// RunLocal executes spray natively inside the shim OS subprocess with full
// process isolation (no global lock contention across concurrent invocations).
func RunLocal(ctx context.Context, rt *coretool.LocalRuntime) error {
	args := toolargs.ExpandGoFlagsShortArgs(rt.Args, sprayBoolShortFlags, sprayValueFlags, nil)
	debug := toolargs.BoolFlagEnabledWith(args, map[string]bool{"--debug": true}, sprayValueFlags)
	if toolargs.HasHelpFlag(args, sprayValueFlags) {
		fmt.Fprint(os.Stdout, sprayHelp())
		return nil
	}
	args = toolargs.RewriteFlagValue(args, sprayFormatFlags, sprayValueFlags, "stdin", "-")
	stdin := toolargs.CacheStdin(os.Stdin)
	args, cleanupCfg, err := materializeSprayConfigStreams(ctx, args, "", stdin)
	if err != nil {
		return fmt.Errorf("spray: %w", err)
	}
	defer cleanupCfg()
	origArgs := args
	rewritten, emptyTarget, cleanup, err := toolargs.MaterializeDashStdin(ctx, args, sprayDashFlags, sprayDashLineFlags, sprayDashTargetFlags, sprayValueFlags, stdin)
	if err != nil {
		return fmt.Errorf("spray: %w", err)
	}
	defer cleanup()
	args = rewritten
	if emptyTarget && !toolargs.HasNonDashFlag(origArgs, sprayExplicitInputFlags, sprayValueFlags) {
		return nil
	}

	spraypkg.SetResourceProvider(func(name string) []byte {
		data, err := rt.Resource(ctx, name)
		if err != nil {
			return nil
		}
		return data
	})
	defer spraypkg.ResetResourceProvider()

	args = injectSprayProxyURL(args, rt.ProxyURL)
	jsonOut := toolargs.BoolFlagEnabledWith(args, map[string]bool{"-j": true, "--json": true}, sprayValueFlags)
	versionOut := toolargs.BoolFlagEnabledWith(args, map[string]bool{"--version": true}, sprayValueFlags)
	runOutput := os.Stdout
	if jsonOut && !debug && !versionOut {
		runOutput = os.Stderr
	}

	var (
		outMu   sync.Mutex
		hits    atomic.Int64
		scanned bool
		stats   spraycore.RunnerStats
	)
	runOpts := spraycore.RunOptions{
		Output:        runOutput,
		DefaultConfig: ".spray.yaml",
		BeforePrepare: func(option *spraycore.Option) error {
			if option != nil {
				option.Quiet = !debug
				if len(option.URL) == 0 && option.URLFile == "" && option.RawFile == "" && len(option.CIDRs) == 0 && option.ResumeFrom == "" {
					return fmt.Errorf("no input targets specified (use -u, -l, -i, --raw, or --resume)")
				}
			}
			return nil
		},
		AfterPrepare: func(_ *spraycore.Option) error {
			scanned = true
			logs.Log.SetColor(false)
			if debug {
				logs.Log.SetLevel(logs.DebugLevel)
			}
			return nil
		},
		OnResult: func(r *parsers.SprayResult) {
			hits.Add(1)
			toolargs.EmitLocalArtifact(rt, "spray", toolpb.ArtifactKindWeb, r.UrlString, r)
			if debug {
				return
			}
			outMu.Lock()
			writeResult(os.Stdout, r, jsonOut)
			outMu.Unlock()
		},
		OnFinish: func(s spraycore.RunnerStats, _ error) {
			stats = s
		},
	}
	resetSprayConfigState()
	if err := spraycore.RunWithArgs(ctx, withDefaultScannerFlags(args), runOpts); err != nil {
		return fmt.Errorf("spray: %w", err)
	}
	if scanned && hits.Load() == 0 {
		summary := os.Stdout
		if jsonOut {
			summary = os.Stderr
		}
		fmt.Fprint(summary, formatZeroHitSummary(stats))
	}
	return nil
}

func sprayResourceHandler(provider func(string) []byte) func(context.Context, string) ([]byte, error) {
	return func(_ context.Context, name string) ([]byte, error) {
		var data []byte
		if provider != nil {
			data = provider(name)
		} else {
			data = (*resources.Set)(nil).SprayConfig(name)
		}
		if len(data) == 0 {
			return nil, coretool.ErrLocalResourceNotFound
		}
		return data, nil
	}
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
	return injectSprayProxyURL(args, proxy)
}

func injectSprayProxyURL(args []string, proxy string) []string {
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

// DebugFlagEnabled reports whether args enables spray's --debug flag.
func DebugFlagEnabled(args []string) bool {
	expanded := toolargs.ExpandGoFlagsShortArgs(args, sprayBoolShortFlags, sprayValueFlags, nil)
	return toolargs.BoolFlagEnabledWith(expanded, map[string]bool{"--debug": true}, sprayValueFlags)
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

var sprayConfigDriverOnce sync.Once

// resetSprayConfigState registers gookit/config's YAML driver and "config"
// struct tag on the global singleton used by upstream spray/core.LoadConfig
// (upstream only registers it in spray's package main init) and clears any
// keys retained from prior in-process invocations.
func resetSprayConfigState() {
	sprayConfigDriverOnce.Do(func() {
		gkcfg.WithOptions(func(opt *gkcfg.Options) {
			opt.DecoderConfig.TagName = "config"
			opt.ParseDefault = true
		})
		gkcfg.AddDriver(yamldrv.Driver)
	})
	gkcfg.Default().ClearData()
}

var sprayConfigFlags = map[string]bool{
	"-c": true, "--config": true,
}

// materializeSprayConfigStreams writes stdin or stream paths passed to -c/--config
// to a temporary .yaml file because upstream gookit/config selects its YAML decoder
// from the filename extension.
func materializeSprayConfigStreams(ctx context.Context, args []string, workDir string, stdin io.Reader) ([]string, func(), error) {
	var tmpFiles []string
	cleanup := func() {
		for _, p := range tmpFiles {
			_ = os.Remove(p)
		}
	}
	materialize := func(val string) (string, error) {
		candidate := toolargs.ResolvePath(val, workDir)
		if !toolargs.IsStreamInputPath(candidate, true) {
			return val, nil
		}
		data, err := toolargs.ReadInputBytes(ctx, candidate, stdin)
		if err != nil {
			return "", err
		}
		f, err := os.CreateTemp("", "cyber-spray-config-*.yaml")
		if err != nil {
			return "", fmt.Errorf("create config temp file: %w", err)
		}
		if len(data) > 0 {
			if _, werr := f.Write(data); werr != nil {
				_ = f.Close()
				_ = os.Remove(f.Name())
				return "", fmt.Errorf("write config temp file: %w", werr)
			}
		}
		if cerr := f.Close(); cerr != nil {
			_ = os.Remove(f.Name())
			return "", fmt.Errorf("close config temp file: %w", cerr)
		}
		tmpFiles = append(tmpFiles, f.Name())
		return f.Name(), nil
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if key, val, ok := strings.Cut(arg, "="); ok {
			if sprayConfigFlags[key] {
				rewritten, err := materialize(val)
				if err != nil {
					cleanup()
					return nil, func() {}, err
				}
				out = append(out, key+"="+rewritten)
				continue
			}
			out = append(out, arg)
			continue
		}
		if sprayConfigFlags[arg] && i+1 < len(args) {
			val := args[i+1]
			i++
			rewritten, err := materialize(val)
			if err != nil {
				cleanup()
				return nil, func() {}, err
			}
			out = append(out, arg, rewritten)
			continue
		}
		if sprayValueFlags[arg] && i+1 < len(args) {
			out = append(out, arg, args[i+1])
			i++
			continue
		}
		out = append(out, arg)
	}
	return out, cleanup, nil
}

var sprayDashFlags = map[string]bool{
	"-l": true, "--list": true,
	"--raw": true, "--resume": true,
	"-F": true, "--format": true,
	"--baseline": true,
	"-d":         true, "--dict": true,
	"-r": true, "--rules": true,
	"-R": true, "--append-rule": true,
	"--append": true, "--finger-file": true,
}

var sprayDashLineFlags = map[string]bool{
	"-l": true, "--list": true,
	"--baseline": true,
	"-d":         true, "--dict": true,
	"--append": true,
}

var sprayDashTargetFlags = map[string]bool{
	"-l": true, "--list": true,
	"--raw": true, "--resume": true,
	"-F": true, "--format": true,
}

var sprayHostCheckedFlags = map[string]bool{
	"--resume": true, "-c": true, "--config": true,
	"-l": true, "--list": true, "--baseline": true, "--raw": true,
	"-f": true, "--file": true, "--dump-file": true,
	"-F": true, "--format": true,
	"--extract-config": true, "--poc-config": true,
	"-d": true, "--dict": true,
	"-r": true, "--rules": true,
	"-R": true, "--append-rule": true,
	"--append": true, "--finger-file": true,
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
