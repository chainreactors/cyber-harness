package proton

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/chainreactors/neutron/operators"
	"github.com/chainreactors/neutron/protocols"
	"github.com/chainreactors/proton/proton/file"
	sdkproton "github.com/chainreactors/sdk/proton"
	goflags "github.com/jessevdk/go-flags"
)

type Command struct {
	toolargs.Base
	resourceProvider func(string) []byte
	excludePaths     []string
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

func (c *Command) WithResourceProvider(provider func(string) []byte) *Command {
	c.resourceProvider = provider
	return c
}

func (c *Command) Name() string { return "proton" }

func (c *Command) Usage() string {
	return `proton - sensitive information scanner (nuclei-style)
Usage: proton -i <path> [options]
       <command> | proton [options]

Input:
  -i, --input        Target file or directory to scan
  -l, --list         File containing targets, one per line
  -e, --expression   Regex pattern to search directly (can specify multiple)
      --ext          File extensions for -e mode (.go,.py)

Templates:
  -t, --templates    Template file or directory (can specify multiple)
  -c, --category     Builtin categories: keys, spray, all (default: keys)
      --id           Filter rules by ID (can specify multiple)
      --exclude-id   Exclude rules by ID
      --tags         Filter rules by tag (can specify multiple)
      --exclude-tags Exclude rules by tag
  -s, --severity     Filter severity: critical,high,medium,low,info
      --exclude-severity  Exclude severity
      --template-list     List selected rules and exit

Output:
  -o, --output       Write output to file
  -j, --json         JSON Lines output
      --stats        Include final scan statistics (default)
      --no-stats     Disable final scan statistics
      --silent       Only output findings, no stats

Scan control:
      --bin          Include binary files (default: text-only)
      --timeout      Overall timeout in seconds
      --debug        Enable debug logging

Pipe usage:
  curl -s http://target/api | proton
  cat config.yaml | proton -e "password|secret|token"
  spray -u http://target | proton --tags spray

Examples:
  proton -i /path/to/project
  proton -i . -s high
  proton -l paths.txt -c keys,spray
  proton -i . --tags cloud --exclude-id ip-with-port
  proton -i . -e "AKIA[0-9A-Z]{16}"
  proton -t ./custom-rules -i .
  proton --template-list -c keys`
}

type protonFlags struct {
	// Input
	Input       string   `short:"i" long:"input" description:"target file or directory"`
	ListFile    string   `short:"l" long:"list" description:"file containing targets, one per line"`
	Expressions []string `short:"e" long:"expression" description:"regex pattern to search"`
	ExtFilter   string   `long:"ext" description:"file extensions for -e mode (.go,.py)"`

	// Template selection (aligned with neutron)
	Templates       []string `short:"t" long:"templates" description:"template file or directory"`
	Categories      []string `short:"c" long:"category" description:"builtin categories" default:"keys"`
	TemplateIDs     []string `long:"id" description:"filter rules by ID"`
	ExcludeIDs      []string `long:"exclude-id" description:"exclude rules by ID"`
	Tags            []string `long:"tags" description:"filter rules by tag"`
	ExcludeTags     []string `long:"exclude-tags" description:"exclude rules by tag"`
	Severity        []string `short:"s" long:"severity" description:"filter severity"`
	ExcludeSeverity []string `long:"exclude-severity" description:"exclude severity"`
	TemplateList    bool     `long:"template-list" description:"list selected rules and exit"`

	// Output (aligned with neutron)
	OutputFile string `short:"o" long:"output" description:"write output to file"`
	JSON       bool   `short:"j" long:"json" description:"JSON Lines output"`
	Stats      bool   `long:"stats" description:"include final scan statistics"`
	NoStats    bool   `long:"no-stats" description:"disable final scan statistics"`
	Silent     bool   `long:"silent" description:"only output findings, no stats"`

	// Scan control
	Bin     bool `long:"bin" description:"include binary files"`
	Timeout int  `long:"timeout" description:"overall timeout in seconds"`
	Debug   bool `long:"debug" description:"enable debug logging"`
}

func (c *Command) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("proton", &err)
	if sess := coretool.LocalSessionFromContext(ctx); sess != nil && sess.Supports("proton") {
		return nil, sess.RunLocal(ctx, coretool.LocalSpec{
			Command:      "proton",
			Args:         execution.Args,
			ExcludePaths: c.excludePaths,
			Resource:     protonResourceHandler(c.resourceProvider),
			OnArtifact:   c.LocalArtifactHandler(),
		})
	}
	workDir := c.ExecutionDir(ctx, execution.Dir)
	return nil, runProton(ctx, execution.Args, workDir, execution.Stdin, execution.Stdout, execution.Stderr, c.resourceProvider, c.excludePaths, c.Logger, func(target string, f *file.Finding) {
		c.EmitArtifactCtx(ctx, "proton", toolpb.ArtifactKindVuln, target, f)
	})
}

// RunLocal executes proton natively inside the shim OS subprocess with native
// stdin/stdout/stderr, CWD, and host-served rule resources + artifact forwarding.
func RunLocal(ctx context.Context, rt *coretool.LocalRuntime) error {
	workDir, _ := os.Getwd()
	logger := telemetry.NopLogger()
	if DebugFlagEnabled(rt.Args) {
		logger = telemetry.NewLogger(telemetry.LogConfig{Debug: true, Output: os.Stderr})
	}
	provider := func(name string) []byte {
		data, err := rt.Resource(ctx, name)
		if err != nil {
			return nil
		}
		return data
	}
	return runProton(ctx, rt.Args, workDir, os.Stdin, os.Stdout, os.Stderr, provider, rt.ExcludePaths, logger, func(target string, f *file.Finding) {
		toolargs.EmitLocalArtifact(rt, "proton", toolpb.ArtifactKindVuln, target, f)
	})
}

func protonResourceHandler(provider func(string) []byte) func(context.Context, string) ([]byte, error) {
	return func(_ context.Context, name string) ([]byte, error) {
		if provider == nil {
			return nil, coretool.ErrLocalResourceNotFound
		}
		data := provider(name)
		if len(data) == 0 {
			return nil, coretool.ErrLocalResourceNotFound
		}
		return data, nil
	}
}

func isCharDevice(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func runProton(
	ctx context.Context,
	rawArgs []string,
	workDir string,
	rawStdin io.Reader,
	stdout, stderr io.Writer,
	resourceProvider func(string) []byte,
	excludePaths []string,
	logger telemetry.Logger,
	onArtifact func(target string, f *file.Finding),
) error {
	args := toolargs.NormalizeFlags(rawArgs, protonKnownFlags, protonFlagAliases, protonValueFlags)
	var flags protonFlags
	parser := goflags.NewParser(&flags, goflags.Default&^goflags.PrintErrors)
	remaining, err := parser.ParseArgs(args)
	if err != nil {
		if flagsErr, ok := err.(*goflags.Error); ok && flagsErr.Type == goflags.ErrHelp {
			fmt.Fprint(stdout, (&Command{}).Usage()+"\n")
			return nil
		}
		return fmt.Errorf("proton: %w", err)
	}

	if flags.Debug && logger != nil {
		restoreDebug := telemetry.ActivateDebug(logger)
		defer restoreDebug()
		logger.Debugf("proton debug enabled")
	}
	if flags.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(flags.Timeout)*time.Second)
		defer cancel()
	}

	flags.Input = toolargs.ResolvePath(flags.Input, workDir)
	flags.ListFile = toolargs.ResolvePath(flags.ListFile, workDir)
	flags.OutputFile = toolargs.ResolvePath(flags.OutputFile, workDir)
	if err := toolargs.ValidateOutputPath(ctx, flags.OutputFile); err != nil {
		return fmt.Errorf("proton: %w", err)
	}

	implicitStdinAllowed := rawStdin != nil && !isCharDevice(rawStdin)
	stdin := toolargs.CacheStdin(rawStdin)
	var tempFiles []string
	defer func() {
		for _, p := range tempFiles {
			_ = os.Remove(p)
		}
	}()
	templatePaths := make([]string, 0, len(flags.Templates))
	for _, tp := range flags.Templates {
		tp = toolargs.ResolvePath(tp, workDir)
		if toolargs.IsStreamInputPath(tp, true) {
			tmpPath, _, matErr := toolargs.MaterializeInputFile(ctx, tp, stdin)
			if matErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("proton: template %s: %w", tp, matErr)
			}
			tempFiles = append(tempFiles, tmpPath)
			tp = tmpPath
		} else if _, statErr := os.Stat(tp); errors.Is(statErr, fs.ErrNotExist) {
			return fmt.Errorf("proton: template path %s does not exist (-t expects a rule file or directory)", tp)
		}
		templatePaths = append(templatePaths, tp)
	}
	categories := expandProtonCategories(flags.Categories)

	// --- Build engine via SDK (template loading + filtering) ---
	cfg := sdkproton.NewConfig().
		WithTextOnly(!flags.Bin).
		WithCategories(categories...).
		WithTemplatePaths(templatePaths...).
		WithTags(flags.Tags...).
		WithExcludeTags(flags.ExcludeTags...).
		WithIDs(flags.TemplateIDs...).
		WithExcludeIDs(flags.ExcludeIDs...)

	if resourceProvider != nil {
		cfg.WithResourceProvider(resourceProvider)
	}

	if len(flags.Expressions) > 0 {
		rule, exprErr := buildExpressionRule(flags.Expressions, flags.ExtFilter, !flags.Bin)
		if exprErr != nil {
			return fmt.Errorf("proton: %w", exprErr)
		}
		cfg.WithRules(rule)
	}

	engine, engineErr := sdkproton.NewEngine(cfg)
	if engineErr != nil {
		return fmt.Errorf("proton: %w", engineErr)
	}
	scanner := engine.Scanner()
	if scanner == nil || len(scanner.Groups) == 0 {
		return fmt.Errorf("proton: no rules loaded (builtin categories: keys, spray, all; check -c, -t, or -e flags)")
	}

	// --- Template list mode ---
	if flags.TemplateList {
		return renderProtonTemplateList(stdout, scanner, flags.JSON)
	}

	// --- Resolve inputs ---
	inputs, err := readInputs(ctx, flags.Input, flags.ListFile, remaining, stdin, workDir)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("proton: %w", err)
	}
	if len(inputs) == 0 && flags.ListFile == "" && implicitStdinAllowed {
		stdinPath, stdinBytes, stdinErr := toolargs.MaterializeInputFile(ctx, "-", stdin)
		if stdinErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("proton: read stdin: %w", stdinErr)
		}
		tempFiles = append(tempFiles, stdinPath)
		if stdinBytes > 0 {
			inputs = append(inputs, stdinPath)
		}
	}
	if len(inputs) == 0 && flags.ListFile != "" && toolargs.IsStreamInputPath(flags.ListFile, true) {
		return nil
	}
	if len(inputs) == 0 && len(flags.Expressions) == 0 {
		return fmt.Errorf("proton: target required (-i <path>, -l <file>, -e <regex>, or pipe: <cmd> | proton)")
	}
	if len(inputs) == 0 && flags.ListFile != "" {
		return nil
	}
	if len(inputs) == 0 {
		if workDir != "" {
			inputs = []string{workDir}
		} else {
			inputs = []string{"."}
		}
	}

	// Materialize explicit stream inputs (-i -, -i /dev/stdin, -i <(cmd), etc.)
	// once into seekable temp files so every scanner group reads the full input.
	var stdinMaterialized string
	for i, input := range inputs {
		if !toolargs.IsStreamInputPath(input, true) {
			continue
		}
		if toolargs.IsStdinPath(input) && stdinMaterialized != "" {
			inputs[i] = stdinMaterialized
			continue
		}
		tmpPath, _, matErr := toolargs.MaterializeInputFile(ctx, input, stdin)
		if matErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("proton: input %s: %w", input, matErr)
		}
		tempFiles = append(tempFiles, tmpPath)
		if toolargs.IsStdinPath(input) {
			stdinMaterialized = tmpPath
		}
		inputs[i] = tmpPath
	}

	// --- Scan ---
	sevFilter := buildSeverityFilter(flags.Severity, flags.ExcludeSeverity)
	var seen sync.Map
	var findingCount, extractCount int64

	var fileOut io.WriteCloser
	if flags.OutputFile != "" && flags.OutputFile != "-" && !toolargs.IsStdoutPath(flags.OutputFile) {
		f, fErr := toolargs.OpenOutput(ctx, flags.OutputFile, false, stdout, stderr)
		if fErr != nil {
			return fmt.Errorf("proton: %w", fErr)
		}
		fileOut = f
	}
	closeFileOut := func() error {
		if fileOut == nil {
			return nil
		}
		f := fileOut
		fileOut = nil
		return f.Close()
	}
	defer func() { _ = closeFileOut() }()

	var outMu sync.Mutex
	var fileOutErr error
	callback := func(uf file.Finding) {
		if !sevFilter.allow(uf.Severity) {
			return
		}
		key := uf.TemplateID + "|" + uf.FilePath
		if _, loaded := seen.LoadOrStore(key, true); loaded {
			return
		}
		atomic.AddInt64(&findingCount, 1)
		if uf.Class == "extract" {
			atomic.AddInt64(&extractCount, 1)
		}
		if onArtifact != nil {
			onArtifact(uf.FilePath, &uf)
		}
		outMu.Lock()
		_ = writeFinding(stdout, uf, flags.JSON, inputs[0])
		if fileOut != nil && fileOutErr == nil {
			if werr := writeFinding(fileOut, uf, flags.JSON, inputs[0]); werr != nil {
				fileOutErr = werr
			}
		}
		outMu.Unlock()
	}

	if logger != nil {
		logger.Infof("proton action=scanning targets=%d rules=%d", len(inputs), scanner.Stats.Rules)
	}

	for _, input := range inputs {
		if excludedPath(input, excludePaths) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, statErr := os.Stat(input)
		if statErr != nil {
			return fmt.Errorf("proton: input %s: %w", input, statErr)
		}
		if info.IsDir() {
			if err := walkAndScan(ctx, stderr, scanner, input, callback, excludePaths...); err != nil {
				return err
			}
		} else {
			scanSingleFile(scanner, input, callback)
		}
	}

	closeErr := closeFileOut()
	if fileOutErr != nil {
		return fmt.Errorf("proton: write output %s: %w", flags.OutputFile, fileOutErr)
	}
	if closeErr != nil {
		return fmt.Errorf("proton: close output %s: %w", flags.OutputFile, closeErr)
	}

	// --- Summary ---
	statsEnabled := flags.Stats || (!flags.NoStats && !flags.Silent && !flags.JSON)
	if statsEnabled {
		count := atomic.LoadInt64(&findingCount)
		fileCount := atomic.LoadInt64(&scanner.Stats.Files)
		ruleCount := scanner.Stats.Rules
		ec := atomic.LoadInt64(&extractCount)
		if count > 0 {
			fmt.Fprintf(stdout, "\n[proton] %d findings (extract: %d, match: %d) | %d rules | %d files\n",
				count, ec, count-ec, ruleCount, fileCount)
		} else {
			fmt.Fprintf(stdout, "[proton] no findings | %d rules | %d files\n", ruleCount, fileCount)
		}
	}
	return nil
}

// --- template list ---

func renderProtonTemplateList(writer io.Writer, scanner *file.Scanner, jsonOutput bool) error {
	var sb strings.Builder
	count := 0
	for _, group := range scanner.Groups {
		for _, ref := range group.Templates() {
			count++
			if jsonOutput {
				data, _ := json.Marshal(map[string]string{
					"id":       ref.ID,
					"name":     ref.Name,
					"severity": ref.Severity,
				})
				sb.Write(data)
				sb.WriteByte('\n')
				continue
			}
			sb.WriteString(ref.ID)
			if ref.Severity != "" {
				sb.WriteString(" [")
				sb.WriteString(ref.Severity)
				sb.WriteString("]")
			}
			if ref.Name != "" {
				sb.WriteString(" ")
				sb.WriteString(ref.Name)
			}
			sb.WriteByte('\n')
		}
	}
	fmt.Fprint(writer, sb.String())
	if !jsonOutput {
		fmt.Fprintf(writer, "\nTotal: %d rules\n", count)
	}
	return nil
}

// --- path resolution (same pattern as neutron) ---

func readInputs(ctx context.Context, input, listFile string, remaining []string, stdin io.Reader, workDir string) ([]string, error) {
	var out []string
	if input != "" {
		out = append(out, input)
	}
	for _, r := range remaining {
		r = strings.TrimSpace(r)
		if r != "" {
			out = append(out, toolargs.ResolvePath(r, workDir))
		}
	}
	if listFile == "" {
		return out, nil
	}
	lines, err := toolargs.ReadTargetLines(ctx, listFile, stdin)
	if err != nil {
		return nil, err
	}
	for _, line := range lines {
		out = append(out, toolargs.ResolvePath(line, workDir))
	}
	return out, nil
}

// DebugFlagEnabled reports whether args enables proton's --debug flag.
func DebugFlagEnabled(args []string) bool {
	normalized := toolargs.NormalizeFlags(args, protonKnownFlags, protonFlagAliases, protonValueFlags)
	return toolargs.BoolFlagEnabledWith(normalized, map[string]bool{"--debug": true}, protonValueFlags)
}

var protonValueFlags = toolargs.GoFlagsValueFlags(&protonFlags{})

// --- output ---

// jsonFinding is proton's nuclei-style JSON contract. It deliberately uses
// hyphenated keys (template-id/template-name) rather than marshaling
// file.Finding directly, which would leak the internal parsers.FindingResult
// tags (template_id/template_name) and break consumers expecting nuclei output.
type jsonFinding struct {
	TemplateID   string   `json:"template-id"`
	TemplateName string   `json:"template-name,omitempty"`
	Severity     string   `json:"severity,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	Matched      bool     `json:"matched"`
	Extracted    bool     `json:"extracted"`
	Class        string   `json:"class,omitempty"`
	File         string   `json:"file,omitempty"`
	Events       any      `json:"events,omitempty"`
}

func writeFinding(w interface{ Write([]byte) (int, error) }, f file.Finding, jsonMode bool, baseDir string) error {
	if jsonMode {
		data, _ := json.Marshal(jsonFinding{
			TemplateID:   f.TemplateID,
			TemplateName: f.TemplateName,
			Severity:     f.Severity,
			Tags:         f.Tags,
			Matched:      f.Matched,
			Extracted:    f.Extracted,
			Class:        f.Class,
			File:         f.FilePath,
			Events:       f.Events,
		})
		_, err := fmt.Fprintln(w, string(data))
		return err
	}
	relPath := f.FilePath
	if r, err := filepath.Rel(baseDir, f.FilePath); err == nil {
		relPath = r
	}
	if _, err := fmt.Fprintf(w, "[%s] [%s] [%s] [%s] %s\n", f.TemplateName, f.Severity, f.Class, f.TemplateID, relPath); err != nil {
		return err
	}
	for _, ev := range f.Events {
		val := truncate(ev.Value, 200)
		if ev.Name != "" {
			if _, err := fmt.Fprintf(w, "   [%s:%s] [L%d] %s\n", ev.Type, ev.Name, ev.Line, val); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(w, "   [%s] [L%d] %s\n", ev.Type, ev.Line, val); err != nil {
				return err
			}
		}
	}
	return nil
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) > max {
		return string(runes[:max]) + "..."
	}
	return s
}

// --- scanning ---

func scanSingleFile(scanner *file.Scanner, path string, callback func(file.Finding)) {
	for _, group := range scanner.Groups {
		contents := scanner.ReadFile(path, group)
		for _, c := range contents {
			findings := scanner.FindAll(c.Data, c.Label, group)
			for _, f := range findings {
				atomic.AddInt64(&scanner.Stats.Findings, 1)
				callback(f)
			}
		}
	}
}

func walkAndScan(ctx context.Context, stderr io.Writer, scanner *file.Scanner, target string, callback func(file.Finding), excludes ...string) error {
	numWorkers := runtime.NumCPU()
	if numWorkers > 8 {
		numWorkers = 8
	}
	type job struct {
		path  string
		group *file.ScanGroup
	}
	jobCh := make(chan job, numWorkers*256)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for range numWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobCh {
				if ctx.Err() != nil {
					return
				}
				contents := scanner.ReadFile(j.path, j.group)
				for _, c := range contents {
					findings := scanner.FindAll(c.Data, c.Label, j.group)
					if len(findings) > 0 {
						atomic.AddInt64(&scanner.Stats.Findings, int64(len(findings)))
						mu.Lock()
						for _, f := range findings {
							callback(f)
						}
						mu.Unlock()
					}
				}
			}
		}()
	}

	walkErr := filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if excludedPath(path, excludes) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if file.ShouldSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if file.ShouldSkipFile(d.Name()) {
			return nil
		}
		ext := filepath.Ext(path)
		if file.ShouldDenyExt(ext) {
			return nil
		}
		for _, group := range scanner.Groups {
			if !group.MatchesFile(path, ext) {
				continue
			}
			select {
			case jobCh <- job{path: path, group: group}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	close(jobCh)
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return walkErr
}

// --- helpers ---

type severityFilter struct {
	include map[string]bool
	exclude map[string]bool
}

func buildSeverityFilter(include, exclude []string) severityFilter {
	return severityFilter{
		include: toSet(include),
		exclude: toSet(exclude),
	}
}

func (f severityFilter) allow(sev string) bool {
	s := strings.ToLower(sev)
	if len(f.exclude) > 0 && f.exclude[s] {
		return false
	}
	if len(f.include) > 0 {
		return f.include[s]
	}
	return true
}

var protonBuiltinCategories = []string{"keys", "spray"}

func expandProtonCategories(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(protonBuiltinCategories))
	out := make([]string, 0, len(raw))
	add := func(cat string) {
		if _, dup := seen[cat]; dup {
			return
		}
		seen[cat] = struct{}{}
		out = append(out, cat)
	}
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			cat := strings.TrimSpace(strings.ToLower(part))
			if cat == "" {
				continue
			}
			if cat == "all" {
				for _, builtin := range protonBuiltinCategories {
					add(builtin)
				}
				continue
			}
			add(cat)
		}
	}
	return out
}

func toSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	m := make(map[string]bool)
	for _, item := range items {
		for _, s := range strings.Split(item, ",") {
			s = strings.TrimSpace(strings.ToLower(s))
			if s != "" {
				m[s] = true
			}
		}
	}
	return m
}

func buildExpressionRule(expressions []string, extFilter string, textOnly bool) (sdkproton.Rule, error) {
	execOpts := &protocols.ExecuterOptions{
		Options: &protocols.Options{TextOnly: textOnly},
	}
	exts := []string{"all"}
	if extFilter != "" {
		exts = nil
		for _, ext := range strings.Split(extFilter, ",") {
			ext = strings.TrimSpace(ext)
			if ext != "" {
				if !strings.HasPrefix(ext, ".") {
					ext = "." + ext
				}
				exts = append(exts, ext)
			}
		}
	}
	req := &file.Request{Extensions: exts}
	var extractors []*operators.Extractor
	for _, expr := range expressions {
		extractors = append(extractors, &operators.Extractor{
			Type:  "regex",
			Regex: []string{expr},
		})
	}
	req.Extractors = extractors
	if err := req.Compile(execOpts); err != nil {
		return sdkproton.Rule{}, fmt.Errorf("compile expression: %w", err)
	}
	return sdkproton.Rule{
		ID: "expression", Name: "Expression",
		Severity: "info", Requests: []*file.Request{req},
	}, nil
}

var protonFlagAliases = map[string]string{
	"-etags": "-exclude-tags",
	"-eid":   "-exclude-id",
	"-es":    "-exclude-severity",
	"-tl":    "-template-list",
}

var protonKnownFlags = map[string]struct{}{
	"-input": {}, "-list": {}, "-expression": {}, "-ext": {},
	"-templates": {}, "-category": {}, "-id": {}, "-exclude-id": {},
	"-tags": {}, "-exclude-tags": {}, "-severity": {}, "-exclude-severity": {},
	"-template-list": {}, "-output": {}, "-json": {},
	"-stats": {}, "-no-stats": {}, "-silent": {},
	"-bin": {}, "-timeout": {}, "-debug": {},
}

func excludedPath(path string, excludes []string) bool {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	for _, exclude := range excludes {
		base, err := filepath.Abs(exclude)
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(base, absolute)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
