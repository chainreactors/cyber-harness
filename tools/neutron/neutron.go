package neutron

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/core/truncate"
	scanengine "github.com/chainreactors/cyber/tools/scan/engine"
	"github.com/chainreactors/cyber/tools/toolargs"
	neutronop "github.com/chainreactors/neutron/operators"
	neutronhttp "github.com/chainreactors/neutron/protocols/http"
	neutronnet "github.com/chainreactors/neutron/protocols/network"
	neutronssl "github.com/chainreactors/neutron/protocols/ssl"
	"github.com/chainreactors/neutron/templates"
	sdkneutron "github.com/chainreactors/sdk/neutron"
	"github.com/chainreactors/sdk/pkg/association"
	sdktypes "github.com/chainreactors/sdk/pkg/types"
	goflags "github.com/jessevdk/go-flags"
	"gopkg.in/yaml.v3"
)

type Command struct {
	toolargs.Base
	engine *sdkneutron.Engine
	index  *association.Index
}

type neutronFlags struct {
	Inputs            []string `short:"u" long:"target" description:"Target URL, host, or ip:port (can specify multiple)"`
	Input             string   `short:"i" long:"input" description:"Target URL, host, or ip:port (alias of --target)"`
	ListFile          string   `short:"l" long:"list" description:"File containing targets, one per line"`
	Templates         []string `short:"t" long:"templates" description:"Template file or directory (can specify multiple)"`
	TemplateID        []string `long:"id" description:"Run templates by id (comma-separated or repeated)"`
	ExcludeID         []string `long:"exclude-id" description:"Exclude templates by id (comma-separated or repeated)"`
	Fingers           []string `long:"finger" description:"Filter templates by fingerprint name"`
	Tags              []string `long:"tags" description:"Filter templates by tag (comma-separated or repeated)"`
	Tag               []string `long:"tag" description:"Filter templates by tag (alias of --tags)"`
	ExcludeTags       []string `long:"exclude-tags" description:"Exclude templates by tag (comma-separated or repeated)"`
	Severity          []string `short:"s" long:"severity" description:"Filter templates by severity: info, low, medium, high, critical"`
	ExcludeSeverity   []string `long:"exclude-severity" description:"Exclude templates by severity"`
	MaxPerFinger      int      `long:"max-per-finger" description:"Maximum templates selected per fingerprint"`
	Concurrency       int      `short:"c" long:"concurrency" description:"Template concurrency" default:"1"`
	RateLimit         int      `long:"rate-limit" description:"Maximum template executions per second"`
	Timeout           int      `long:"timeout" description:"Overall timeout in seconds"`
	OutputFile        string   `short:"o" long:"output" description:"Write output to file"`
	JSONL             bool     `long:"jsonl" description:"Output JSON Lines"`
	JSON              bool     `short:"j" long:"json" description:"Output JSON Lines (alias of --jsonl)"`
	Silent            bool     `long:"silent" description:"Only output matched loots"`
	Stats             bool     `long:"stats" description:"Include final scan statistics"`
	NoStats           bool     `long:"no-stats" description:"Disable final scan statistics"`
	MatchOnly         bool     `long:"match-only" description:"Only print matched templates"`
	AllResults        bool     `long:"all" description:"Print both matched and unmatched templates"`
	TemplateList      bool     `long:"template-list" description:"List selected templates and exit"`
	RestrictTemplates bool     `long:"restrict-templates" description:"Use only templates from --templates instead of merging with embedded templates"`
	Debug             bool     `long:"debug" description:"Enable debug logging"`
}

const (
	neutronMaxErrorSamples   = 3
	neutronMaxErrorSampleLen = 160
)

type neutronSummary struct {
	Targets   int
	Templates int
	Executed  int
	Matched   int
	Errors    int
}

func New(engine *sdkneutron.Engine, index *association.Index) *Command {
	c := &Command{engine: engine, index: index}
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

func (c *Command) SetProxy(proxy string) {
	c.Base.SetProxy(proxy)
}

func (c *Command) Name() string { return "neutron" }

func (c *Command) Usage() string {
	var options neutronFlags
	return toolargs.GoFlagsHelp("neutron", &options)
}

func (c *Command) QuickReference() string {
	return `### neutron — POC/vulnerability scanner (nuclei-style)
  -i, -u <target>  Target URL/host (repeatable, -l for list file)
  -t <path>        Extra template file or directory
  --finger <name>  Only run templates matching these fingerprints
  --tags <tags>    Filter templates by tag;  -s <sev>  Filter by severity
  --id <ids>       Run specific template IDs;  --template-list  List and exit
  -j               JSON Lines output
  Examples:
    neutron -i http://target.example
    neutron -i http://target.example --finger nginx --tags cve
    neutron -l targets.txt -s high,critical -j`
}

func (c *Command) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("neutron", &err)
	if sess := coretool.LocalSessionFromContext(ctx); sess != nil && sess.Supports("neutron") {
		egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
		return nil, sess.RunLocal(ctx, coretool.LocalSpec{
			Command:    "neutron",
			Args:       execution.Args,
			ProxyURL:   egress.ProxyURL,
			Resource:   c.localResourceHandler(),
			OnArtifact: c.LocalArtifactHandler(),
		})
	}
	workDir := c.ExecutionDir(ctx, execution.Dir)
	proxyURL := coretool.ResolveExecutionEgress(execution, c.Proxy).ProxyURL
	return runNeutron(ctx, execution.Args, workDir, proxyURL, execution.Stdin, execution.Stdout, execution.Stderr, c.Logger, c.engine, c.index, nil, func(target string, record *sdktypes.TemplateResult) {
		c.EmitArtifactCtx(ctx, "neutron", toolpb.ArtifactKindVuln, target, record)
	})
}

type neutronSelectReq struct {
	Fingers           []string `json:"fingers,omitempty"`
	Tags              []string `json:"tags,omitempty"`
	ExcludeTags       []string `json:"exclude_tags,omitempty"`
	Severities        []string `json:"severities,omitempty"`
	ExcludeSeverities []string `json:"exclude_severities,omitempty"`
	IDs               []string `json:"ids,omitempty"`
	ExcludeIDs        []string `json:"exclude_ids,omitempty"`
	MaxPerFinger      int      `json:"max_per_finger,omitempty"`
	TemplateList      bool     `json:"template_list,omitempty"`
}

type neutronFingerIDsReq struct {
	Fingers      []string `json:"fingers,omitempty"`
	MaxPerFinger int      `json:"max_per_finger,omitempty"`
}

func (c *Command) localResourceHandler() func(context.Context, string) ([]byte, error) {
	return func(_ context.Context, name string) ([]byte, error) {
		if raw, ok := strings.CutPrefix(name, "select:"); ok {
			if c.engine == nil {
				return nil, fmt.Errorf("neutron: engine is not available")
			}
			var req neutronSelectReq
			if err := json.Unmarshal([]byte(raw), &req); err != nil {
				return nil, err
			}
			opts := options{
				Fingers:           req.Fingers,
				Tags:              req.Tags,
				ExcludeTags:       req.ExcludeTags,
				Severities:        req.Severities,
				ExcludeSeverities: req.ExcludeSeverities,
				IDs:               req.IDs,
				ExcludeIDs:        req.ExcludeIDs,
				MaxPerFinger:      req.MaxPerFinger,
				TemplateList:      req.TemplateList,
			}
			selected, _ := selectNeutronTemplates(c.engine, c.index, opts)
			if len(selected) == 0 {
				return []byte("[]"), nil
			}
			sanitized := make([]*templates.Template, 0, len(selected))
			for _, tmpl := range selected {
				sanitized = append(sanitized, cloneTemplateForMarshal(tmpl))
			}
			return yaml.Marshal(sanitized)
		}
		if raw, ok := strings.CutPrefix(name, "finger_ids:"); ok {
			var req neutronFingerIDsReq
			if err := json.Unmarshal([]byte(raw), &req); err != nil {
				return nil, err
			}
			idSet := scanengine.FingerAllowedIDs(c.index, req.Fingers, req.MaxPerFinger)
			ids := make([]string, 0, len(idSet))
			for id := range idSet {
				ids = append(ids, id)
			}
			return json.Marshal(ids)
		}
		return nil, coretool.ErrLocalResourceNotFound
	}
}

// RunLocal executes neutron natively inside the shim OS subprocess. Built-in
// templates are selected on the host control plane and compiled locally with
// the invocation's exact egress proxy URL.
func RunLocal(ctx context.Context, rt *coretool.LocalRuntime) error {
	workDir, _ := os.Getwd()
	logger := telemetry.NopLogger()
	if DebugFlagEnabled(rt.Args) {
		logger = telemetry.NewLogger(telemetry.LogConfig{Debug: true, Output: os.Stderr})
	}
	_, err := runNeutron(ctx, rt.Args, workDir, rt.ProxyURL, os.Stdin, os.Stdout, os.Stderr, logger, nil, nil, rt, func(target string, record *sdktypes.TemplateResult) {
		toolargs.EmitLocalArtifact(rt, "neutron", toolpb.ArtifactKindVuln, target, record)
	})
	return err
}

// cloneTemplateForMarshal prepares an already-compiled host template for YAML
// round-trip into a shim subprocess without mutating the host template:
//   - clears RequestsTCP/RequestsUDP/RequestsTLS once merged into
//     RequestsNetwork/RequestsSSL by Template.Compile so recompilation does not
//     duplicate protocol requests.
//   - clears Matcher.Encoding="hex" once CompileMatchers has already decoded
//     Matcher.Words in place so recompilation does not double-decode bytes.
func cloneTemplateForMarshal(t *templates.Template) *templates.Template {
	if t == nil || t.Executor == nil {
		return t
	}
	cp := *t
	if len(cp.RequestsNetwork) > 0 {
		cp.RequestsTCP = nil
		cp.RequestsUDP = nil
	}
	if len(cp.RequestsSSL) > 0 {
		cp.RequestsTLS = nil
	}
	if len(cp.RequestsHTTP) > 0 {
		cp.RequestsHTTP = cloneHTTPRequestsForMarshal(cp.RequestsHTTP)
	}
	if len(cp.Requests) > 0 {
		cp.Requests = cloneHTTPRequestsForMarshal(cp.Requests)
	}
	if len(cp.RequestsNetwork) > 0 {
		cp.RequestsNetwork = cloneNetworkRequestsForMarshal(cp.RequestsNetwork)
	}
	if len(cp.RequestsSSL) > 0 {
		cp.RequestsSSL = cloneSSLRequestsForMarshal(cp.RequestsSSL)
	}
	return &cp
}

func cloneHTTPRequestsForMarshal(in []*neutronhttp.Request) []*neutronhttp.Request {
	var out []*neutronhttp.Request
	for i, req := range in {
		if req == nil {
			continue
		}
		sanitized, changed := sanitizeMatchersForMarshal(req.Matchers)
		if !changed {
			continue
		}
		if out == nil {
			out = append([]*neutronhttp.Request(nil), in...)
		}
		reqCopy := *req
		reqCopy.Matchers = sanitized
		out[i] = &reqCopy
	}
	if out == nil {
		return in
	}
	return out
}

func cloneNetworkRequestsForMarshal(in []*neutronnet.Request) []*neutronnet.Request {
	var out []*neutronnet.Request
	for i, req := range in {
		if req == nil {
			continue
		}
		sanitized, changed := sanitizeMatchersForMarshal(req.Matchers)
		if !changed {
			continue
		}
		if out == nil {
			out = append([]*neutronnet.Request(nil), in...)
		}
		reqCopy := *req
		reqCopy.Matchers = sanitized
		out[i] = &reqCopy
	}
	if out == nil {
		return in
	}
	return out
}

func cloneSSLRequestsForMarshal(in []*neutronssl.Request) []*neutronssl.Request {
	var out []*neutronssl.Request
	for i, req := range in {
		if req == nil {
			continue
		}
		sanitized, changed := sanitizeMatchersForMarshal(req.Matchers)
		if !changed {
			continue
		}
		if out == nil {
			out = append([]*neutronssl.Request(nil), in...)
		}
		reqCopy := *req
		reqCopy.Matchers = sanitized
		out[i] = &reqCopy
	}
	if out == nil {
		return in
	}
	return out
}

func sanitizeMatchersForMarshal(in []*neutronop.Matcher) ([]*neutronop.Matcher, bool) {
	var out []*neutronop.Matcher
	for i, m := range in {
		if m == nil || m.Encoding != "hex" {
			continue
		}
		if out == nil {
			out = append([]*neutronop.Matcher(nil), in...)
		}
		mCopy := *m
		mCopy.Encoding = ""
		out[i] = &mCopy
	}
	if out == nil {
		return in, false
	}
	return out, true
}

func runNeutron(
	ctx context.Context,
	rawArgs []string,
	workDir, proxyURL string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	logger telemetry.Logger,
	hostEngine *sdkneutron.Engine,
	hostIndex *association.Index,
	localRT *coretool.LocalRuntime,
	onArtifact func(target string, record *sdktypes.TemplateResult),
) (any, error) {
	args := toolargs.NormalizeFlags(rawArgs, neutronKnownFlags, neutronFlagAliases, neutronValueFlags)
	var flags neutronFlags
	parser := toolargs.NewGoFlagsParser("neutron", &flags)
	remaining, err := parser.ParseArgs(args)
	if err != nil {
		if flagsErr, ok := err.(*goflags.Error); ok && flagsErr.Type == goflags.ErrHelp {
			var opt neutronFlags
			fmt.Fprint(stdout, toolargs.GoFlagsHelp("neutron", &opt)+"\n")
			return nil, nil
		}
		return nil, fmt.Errorf("neutron: %w", err)
	}
	if len(remaining) > 0 {
		return nil, fmt.Errorf("neutron: unexpected positional arguments: %s", strings.Join(remaining, " "))
	}
	if flags.Debug && logger != nil {
		restoreDebug := telemetry.ActivateDebug(logger)
		defer restoreDebug()
		logger.Debugf("neutron debug enabled")
	}
	if flags.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(flags.Timeout)*time.Second)
		defer cancel()
	}

	flags.ListFile = toolargs.ResolvePath(flags.ListFile, workDir)
	flags.OutputFile = toolargs.ResolvePath(flags.OutputFile, workDir)
	for i, tp := range flags.Templates {
		flags.Templates[i] = toolargs.ResolvePath(tp, workDir)
	}
	if err := toolargs.ValidateOutputPath(ctx, flags.OutputFile); err != nil {
		return nil, fmt.Errorf("neutron output: %w", err)
	}

	stdin = toolargs.CacheStdin(stdin)
	targets, err := readNeutronTargets(ctx, flags.Inputs, flags.Input, flags.ListFile, stdin)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 && !flags.TemplateList {
		if toolargs.IsStreamInputPath(flags.ListFile, true) {
			return nil, nil
		}
		return nil, fmt.Errorf("neutron: no input targets")
	}
	if hostEngine == nil && localRT == nil {
		return nil, fmt.Errorf("neutron: engine is not available")
	}
	if flags.Concurrency <= 0 {
		return nil, fmt.Errorf("neutron: --concurrency must be greater than 0")
	}
	if flags.RateLimit < 0 {
		return nil, fmt.Errorf("neutron: --rate-limit cannot be negative")
	}

	loadedTemplates, err := loadNeutronTemplatePaths(ctx, flags.Templates, stdin, proxyURL)
	if err != nil {
		return nil, err
	}

	opts := options{
		Templates:           loadedTemplates,
		RestrictToTemplates: flags.RestrictTemplates || len(loadedTemplates) > 0,
		Fingers:             expandCSV(flags.Fingers),
		Tags:                expandCSV(append(flags.Tags, flags.Tag...)),
		ExcludeTags:         expandCSV(flags.ExcludeTags),
		Severities:          expandCSV(flags.Severity),
		ExcludeSeverities:   expandCSV(flags.ExcludeSeverity),
		IDs:                 expandCSV(flags.TemplateID),
		ExcludeIDs:          expandCSV(flags.ExcludeID),
		MaxPerFinger:        flags.MaxPerFinger,
		TemplateList:        flags.TemplateList,
	}
	if err := validateNeutronSeverities(opts.Severities, opts.ExcludeSeverities); err != nil {
		return nil, err
	}

	var selected []*templates.Template
	var execEngine *sdkneutron.Engine
	var closeExecEngine func()

	if localRT != nil {
		selected, err = selectLocalNeutronTemplates(ctx, localRT, opts)
		if err != nil {
			return nil, err
		}
	} else {
		var filtered bool
		selected, filtered = selectNeutronTemplates(hostEngine, hostIndex, opts)
		if len(selected) == 0 {
			if filtered {
				return nil, fmt.Errorf("neutron: no templates selected")
			}
			return nil, fmt.Errorf("neutron: no templates available")
		}
		execEngine = hostEngine
	}

	if flags.TemplateList {
		result, wErr := writeOrReturnNeutron(ctx, flags.OutputFile, renderTemplateList(selected, flags.JSON || flags.JSONL), stdout, stderr)
		if result != "" {
			fmt.Fprint(stdout, result)
		}
		return nil, wErr
	}

	if execEngine == nil {
		cfg := sdkneutron.NewConfig().WithProxy(proxyURL)
		if !opts.RestrictToTemplates {
			cfg = cfg.WithTemplates(selected)
		}
		eng, err := sdkneutron.NewEngine(cfg)
		if err != nil {
			return nil, fmt.Errorf("neutron: initialize engine: %w", err)
		}
		execEngine = eng
		closeExecEngine = func() { _ = eng.Close() }
		if !opts.RestrictToTemplates {
			selected = nonNilSortedTemplates(eng.Get())
			if len(selected) == 0 {
				closeExecEngine()
				return nil, fmt.Errorf("neutron: no templates available")
			}
		}
	}
	if closeExecEngine != nil {
		defer closeExecEngine()
	}

	if logger != nil {
		logger.Infof("neutron action=testing targets=%d templates=%d concurrency=%d rate_limit=%d", len(targets), len(selected), flags.Concurrency, flags.RateLimit)
	}
	summary := neutronSummary{Targets: len(targets), Templates: len(selected)}
	var sb strings.Builder
	jsonOutput := flags.JSON || flags.JSONL
	statsEnabled := (flags.Stats || !flags.NoStats) && !flags.NoStats
	results := make([]*sdktypes.TemplateResult, 0, len(targets)*len(selected))
	errSamples := truncate.NewSamples(neutronMaxErrorSamples, neutronMaxErrorSampleLen)

	for _, target := range targets {
		resultCh, err := neutronExecuteStream(ctx, execEngine, target, selected, flags.Concurrency, flags.RateLimit, flags.Debug)
		if err != nil {
			return nil, fmt.Errorf("neutron execute failed: %w", err)
		}
		for result := range resultCh {
			if result == nil {
				continue
			}
			summary.Executed++
			record := result.TemplateResult(target)
			if resultErr := result.Error(); resultErr != nil {
				summary.Errors++
				errSamples.Add(record.TemplateID + " " + target + ": " + resultErr.Error())
			}
			results = append(results, record)
			if record.Matched {
				summary.Matched++
				if onArtifact != nil {
					onArtifact(target, record)
				}
			}
			if shouldPrintNeutronResult(record, flags) {
				line := formatNeutronExecutionResult(record, result, jsonOutput)
				sb.WriteString(line)
				fmt.Fprint(stdout, line)
			}
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("neutron: %w", ctx.Err())
		}
	}

	if statsEnabled && !flags.Silent {
		line := fmt.Sprintf("[neutron] completed targets=%d templates=%d executed=%d matched=%d errors=%d",
			summary.Targets, summary.Templates, summary.Executed, summary.Matched, summary.Errors)
		if samples := errSamples.Items(); len(samples) > 0 {
			line += fmt.Sprintf(" error_samples=[%s]", strings.Join(samples, "; "))
		}
		line += "\n"
		if !jsonOutput {
			sb.WriteString(line)
			fmt.Fprint(stdout, line)
		} else if stderr != nil {
			fmt.Fprint(stderr, line)
		}
	}
	_, wErr := writeOrReturnNeutron(ctx, flags.OutputFile, sb.String(), stdout, stderr)
	return results, wErr
}

func selectLocalNeutronTemplates(ctx context.Context, rt *coretool.LocalRuntime, opts options) ([]*templates.Template, error) {
	if opts.RestrictToTemplates {
		var allowedByFinger map[string]struct{}
		if len(opts.Fingers) > 0 {
			reqBytes, err := json.Marshal(neutronFingerIDsReq{Fingers: opts.Fingers, MaxPerFinger: opts.MaxPerFinger})
			if err != nil {
				return nil, err
			}
			if raw, err := rt.Resource(ctx, "finger_ids:"+string(reqBytes)); err == nil && len(raw) > 0 {
				var ids []string
				if json.Unmarshal(raw, &ids) == nil {
					allowedByFinger = make(map[string]struct{}, len(ids))
					for _, id := range ids {
						allowedByFinger[id] = struct{}{}
					}
				}
			}
		}
		selected, filtered := selectNeutronTemplatesFrom(opts.Templates, allowedByFinger, opts)
		if filtered && len(selected) == 0 {
			return nil, fmt.Errorf("neutron: no templates selected")
		}
		if len(selected) == 0 {
			return nil, fmt.Errorf("neutron: no templates available")
		}
		return selected, nil
	}

	reqBytes, err := json.Marshal(neutronSelectReq{
		Fingers:           opts.Fingers,
		Tags:              opts.Tags,
		ExcludeTags:       opts.ExcludeTags,
		Severities:        opts.Severities,
		ExcludeSeverities: opts.ExcludeSeverities,
		IDs:               opts.IDs,
		ExcludeIDs:        opts.ExcludeIDs,
		MaxPerFinger:      opts.MaxPerFinger,
		TemplateList:      opts.TemplateList,
	})
	if err != nil {
		return nil, err
	}
	raw, err := rt.Resource(ctx, "select:"+string(reqBytes))
	if err != nil {
		return nil, err
	}
	var selected []*templates.Template
	if err := yaml.Unmarshal(raw, &selected); err != nil {
		return nil, fmt.Errorf("neutron: decode host templates: %w", err)
	}
	selected = nonNilSortedTemplates(selected)
	if len(selected) == 0 {
		return nil, fmt.Errorf("neutron: no templates selected")
	}
	return selected, nil
}

var neutronKnownFlags = map[string]struct{}{
	"-target": {}, "-input": {}, "-list": {}, "-templates": {}, "-id": {}, "-exclude-id": {},
	"-finger": {}, "-tags": {}, "-tag": {}, "-exclude-tags": {}, "-severity": {},
	"-exclude-severity": {}, "-max-per-finger": {}, "-concurrency": {}, "-rate-limit": {},
	"-timeout": {}, "-output": {}, "-json": {}, "-jsonl": {}, "-silent": {},
	"-stats": {}, "-no-stats": {}, "-match-only": {}, "-all": {}, "-template-list": {},
	"-restrict-templates": {},
	"-debug":              {},
}

var neutronFlagAliases = map[string]string{
	"-rl":    "-rate-limit",
	"-etags": "-exclude-tags",
	"-eid":   "-exclude-id",
	"-es":    "-exclude-severity",
	"-tl":    "-template-list",
}

func writeOrReturnNeutron(ctx context.Context, path, content string, stdout, stderr io.Writer) (string, error) {
	if path == "" || path == "-" || toolargs.IsStdoutPath(path) {
		return content, nil
	}
	if !toolargs.IsStreamInputPath(path, true) {
		path = filepath.Clean(path)
		if dir := filepath.Dir(path); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return "", fmt.Errorf("neutron output: create directory: %w", err)
			}
		}
	}
	w, err := toolargs.OpenOutput(ctx, path, false, stdout, stderr)
	if err != nil {
		return "", fmt.Errorf("neutron output: %w", err)
	}
	_, werr := io.WriteString(w, content)
	cerr := w.Close()
	if werr != nil {
		return "", fmt.Errorf("neutron output: %w", werr)
	}
	if cerr != nil {
		return "", fmt.Errorf("neutron output: %w", cerr)
	}
	return content, nil
}

func readNeutronTargets(ctx context.Context, inputs []string, input, listFile string, stdin io.Reader) ([]string, error) {
	var out []string
	out = appendNonEmpty(out, inputs...)
	out = appendNonEmpty(out, input)
	if listFile == "" {
		return out, nil
	}
	lines, err := toolargs.ReadTargetLines(ctx, listFile, stdin)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, err
		}
		return nil, fmt.Errorf("neutron: %w", err)
	}
	return append(out, lines...), nil
}

func loadNeutronTemplatePaths(ctx context.Context, paths []string, stdin io.Reader, proxyURL string) ([]*templates.Template, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	cfg := sdkneutron.NewConfig().WithProxy(proxyURL)
	engine, err := sdkneutron.NewEngine(cfg.WithTemplates([]*templates.Template{minimalCompilableTemplate()}))
	if err != nil {
		return nil, fmt.Errorf("neutron: initialize template loader: %w", err)
	}
	defer engine.Close()
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		loadPath := path
		if toolargs.IsStreamInputPath(path, true) {
			tmpPath, _, matErr := toolargs.MaterializeInputFile(ctx, path, stdin)
			if matErr != nil {
				if ctx != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, fmt.Errorf("neutron: load templates %s: %w", path, matErr)
			}
			defer os.Remove(tmpPath)
			loadPath = tmpPath
		}
		if err := engine.AddPocsFile(loadPath); err != nil {
			return nil, fmt.Errorf("neutron: load templates %s: %w", path, err)
		}
	}

	var loaded []*templates.Template
	for _, tmpl := range engine.Get() {
		if tmpl == nil || tmpl.Id == minimalTemplateID {
			continue
		}
		loaded = append(loaded, tmpl)
	}
	return nonNilSortedTemplates(loaded), nil
}

const minimalTemplateID = "__cyber_neutron_loader__"

func minimalCompilableTemplate() *templates.Template {
	return &templates.Template{
		Id: minimalTemplateID,
		Info: templates.Info{
			Name:     minimalTemplateID,
			Severity: "info",
		},
	}
}

func expandCSV(values []string) []string {
	var out []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func validateNeutronSeverities(groups ...[]string) error {
	valid := map[string]struct{}{
		"info": {}, "low": {}, "medium": {}, "high": {}, "critical": {}, "unknown": {},
	}
	for _, values := range groups {
		for _, value := range values {
			value = strings.ToLower(strings.TrimSpace(value))
			if value == "" {
				continue
			}
			if _, ok := valid[value]; !ok {
				return fmt.Errorf("neutron: invalid severity %q", value)
			}
		}
	}
	return nil
}

func shouldPrintNeutronResult(record *sdktypes.TemplateResult, flags neutronFlags) bool {
	if flags.AllResults {
		return true
	}
	if flags.MatchOnly || flags.Silent {
		return record.Matched
	}
	return record.Matched
}

type neutronJSONOutput struct {
	*sdktypes.TemplateResult
	Extracted        bool     `json:"extracted,omitempty"`
	Extracts         []string `json:"extracts,omitempty"`
	Error            string   `json:"error,omitempty"`
	ProtocolComplete bool     `json:"protocol_complete,omitempty"`
}

func formatNeutronExecutionResult(record *sdktypes.TemplateResult, exec *neutronExecutionItem, jsonOutput bool) string {
	if !jsonOutput {
		return formatNeutronResult(record, false)
	}
	payload := neutronJSONOutput{TemplateResult: record}
	if exec != nil {
		payload.Extracted = exec.Extracted
		payload.Extracts = exec.Extracts
		payload.ProtocolComplete = exec.ProtocolComplete
		if exec.Err != nil {
			payload.Error = exec.Err.Error()
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(data) + "\n"
}

func formatNeutronResult(record *sdktypes.TemplateResult, jsonOutput bool) string {
	if jsonOutput {
		data, err := json.Marshal(record)
		if err != nil {
			return ""
		}
		return string(data) + "\n"
	}

	status := "VULN"
	if !record.Matched {
		status = "MISS"
	}
	var b strings.Builder
	b.WriteString("[")
	b.WriteString(status)
	b.WriteString("] ")
	b.WriteString(record.Target)
	if record.TemplateID != "" {
		b.WriteString(" template=")
		b.WriteString(record.TemplateID)
	}
	if record.Severity != "" {
		b.WriteString(" severity=")
		b.WriteString(record.Severity)
	}
	if record.TemplateName != "" {
		b.WriteString(" name=")
		b.WriteString(strconv.Quote(record.TemplateName))
	}
	b.WriteByte('\n')
	return b.String()
}

func cleanTemplateTags(tmpl *templates.Template) []string {
	var tags []string
	for _, tag := range tmpl.GetTags() {
		tag = strings.TrimSpace(tag)
		if tag != "" {
			tags = append(tags, tag)
		}
	}
	return tags
}

// DebugFlagEnabled reports whether args enables neutron's --debug flag.
func DebugFlagEnabled(args []string) bool {
	normalized := toolargs.NormalizeFlags(args, neutronKnownFlags, neutronFlagAliases, neutronValueFlags)
	return toolargs.BoolFlagEnabledWith(normalized, map[string]bool{"--debug": true}, neutronValueFlags)
}

var neutronValueFlags = toolargs.GoFlagsValueFlags(&neutronFlags{})

func appendNonEmpty(parts []string, values ...string) []string {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" {
			parts = append(parts, v)
		}
	}
	return parts
}

func renderTemplateList(selected []*templates.Template, jsonOutput bool) string {
	var sb strings.Builder
	for _, tmpl := range selected {
		if tmpl == nil {
			continue
		}
		record := map[string]any{
			"template_id":   tmpl.Id,
			"template_name": tmpl.Info.Name,
			"severity":      tmpl.Info.Severity,
			"tags":          cleanTemplateTags(tmpl),
			"fingers":       append([]string(nil), tmpl.Fingers...),
		}
		if jsonOutput {
			data, err := json.Marshal(record)
			if err == nil {
				sb.Write(data)
				sb.WriteByte('\n')
			}
			continue
		}
		sb.WriteString(tmpl.Id)
		if tmpl.Info.Severity != "" {
			sb.WriteString(" [")
			sb.WriteString(tmpl.Info.Severity)
			sb.WriteString("]")
		}
		if tmpl.Info.Name != "" {
			sb.WriteString(" ")
			sb.WriteString(tmpl.Info.Name)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}
