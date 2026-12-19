package katana

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/core/truncate"
	browserutil "github.com/chainreactors/cyber/tools/headless"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/projectdiscovery/goflags"
	"github.com/projectdiscovery/katana/pkg/engine"
	"github.com/projectdiscovery/katana/pkg/engine/headless"
	"github.com/projectdiscovery/katana/pkg/engine/hybrid"
	"github.com/projectdiscovery/katana/pkg/engine/standard"
	katanaoutput "github.com/projectdiscovery/katana/pkg/output"
	katanatypes "github.com/projectdiscovery/katana/pkg/types"
	timeutil "github.com/projectdiscovery/utils/time"
	urlutil "github.com/projectdiscovery/utils/url"
)

const defaultTimeout = 120 * time.Second
const defaultBodyReadSize = 4 * 1024 * 1024

type Command struct {
	toolargs.Base
}

func New() *Command {
	c := &Command{}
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

func (c *Command) Name() string { return "katana" }

func (c *Command) Usage() string { return Usage() }

// Usage describes the command without constructing a crawler.
func Usage() string {
	return `katana - deep web crawling with full parameter discovery
Usage: katana -u <url> [options]

Input:
  -u, -list          Target URL or file with URLs
  -e, -exclude       Exclude host matching filter (cdn, private-ips, cidr, ip, regex)

Configuration:
  -d, -depth         Crawl depth (default: 3)
  -jc, -js-crawl     Enable JavaScript crawling
  -jsl, -jsluice     Enable jsluice parsing in JS files
  -timeout           Timeout in seconds (default: 10)
  -ct, -crawl-duration  Crawl duration limit (s, m, h, d)
  -s, -strategy      Visit strategy: depth-first, breadth-first (default: depth-first)
  -proxy             HTTP/SOCKS5 proxy to use
  -H, -headers       Custom headers (header:value format)
  -iqp               Ignore crawling same path with different query params
  -fsu               Filter crawling of similar looking URLs
  -dr                Disable following redirects
  -pc                Enable path climb (auto crawl parent paths)
  -kb                Enable knowledge base classification
  -kb-secrets        Enable knowledge base secret extraction
  -kb-validate-secrets  Validate detected secrets with provider APIs
  -kb-endpoints      Enable endpoint classification

Headless:
  -hl, -headless     Crawl pages with a browser
  -hh, -hybrid       Combine standard and browser crawling
  -scp               Browser executable path (otherwise use shared discovery)
  -nos, -no-sandbox  Disable browser sandbox (automatic when running as root)

Scope:
  -fs, -field-scope  Field scope (rdn, fqdn, dn) or custom regex (default: rdn)
  -cs, -crawl-scope  In-scope URL regex
  -cos, -crawl-out-scope  Out-of-scope URL regex
  -ns, -no-scope     Disable host based default scope
  -do, -display-out-scope  Display external endpoints

Filter:
  -f, -field         Field to display in output (url, path, fqdn, rdn, rurl, qurl, qpath, file, ufile, key, value, kv, dir, udir)
  -sf, -store-field  Field to store in per-host output
  -em, -extension-match   Match output for given extensions
  -ef, -extension-filter  Filter output for given extensions
  -mr, -match-regex  Regex to match output URL
  -fr, -filter-regex Regex to filter output URL
  -pcs               Enable page content similarity filtering
  -pcsm              Similarity mode: simhash, tfidf, or bm25
  -pcsd              SimHash maximum Hamming distance (default: 3)
  -pcst              TF-IDF/BM25 minimum score (default: 0.85)
  -pcsn              Pages processed per similarity cluster (default: 1)

Rate-Limit:
  -c, -concurrency   Number of concurrent fetchers (default: 10)
  -p, -parallelism   Number of concurrent inputs to process (default: 10)
  -rl, -rate-limit   Maximum requests per second (default: 150)
  -rd, -delay        Request delay in seconds

Output:
  -o, -output        File to write output to
  -j, -jsonl         JSON Lines output
  -silent            Silent mode
  -nc, -no-color     Disable output coloring

Examples:
  katana -u https://target.example -d 3 -jc
  katana -u https://target.example -d 2 -silent -jsonl
  katana -u https://target.example -f qurl
  katana -list urls.txt -d 2 -jc -timeout 60`
}

func (c *Command) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("katana", &err)
	if sess := coretool.LocalSessionFromContext(ctx); sess != nil && sess.Supports("katana") {
		egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
		return nil, sess.RunLocal(ctx, coretool.LocalSpec{
			Command:    "katana",
			Args:       execution.Args,
			ProxyURL:   egress.ProxyURL,
			CAPath:     egress.CAPath,
			OnArtifact: c.LocalArtifactHandler(),
		})
	}
	workDir := c.ExecutionDir(ctx, execution.Dir)
	egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
	return nil, runKatana(ctx, execution.Args, workDir, egress.ProxyURL, execution.Stdin, execution.Stdout, execution.Stderr, c.Logger, func(target string, r *katanaoutput.Result) {
		c.EmitArtifactCtx(ctx, "katana", toolpb.ArtifactKindWeb, target, r)
	})
}

// RunLocal executes katana natively inside the shim OS subprocess with isolated
// process globals, native CWD, and host-authorized egress + artifact forwarding.
func RunLocal(ctx context.Context, rt *coretool.LocalRuntime) error {
	workDir, _ := os.Getwd()
	logger := telemetry.NopLogger()
	if DebugFlagEnabled(rt.Args) {
		logger = telemetry.NewLogger(telemetry.LogConfig{Debug: true, Output: os.Stderr})
	}
	return runKatana(ctx, rt.Args, workDir, rt.ProxyURL, os.Stdin, os.Stdout, os.Stderr, logger, func(target string, r *katanaoutput.Result) {
		toolargs.EmitLocalArtifact(rt, "katana", toolpb.ArtifactKindWeb, target, r)
	})
}

func runKatana(
	ctx context.Context,
	args []string,
	workDir, defaultProxy string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	logger telemetry.Logger,
	onArtifact func(target string, r *katanaoutput.Result),
) error {
	options, usedStreamList, err := parseKatanaFlags(ctx, args, workDir, stdin)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, Usage()+"\n")
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("katana: %w", ctx.Err())
		}
		return fmt.Errorf("katana: %w", err)
	}
	if options.Debug && logger != nil {
		restoreDebug := telemetry.ActivateDebug(logger)
		defer restoreDebug()
		logger.Debugf("katana debug enabled")
	}
	if usedStreamList && len(options.URLs) == 0 {
		return nil
	}

	// Force agent-friendly defaults.
	options.Silent = true
	options.NoColors = true
	options.DisableUpdateCheck = true

	// Inject the call-scoped Runner route only when the caller did not provide
	// an explicit -proxy option.
	if options.Proxy == "" {
		options.Proxy = defaultProxy
	}
	if err := configureBrowserOptionsWith(options, browserutil.Discover, os.Geteuid() == 0); err != nil {
		return fmt.Errorf("katana: %w", err)
	}

	if err := validateOptions(options); err != nil {
		return fmt.Errorf("katana: %w", err)
	}

	// Context timeout.
	if _, ok := ctx.Deadline(); !ok {
		timeout := defaultTimeout
		if options.CrawlDuration > 0 {
			timeout = options.CrawlDuration
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	options.Context = ctx

	// Collect results via a custom output writer that captures all results,
	// including those from the headless engine which bypasses OnResult.
	collector := &resultCollector{jsonMode: options.JSON, errors: truncate.NewSamples(katanaMaxErrorSamples, katanaMaxErrorSampleLen)}

	options.OnResult = func(r katanaoutput.Result) {
		collector.collect(&r)
		if onArtifact != nil && r.Request != nil && r.Request.URL != "" {
			onArtifact(r.Request.URL, &r)
		}
	}

	// Use instance-owned output and logging for embedded crawling.
	crawlerOptions, err := katanatypes.NewCrawlerOptionsWithOutput(options, collector, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return fmt.Errorf("katana: init: %w", err)
	}
	// Output ownership is transferred during construction.
	defer crawlerOptions.Close()

	var crawler engine.Engine
	switch {
	case options.ChromeWSUrl != "":
		crawler, err = headless.New(crawlerOptions)
	case options.Headless:
		crawler, err = headless.New(crawlerOptions)
	case options.HeadlessHybrid:
		crawler, err = hybrid.New(crawlerOptions)
	default:
		crawler, err = standard.New(crawlerOptions)
	}
	if err != nil {
		return fmt.Errorf("katana: create crawler: %w", err)
	}
	defer crawler.Close()

	// Crawl each URL.
	var failed []error
	for _, u := range options.URLs {
		if ctx.Err() != nil {
			break
		}
		u = addSchemeIfNotExists(u)
		if crawlErr := crawler.Crawl(u); crawlErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("katana: %w", ctxErr)
			}
			failed = append(failed, fmt.Errorf("crawl %s: %w", u, crawlErr))
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("katana: %w", ctxErr)
	}

	// Write collected results. An input that failed is reported after the
	// results it did produce, so a partly readable crawl still yields them.
	lines := collector.lines()
	for _, line := range lines {
		fmt.Fprint(stdout, string(line)+"\n")
	}
	if options.OutputFile != "" && options.OutputFile != "-" && !toolargs.IsStdoutPath(options.OutputFile) {
		if err := writeKatanaOutputFile(ctx, options.OutputFile, lines, stdout, stderr); err != nil {
			return fmt.Errorf("katana: %w", err)
		}
	}
	if total := collector.errors.Total(); total > 0 && stderr != nil {
		fmt.Fprintf(stderr, "[katana] %d request errors (samples: %s)\n", total, strings.Join(collector.errors.Items(), "; "))
	}
	if len(failed) > 0 {
		return fmt.Errorf("katana: %w", errors.Join(failed...))
	}
	return nil
}

func writeKatanaOutputFile(ctx context.Context, path string, lines [][]byte, stdout, stderr io.Writer) error {
	if !toolargs.IsStreamInputPath(path, true) {
		clean := filepath.Clean(path)
		if dir := filepath.Dir(clean); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create output directory: %w", err)
			}
		}
	}
	w, err := toolargs.OpenOutput(ctx, path, false, stdout, stderr)
	if err != nil {
		return fmt.Errorf("open output %q: %w", path, err)
	}
	var werr error
	for _, line := range lines {
		if _, err := w.Write(line); err != nil {
			werr = err
			break
		}
		if _, err := w.Write([]byte{'\n'}); err != nil {
			werr = err
			break
		}
	}
	cerr := w.Close()
	if werr != nil {
		return fmt.Errorf("write output %q: %w", path, werr)
	}
	if cerr != nil {
		return fmt.Errorf("close output %q: %w", path, cerr)
	}
	return nil
}

type browserDiscoverer func() (browserutil.Binary, error)

func configureBrowserOptionsWith(options *katanatypes.Options, discover browserDiscoverer, root bool) error {
	if options.ChromeWSUrl != "" {
		return nil
	}
	// Chromium refuses to start as root with its sandbox enabled. Disable it
	// for a locally launched browser, as the shared browser engines do; a
	// remote CDP browser is left unchanged.
	if root && (options.Headless || options.HeadlessHybrid) {
		options.HeadlessNoSandbox = true
	}
	if options.SystemChromePath != "" {
		options.UseInstalledChrome = true
		return nil
	}
	if !options.Headless && !options.HeadlessHybrid {
		return nil
	}

	binary, err := discover()
	if err != nil {
		return fmt.Errorf("browser discovery failed: %w", err)
	}
	if binary.Path != "" {
		options.SystemChromePath = binary.Path
		options.UseInstalledChrome = true
	}
	return nil
}

// readFlags parses katana CLI arguments without reading host os.Args or
// touching external config files. Used directly by unit tests.
func readFlags(args []string) (*katanatypes.Options, error) {
	options, _, err := parseKatanaFlags(context.Background(), args, "", nil)
	return options, err
}

type katanaRawFileSlices struct {
	urls         []string
	resolvers    []string
	headers      []string
	headlessOpts []string
	scope        []string
	outOfScope   []string
	matchRegex   []string
	filterRegex  []string
}

// parseKatanaFlags mirrors the crawler-relevant subset of katana's CLI using an
// isolated stdlib flag.FlagSet. Using flag.FlagSet directly avoids
// projectdiscovery/goflags's os.Args[1:] fallback on empty args, global
// unsynchronized optionMap mutations, config-file side effects, and swallowed
// help/parse errors.
// DebugFlagEnabled reports whether args enables katana's -debug or --debug flag.
func DebugFlagEnabled(args []string) bool {
	return toolargs.BoolFlagEnabledWith(args, map[string]bool{"-debug": true, "--debug": true}, katanaValueFlags())
}

var katanaValueFlags = sync.OnceValue(func() map[string]bool {
	options := &katanatypes.Options{}
	raw := &katanaRawFileSlices{}
	kf := registerKatanaFlags(options, raw)
	out := make(map[string]bool)
	kf.fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			return
		}
		out["-"+f.Name] = true
		out["--"+f.Name] = true
	})
	return out
})

func parseKatanaFlags(ctx context.Context, args []string, workDir string, stdin io.Reader) (*katanatypes.Options, bool, error) {
	options := &katanatypes.Options{}
	raw := &katanaRawFileSlices{}
	kf := registerKatanaFlags(options, raw)

	if err := kf.fs.Parse(args); err != nil {
		return nil, false, err
	}
	if kf.fs.NArg() > 0 {
		return nil, false, fmt.Errorf("unexpected positional arguments: %s", strings.Join(kf.fs.Args(), " "))
	}

	usedStreamList, err := resolveKatanaOptions(ctx, options, raw, workDir, stdin)
	if err != nil {
		return nil, usedStreamList, err
	}
	return options, usedStreamList, nil
}

func registerKatanaFlags(options *katanatypes.Options, raw *katanaRawFileSlices) *katanaFlagSet {
	kf := newKatanaFlagSet()

	// Input
	kf.fileSliceVar(&raw.urls, "list", "u", "target url / list to crawl")
	kf.stringVar(&options.Resume, "resume", "", "", "resume scan using resume.cfg")
	kf.sliceVar(&options.Exclude, "exclude", "e", "exclude host matching specified filter", goflags.CommaSeparatedStringSliceOptions)

	// Configuration
	kf.fileSliceVar(&raw.resolvers, "resolvers", "r", "list of custom resolver")
	kf.intVar(&options.MaxDepth, "depth", "d", 3, "maximum depth to crawl")
	kf.boolVar(&options.ScrapeJSResponses, "js-crawl", "jc", false, "enable endpoint parsing / crawling in javascript file")
	kf.boolVar(&options.ScrapeJSLuiceResponses, "jsluice", "jsl", false, "enable jsluice parsing in javascript file")
	kf.durationVar(&options.CrawlDuration, "crawl-duration", "ct", 0, "maximum duration to crawl the target for")
	kf.enumVar(&options.KnownFiles, "known-files", "kf", "", "enable crawling of known files (all,robotstxt,sitemapxml)", "", "all", "robotstxt", "sitemapxml")
	kf.intVar(&options.BodyReadSize, "max-response-size", "mrs", defaultBodyReadSize, "maximum response size to read")
	kf.intVar(&options.Timeout, "timeout", "", 10, "time to wait for request in seconds")
	kf.intVar(&options.TimeStable, "time-stable", "", 1, "time to wait until page is stable in seconds")
	kf.boolVar(&options.AutomaticFormFill, "automatic-form-fill", "aff", false, "enable automatic form filling")
	kf.boolVar(&options.FormExtraction, "form-extraction", "fx", false, "extract form elements in jsonl output")
	kf.intVar(&options.Retries, "retry", "", 1, "number of times to retry the request")
	kf.stringVar(&options.Proxy, "proxy", "", "", "http/socks5 proxy to use")
	kf.boolVar(&options.TechDetect, "tech-detect", "td", false, "enable technology detection")
	kf.fileSliceVar(&raw.headers, "headers", "H", "custom header/cookie in header:value format")
	kf.stringVar(&options.FormConfig, "form-config", "fc", "", "path to custom form configuration file")
	kf.stringVar(&options.FieldConfig, "field-config", "flc", "", "path to custom field configuration file")
	kf.stringVar(&options.Strategy, "strategy", "s", "depth-first", "Visit strategy (depth-first, breadth-first)")
	kf.boolVar(&options.IgnoreQueryParams, "ignore-query-params", "iqp", false, "ignore crawling same path with different query-param values")
	kf.boolVar(&options.FilterSimilar, "filter-similar", "fsu", false, "filter crawling of similar looking URLs")
	kf.intVar(&options.FilterSimilarThreshold, "filter-similar-threshold", "fst", 10, "filter similar threshold")
	kf.boolVar(&options.TlsImpersonate, "tls-impersonate", "tlsi", false, "enable tls randomization")
	kf.boolVar(&options.DisableRedirects, "disable-redirects", "dr", false, "disable following redirects")
	kf.boolVar(&options.PathClimb, "path-climb", "pc", false, "enable path climb")
	kf.boolVar(&options.KnowledgeBase, "knowledge-base", "kb", false, "enable knowledge base classification")
	kf.boolVar(&options.Secrets, "kb-secrets", "", false, "enable secrets extractor in the knowledge base")
	kf.boolVar(&options.ValidateSecrets, "kb-validate-secrets", "", false, "validate detected secrets against their provider (sends live API calls)")
	kf.boolVar(&options.Endpoints, "kb-endpoints", "", false, "enable endpoints extractor")
	kf.intVar(&options.MaxDomainPages, "max-domain-pages", "mdp", 0, "max pages per domain")

	// Headless
	kf.boolVar(&options.Headless, "headless", "hl", false, "enable headless crawling (experimental)")
	kf.boolVar(&options.HeadlessHybrid, "hybrid", "hh", false, "enable headless hybrid crawling (experimental)")
	kf.boolVar(&options.UseInstalledChrome, "system-chrome", "sc", false, "use local installed chrome browser")
	kf.boolVar(&options.ShowBrowser, "show-browser", "sb", false, "show the browser on the screen")
	kf.fileSliceVar(&raw.headlessOpts, "headless-options", "ho", "start headless chrome with additional options")
	kf.boolVar(&options.HeadlessNoSandbox, "no-sandbox", "nos", false, "start headless chrome in --no-sandbox mode")
	kf.stringVar(&options.ChromeDataDir, "chrome-data-dir", "cdd", "", "path to store chrome browser data")
	kf.stringVar(&options.SystemChromePath, "system-chrome-path", "scp", "", "use specified chrome browser for headless crawling")
	kf.boolVar(&options.HeadlessNoIncognito, "no-incognito", "noi", false, "start headless chrome without incognito mode")
	kf.stringVar(&options.ChromeWSUrl, "chrome-ws-url", "cwu", "", "use chrome browser instance at this debugger URL")
	kf.boolVar(&options.XhrExtraction, "xhr-extraction", "xhr", false, "extract xhr request url,method in jsonl output")
	kf.intVar(&options.MaxFailureCount, "max-failure-count", "mfc", 10, "maximum consecutive action failures before stopping")
	kf.boolVar(&options.EnableDiagnostics, "enable-diagnostics", "ed", false, "enable diagnostics")
	kf.stringVar(&options.PageLoadStrategy, "page-load-strategy", "pls", "heuristic", "page load strategy (heuristic, load, domcontentloaded, networkidle, none)")
	kf.intVar(&options.DOMWaitTime, "dom-wait-time", "dwt", 5, "time in seconds to wait after domcontentloaded strategy")
	kf.stringVar(&options.AuthCredentials, "auto-login", "al", "", "automatic login with username:password (headless only)")

	// Scope
	kf.fileSliceVar(&raw.scope, "crawl-scope", "cs", "in scope url regex")
	kf.fileSliceVar(&raw.outOfScope, "crawl-out-scope", "cos", "out of scope url regex")
	kf.stringVar(&options.FieldScope, "field-scope", "fs", "rdn", "pre-defined scope field (dn,rdn,fqdn) or custom regex")
	kf.boolVar(&options.NoScope, "no-scope", "ns", false, "disables host based default scope")
	kf.boolVar(&options.DisplayOutScope, "display-out-scope", "do", false, "display external endpoint from scoped crawling")

	// Filter
	kf.fileSliceVar(&raw.matchRegex, "match-regex", "mr", "regex to match output url")
	kf.fileSliceVar(&raw.filterRegex, "filter-regex", "fr", "regex to filter output url")
	kf.stringVar(&options.Fields, "field", "f", "", "field to display in output")
	kf.stringVar(&options.StoreFields, "store-field", "sf", "", "field to store in per-host output")
	kf.sliceVar(&options.ExtensionsMatch, "extension-match", "em", "match output for given extension", goflags.CommaSeparatedStringSliceOptions)
	kf.sliceVar(&options.ExtensionFilter, "extension-filter", "ef", "filter output for given extension", goflags.CommaSeparatedStringSliceOptions)
	kf.boolVar(&options.NoDefaultExtFilter, "no-default-ext-filter", "ndef", false, "remove default extensions from filter list")
	kf.stringVar(&options.OutputMatchCondition, "match-condition", "mdc", "", "match response with dsl condition")
	kf.stringVar(&options.OutputFilterCondition, "filter-condition", "fdc", "", "filter response with dsl condition")
	kf.boolVar(&options.DisableUniqueFilter, "disable-unique-filter", "duf", false, "disable duplicate content filtering")
	kf.boolVar(&options.PageContentSimilar, "page-content-similar", "pcs", false, "enable page content similarity filtering")
	kf.boolVar(&options.SimilarityDeduplication, "similarity-deduplication", "sdd", false, "alias for page-content-similar")
	kf.stringVar(&options.PageContentSimilarMode, "page-content-similar-mode", "pcsm", "simhash", "similarity mode: simhash, tfidf, or bm25")
	kf.intVar(&options.PageContentSimilarDistance, "page-content-similar-distance", "pcsd", 3, "simhash maximum hamming distance")
	kf.stringVar(&options.PageContentSimilarThresholdStr, "page-content-similar-threshold", "pcst", "0.85", "tfidf/bm25 minimum score")
	kf.intVar(&options.PageContentSimilarBudget, "page-content-similar-budget", "pcsn", 1, "pages to process per similarity cluster")
	kf.sliceVar(&options.FilterPageType, "filter-page-type", "fpt", "filter by page type", goflags.CommaSeparatedStringSliceOptions)

	// Rate-Limit
	kf.intVar(&options.Concurrency, "concurrency", "c", 10, "number of concurrent fetchers")
	kf.intVar(&options.Parallelism, "parallelism", "p", 10, "number of concurrent inputs to process")
	kf.intVar(&options.Delay, "delay", "rd", 0, "request delay in seconds")
	kf.intVar(&options.RateLimit, "rate-limit", "rl", 150, "maximum requests per second")
	kf.intVar(&options.RateLimitMinute, "rate-limit-minute", "rlm", 0, "maximum requests per minute")
	kf.intVar(&options.HostRateLimit, "host-rate-limit", "hrl", 0, "maximum requests per second per host")
	kf.intVar(&options.HostRateLimitMinute, "host-rate-limit-minute", "hrlm", 0, "maximum requests per minute per host")

	// Output
	kf.stringVar(&options.OutputFile, "output", "o", "", "file to write output to")
	kf.stringVar(&options.OutputTemplate, "output-template", "ot", "", "custom output template")
	kf.boolVar(&options.StoreResponse, "store-response", "sr", false, "store http requests/responses")
	kf.stringVar(&options.StoreResponseDir, "store-response-dir", "srd", "", "store responses to custom directory")
	kf.boolVar(&options.OmitRaw, "omit-raw", "or", false, "omit raw requests/responses from jsonl output")
	kf.boolVar(&options.OmitBody, "omit-body", "ob", false, "omit response body from jsonl output")
	kf.sliceVar(&options.ExcludeOutputFields, "exclude-output-fields", "eof", "exclude fields from jsonl output", goflags.CommaSeparatedStringSliceOptions)
	kf.boolVar(&options.JSON, "jsonl", "j", false, "write output in jsonl format")
	kf.boolVar(&options.NoColors, "no-color", "nc", false, "disable output coloring")
	kf.boolVar(&options.Silent, "silent", "", false, "display output only")
	kf.boolVar(&options.Verbose, "verbose", "v", false, "display verbose output")
	kf.boolVar(&options.Debug, "debug", "", false, "display debug output")
	return kf
}

func resolveKatanaOptions(ctx context.Context, options *katanatypes.Options, raw *katanaRawFileSlices, workDir string, stdin io.Reader) (bool, error) {
	// Resolve against workDir BEFORE validating so relative traversals such as
	// ../../dev/fd/4 and workDir symlinks cannot bypass non-stream validation.
	for _, field := range []*string{
		&options.Resume,
		&options.FormConfig,
		&options.FieldConfig,
		&options.StoreResponseDir,
		&options.ChromeDataDir,
		&options.SystemChromePath,
	} {
		if *field == "" {
			continue
		}
		*field = toolargs.ResolvePath(*field, workDir)
		if err := toolargs.ValidateNonStreamPath(ctx, *field); err != nil {
			return false, err
		}
	}
	if options.OutputFile != "" {
		options.OutputFile = toolargs.ResolvePath(options.OutputFile, workDir)
		if err := toolargs.ValidateOutputPath(ctx, options.OutputFile); err != nil {
			return false, err
		}
	}

	stdin = toolargs.CacheStdin(stdin)

	resolveSlice := func(dst *goflags.StringSlice, values []string, opts goflags.Options, allowBareDash bool) (bool, error) {
		usedStream := false
		for _, value := range values {
			candidate := toolargs.ResolvePath(value, workDir)
			if toolargs.IsStreamInputPath(candidate, allowBareDash) {
				usedStream = true
				data, err := toolargs.ReadInputBytes(ctx, candidate, stdin)
				if err != nil {
					return usedStream, err
				}
				items, err := parseStreamSliceBytes(data, opts, allowBareDash)
				if err != nil {
					return usedStream, err
				}
				*dst = append(*dst, items...)
				continue
			}
			resolved := toolargs.ResolveExistingPath(value, workDir)
			items, err := goflags.ToStringSlice(resolved, opts)
			if err != nil {
				return usedStream, err
			}
			*dst = append(*dst, items...)
		}
		return usedStream, nil
	}

	usedStreamList, err := resolveSlice(&options.URLs, raw.urls, goflags.FileCommaSeparatedStringSliceOptions, true)
	if err != nil {
		return usedStreamList, err
	}
	for _, spec := range []struct {
		dst  *goflags.StringSlice
		raw  []string
		opts goflags.Options
	}{
		{&options.Resolvers, raw.resolvers, goflags.FileCommaSeparatedStringSliceOptions},
		{&options.CustomHeaders, raw.headers, goflags.FileStringSliceOptions},
		{&options.HeadlessOptionalArguments, raw.headlessOpts, goflags.FileCommaSeparatedStringSliceOptions},
		{&options.Scope, raw.scope, goflags.FileCommaSeparatedStringSliceOptions},
		{&options.OutOfScope, raw.outOfScope, goflags.FileCommaSeparatedStringSliceOptions},
		{&options.OutputMatchRegex, raw.matchRegex, goflags.FileStringSliceOptions},
		{&options.OutputFilterRegex, raw.filterRegex, goflags.FileStringSliceOptions},
	} {
		if _, err := resolveSlice(spec.dst, spec.raw, spec.opts, false); err != nil {
			return usedStreamList, err
		}
	}
	return usedStreamList, nil
}

func parseStreamSliceBytes(data []byte, opts goflags.Options, stripHashComments bool) ([]string, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var out []string
	for scanner.Scan() {
		line := scanner.Text()
		if stripHashComments {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			line = trimmed
		}
		if opts.Normalize != nil {
			line = opts.Normalize(line)
		}
		if opts.IsEmpty != nil && opts.IsEmpty(line) {
			continue
		}
		out = append(out, line)
	}
	return out, scanner.Err()
}

type katanaFlagSet struct {
	fs *flag.FlagSet
}

func newKatanaFlagSet() *katanaFlagSet {
	fs := flag.NewFlagSet("katana", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return &katanaFlagSet{fs: fs}
}

func (k *katanaFlagSet) stringVar(dst *string, long, short, def, usage string) {
	*dst = def
	if short != "" {
		k.fs.StringVar(dst, short, def, usage)
	}
	k.fs.StringVar(dst, long, def, usage)
}

func (k *katanaFlagSet) boolVar(dst *bool, long, short string, def bool, usage string) {
	*dst = def
	if short != "" {
		k.fs.BoolVar(dst, short, def, usage)
	}
	k.fs.BoolVar(dst, long, def, usage)
}

func (k *katanaFlagSet) intVar(dst *int, long, short string, def int, usage string) {
	*dst = def
	if short != "" {
		k.fs.IntVar(dst, short, def, usage)
	}
	k.fs.IntVar(dst, long, def, usage)
}

func (k *katanaFlagSet) durationVar(dst *time.Duration, long, short string, def time.Duration, usage string) {
	*dst = def
	val := (*katanaDurationValue)(dst)
	if short != "" {
		k.fs.Var(val, short, usage)
	}
	k.fs.Var(val, long, usage)
}

func (k *katanaFlagSet) enumVar(dst *string, long, short, def, usage string, allowed ...string) {
	*dst = def
	set := make(map[string]struct{}, len(allowed))
	for _, a := range allowed {
		set[a] = struct{}{}
	}
	val := &katanaEnumValue{dst: dst, allowed: set}
	if short != "" {
		k.fs.Var(val, short, usage)
	}
	k.fs.Var(val, long, usage)
}

func (k *katanaFlagSet) sliceVar(dst *goflags.StringSlice, long, short, usage string, opts goflags.Options) {
	val := &katanaSliceValue{dst: dst, opts: opts}
	if short != "" {
		k.fs.Var(val, short, usage)
	}
	k.fs.Var(val, long, usage)
}

func (k *katanaFlagSet) fileSliceVar(dst *[]string, long, short, usage string) {
	val := &katanaRawSliceValue{dst: dst}
	if short != "" {
		k.fs.Var(val, short, usage)
	}
	k.fs.Var(val, long, usage)
}

type katanaDurationValue time.Duration

func (d *katanaDurationValue) Set(s string) error {
	v, err := timeutil.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = katanaDurationValue(v)
	return nil
}

func (d *katanaDurationValue) String() string { return (*time.Duration)(d).String() }

type katanaEnumValue struct {
	dst     *string
	allowed map[string]struct{}
}

func (e *katanaEnumValue) Set(s string) error {
	if _, ok := e.allowed[s]; !ok {
		return fmt.Errorf("invalid value %q", s)
	}
	*e.dst = s
	return nil
}

func (e *katanaEnumValue) String() string {
	if e.dst == nil {
		return ""
	}
	return *e.dst
}

type katanaSliceValue struct {
	dst  *goflags.StringSlice
	opts goflags.Options
}

func (s *katanaSliceValue) Set(v string) error {
	items, err := goflags.ToStringSlice(v, s.opts)
	if err != nil {
		return err
	}
	*s.dst = append(*s.dst, items...)
	return nil
}

func (s *katanaSliceValue) String() string {
	if s.dst == nil {
		return ""
	}
	return s.dst.String()
}

type katanaRawSliceValue struct {
	dst *[]string
}

func (r *katanaRawSliceValue) Set(v string) error {
	*r.dst = append(*r.dst, v)
	return nil
}

func (r *katanaRawSliceValue) String() string {
	if r.dst == nil {
		return ""
	}
	return strings.Join(*r.dst, ",")
}

// validateOptions replicates essential checks from katana's internal/runner/options.go.
func validateOptions(options *katanatypes.Options) error {
	if options.MaxDepth <= 0 && options.CrawlDuration.Seconds() <= 0 {
		return fmt.Errorf("either max-depth or crawl-duration must be specified")
	}
	if len(options.URLs) == 0 {
		return fmt.Errorf("no input URLs specified")
	}
	for _, mr := range options.OutputMatchRegex {
		cr, err := regexp.Compile(mr)
		if err != nil {
			return fmt.Errorf("invalid match regex: %w", err)
		}
		options.MatchRegex = append(options.MatchRegex, cr)
	}
	for _, fr := range options.OutputFilterRegex {
		cr, err := regexp.Compile(fr)
		if err != nil {
			return fmt.Errorf("invalid filter regex: %w", err)
		}
		options.FilterRegex = append(options.FilterRegex, cr)
	}
	if options.KnownFiles != "" && options.MaxDepth < 3 {
		options.MaxDepth = 3
	}
	if options.StoreResponseDir != "" && !options.StoreResponse {
		options.StoreResponse = true
	}
	return nil
}

// addSchemeIfNotExists replicates katana's internal/runner/executer.go helper.
func addSchemeIfNotExists(inputURL string) string {
	if strings.HasPrefix(inputURL, "http://") || strings.HasPrefix(inputURL, "https://") {
		return inputURL
	}
	parsed, err := urlutil.Parse(inputURL)
	if err != nil {
		return inputURL
	}
	if parsed.Port() != "" && (parsed.Port() == "80" || parsed.Port() == "8080") {
		return "http://" + inputURL
	}
	return "https://" + inputURL
}

// resultCollector implements katana's output.Writer interface.
// It captures all results from both standard engine (via OnResult callback)
// and headless engine (via OutputWriter.Write), deduplicating by URL.
type resultCollector struct {
	mu       sync.Mutex
	seen     map[string]struct{}
	results  [][]byte
	jsonMode bool
	errors   *truncate.Samples
}

const (
	katanaMaxErrorSamples   = 3
	katanaMaxErrorSampleLen = 160
)

func (c *resultCollector) Close() error { return nil }

func (c *resultCollector) Write(r *katanaoutput.Result) error {
	if r != nil {
		c.collect(r)
	}
	return nil
}

func (c *resultCollector) WriteErr(e *katanaoutput.Error) error {
	if e != nil && c.errors != nil {
		c.errors.Add(e.Endpoint + ": " + e.Error)
	}
	return nil
}

func (c *resultCollector) GetResultCount() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int64(len(c.results))
}

func (c *resultCollector) collect(r *katanaoutput.Result) {
	if r.Request == nil || r.Request.URL == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = make(map[string]struct{})
	}
	if _, dup := c.seen[r.Request.URL]; dup {
		return
	}
	c.seen[r.Request.URL] = struct{}{}

	var line []byte
	if c.jsonMode {
		data, err := json.Marshal(r)
		if err != nil {
			return
		}
		line = data
	} else {
		line = []byte(r.Request.URL)
	}
	c.results = append(c.results, line)
}

func (c *resultCollector) lines() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.results
}
