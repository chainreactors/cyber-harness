package spray

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/core/truncate"
	scanengine "github.com/chainreactors/cyber/tools/scan/engine"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/chainreactors/logs"
	"github.com/chainreactors/sdk/spray"
	spraycore "github.com/chainreactors/spray/core"
	sprayhttp "github.com/chainreactors/spray/core/ihttp"
	"github.com/chainreactors/utils/parsers"
	goflags "github.com/jessevdk/go-flags"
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
	jsonOut := toolargs.BoolFlagEnabled(args, "-j") || toolargs.BoolFlagEnabled(args, "--json")
	if c.engine != nil {
		c.engine.InstallResourceProvider()
	}
	egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
	args = c.injectProxyURL(args, egress.ProxyURL)
	scanArgs := withDefaultScannerFlags(args)
	if debug {
		return nil, c.runWithArgs(ctx, execution, scanArgs, stdinURLs, true, jsonOut)
	}
	return nil, c.runQuietScan(ctx, execution, scanArgs, stdinURLs, jsonOut)
}

func (c *Command) runWithArgs(ctx context.Context, execution *coretool.Execution, scanArgs, stdinURLs []string, debug, jsonOut bool) error {
	var buf syncBuffer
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
			if r == nil {
				return
			}
			c.EmitArtifactCtx(ctx, "spray", toolpb.ArtifactKindWeb, r.UrlString, r)
			if debug {
				// spray core prints results itself when not quiet
				return
			}
			writeResult(execution.Stdout, r, jsonOut)
		},
	}
	if err := spraycore.RunWithArgs(ctx, scanArgs, runOpts); err != nil {
		if execution.Stdout != nil {
			fmt.Fprint(execution.Stdout, buf.String())
		}
		return fmt.Errorf("spray: %w", err)
	}
	if execution.Stdout != nil {
		fmt.Fprint(execution.Stdout, buf.String())
	}
	return nil
}

func (c *Command) runQuietScan(ctx context.Context, execution *coretool.Execution, scanArgs, stdinURLs []string, jsonOut bool) error {
	const defaultConfig = ".spray.yaml"
	var option spraycore.Option
	if _, statErr := os.Stat(defaultConfig); statErr == nil {
		if err := spraycore.LoadConfig(defaultConfig, &option); err != nil {
			return fmt.Errorf("spray: %w", err)
		}
	}
	parser := goflags.NewParser(&option, goflags.Default&^goflags.PrintErrors)
	parser.Usage = spraycore.Usage()
	if _, err := parser.ParseArgs(scanArgs); err != nil {
		if flagsErr, ok := err.(*goflags.Error); ok && flagsErr.Type == goflags.ErrHelp {
			if execution.Stdout != nil {
				fmt.Fprint(execution.Stdout, c.Usage())
			}
			return nil
		}
		return fmt.Errorf("spray: %w", err)
	}
	if option.InitConfig || option.Version || option.PrintPreset || option.Format != "" {
		return c.runWithArgs(ctx, execution, scanArgs, stdinURLs, false, jsonOut)
	}
	if option.Config != "" {
		if err := spraycore.LoadConfig(option.Config, &option); err != nil {
			return fmt.Errorf("spray: %w", err)
		}
	}
	if option.Debug {
		return c.runWithArgs(ctx, execution, scanArgs, stdinURLs, true, jsonOut)
	}
	if option.Json {
		jsonOut = true
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("spray: %w", err)
	}

	errSamples := truncate.NewSamples(sprayMaxErrorSamples, sprayMaxSampleLen)
	errWriter := &sprayErrorLogWriter{samples: errSamples}
	emitted := 0
	captureLog := logs.NewLogger(logs.ErrorLevel)
	captureLog.SetColor(false)
	captureLog.SetQuiet(true)
	captureLog.SetOutput(errWriter)
	captureLog.SuffixFunc = func() string { return "" }
	captureLog.SetFormatter(map[logs.Level]string{
		logs.ErrorLevel:     "ERR:%s\n",
		logs.ImportantLevel: "IMP:%s\n",
	})

	oldLog := logs.Log
	logs.Log = captureLog
	defer func() {
		logs.Log = oldLog
	}()

	if c.engine != nil {
		c.engine.InstallResourceProvider()
	}
	option.Quiet = true
	if len(stdinURLs) > 0 {
		option.URL = append(option.URL, stdinURLs...)
	}
	if err := option.Prepare(); err != nil {
		return fmt.Errorf("spray: %w", err)
	}
	if c.engine != nil {
		if err := c.engine.Init(); err != nil {
			return fmt.Errorf("spray: %w", err)
		}
	}

	runner, err := option.NewRunner()
	if err != nil {
		return fmt.Errorf("spray: %w", err)
	}
	defer runner.CloseFiles()

	if option.ReadAll || runner.CrawlPlugin {
		sprayhttp.DefaultMaxBodySize = -1
	}
	if option.BakPlugin || option.CommonPlugin || option.ActivePlugin || option.CrawlPlugin || option.Advance {
		runner.IsCheck = false
	}

	captureLog.SetLevel(logs.ErrorLevel)
	captureLog.SetQuiet(false)

	var handlerWg sync.WaitGroup
	handlerWg.Add(2)
	go func() {
		defer handlerWg.Done()
		for bl := range runner.OutputCh {
			if runner.DumpFile != nil {
				runner.DumpFile.SafeWrite(bl.ToJson() + "\n")
				runner.DumpFile.SafeSync()
			}
			if bl.IsValid {
				if r := bl.SprayResult; r != nil {
					c.EmitArtifactCtx(ctx, "spray", toolpb.ArtifactKindWeb, r.UrlString, r)
					if writeResult(execution.Stdout, r, jsonOut) {
						emitted++
					}
				}
				runner.Output(bl)
				if bl.Recu {
					runner.AddRecursive(bl)
				}
			} else if r := bl.SprayResult; r != nil && r.ErrString != "" {
				errSamples.Add(sprayErrorSample(r.UrlString, r.ErrString))
			}
			runner.OutWg.Done()
		}
	}()
	go func() {
		defer handlerWg.Done()
		for bl := range runner.FuzzyCh {
			if runner.Fuzzy {
				runner.Output(bl)
			}
			runner.OutWg.Done()
		}
	}()

	if runner.IsCheck {
		runner.RunWithCheck(ctx)
	} else {
		runner.RunWithBrute(ctx)
	}
	handlerWg.Wait()
	errWriter.Flush()

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("spray: %w", err)
	}

	stats := runner.Stats()
	if emitted == 0 {
		errCount := max(int(stats.Errors), errSamples.Total())
		summary := formatSprayZeroHitSummary(stats.Requests, errCount, errSamples.Items())
		target := execution.Stdout
		if jsonOut {
			target = execution.Stderr
		}
		if target != nil {
			fmt.Fprint(target, summary)
		}
	}
	return nil
}

func writeResult(w io.Writer, result *parsers.SprayResult, jsonOutput bool) bool {
	if w == nil || result == nil {
		return false
	}
	line := result.String()
	if jsonOutput {
		line = result.ToJson()
	}
	if line != "" {
		fmt.Fprintln(w, line)
		return true
	}
	return false
}

const (
	sprayMaxErrorSamples = 3
	sprayMaxSampleLen    = 160
)

type sprayErrorLogWriter struct {
	mu      sync.Mutex
	pending string
	samples *truncate.Samples
}

func (w *sprayErrorLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending += string(p)
	for {
		idx := strings.IndexByte(w.pending, '\n')
		if idx < 0 {
			break
		}
		line := w.pending[:idx]
		w.pending = w.pending[idx+1:]
		w.consumeLineLocked(line)
	}
	return len(p), nil
}

func (w *sprayErrorLogWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if strings.TrimSpace(w.pending) != "" {
		w.consumeLineLocked(w.pending)
		w.pending = ""
	}
}

func (w *sprayErrorLogWriter) consumeLineLocked(line string) {
	if msg, ok := strings.CutPrefix(line, "ERR:"); ok {
		w.samples.Add(extractSprayLogError(msg))
	}
}

func extractSprayLogError(raw string) string {
	if idx := strings.Index(raw, "[err: "); idx >= 0 {
		rest := raw[idx+len("[err: "):]
		if end := strings.LastIndexByte(rest, ']'); end >= 0 {
			rest = rest[:end]
		}
		return rest
	}
	return raw
}

func sprayErrorSample(endpoint, errString string) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" || strings.Contains(errString, endpoint) {
		return errString
	}
	return endpoint + ": " + errString
}

func formatSprayZeroHitSummary(requests int64, errorCount int, samples []string) string {
	if errorCount == 0 {
		return fmt.Sprintf("[spray] completed: 0 hits, requests=%d (no matching endpoints)\n", requests)
	}
	if len(samples) == 0 {
		return fmt.Sprintf("[spray] completed: 0 hits, requests=%d, errors=%d\n", requests, errorCount)
	}
	return fmt.Sprintf("[spray] completed: 0 hits, requests=%d, errors=%d (samples: %s)\n", requests, errorCount, strings.Join(samples, "; "))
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
