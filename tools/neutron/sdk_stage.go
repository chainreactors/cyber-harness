package neutron

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chainreactors/cyber/core/telemetry"
	scanengine "github.com/chainreactors/cyber/tools/scan/engine"
	"github.com/chainreactors/neutron/common"
	"github.com/chainreactors/neutron/operators"
	"github.com/chainreactors/neutron/protocols"
	"github.com/chainreactors/neutron/templates"
	sdkneutron "github.com/chainreactors/sdk/neutron"
	"github.com/chainreactors/sdk/pkg/association"
	sdktypes "github.com/chainreactors/sdk/pkg/types"
)

type options struct {
	Templates           []*templates.Template
	RestrictToTemplates bool
	Fingers             []string
	Tags                []string
	ExcludeTags         []string
	Severities          []string
	ExcludeSeverities   []string
	IDs                 []string
	ExcludeIDs          []string
	MaxPerFinger        int
	TemplateList        bool
}

type neutronExecutionItem struct {
	Template         *templates.Template
	OperatorResult   *operators.Result
	Request          string
	Response         string
	Extracted        bool
	Extracts         []string
	ProtocolComplete bool
	Err              error
}

func (r *neutronExecutionItem) Error() error {
	if r == nil {
		return nil
	}
	return r.Err
}

func (r *neutronExecutionItem) Matched() bool {
	return r != nil && r.Err == nil && r.OperatorResult != nil && r.OperatorResult.Matched
}

func (r *neutronExecutionItem) TemplateResult(target string) *sdktypes.TemplateResult {
	if r == nil {
		return nil
	}
	tr := &sdktypes.TemplateResult{
		Target:   target,
		Matched:  r.Matched(),
		Request:  r.Request,
		Response: r.Response,
	}
	if tmpl := r.Template; tmpl != nil {
		tr.TemplateID = tmpl.Id
		tr.TemplateName = tmpl.Info.Name
		tr.Severity = tmpl.Info.Severity
		tr.Description = tmpl.Info.Description
		tr.References = tmpl.Info.Reference
		tr.Tags = tmpl.Info.Tags
		tr.Classification = tmpl.Info.Classification
	}
	if op := r.OperatorResult; op != nil {
		tr.Events = op.Events
		tr.PayloadValues = op.PayloadValues
		if op.Request != "" {
			tr.Request = op.Request
		}
		if op.Response != "" {
			tr.Response = op.Response
		}
	}
	return tr
}

func neutronExecuteStream(ctx context.Context, engine *sdkneutron.Engine, target string, selected []*templates.Template, concurrency, rateLimit int, debug bool) (<-chan *neutronExecutionItem, error) {
	if engine == nil {
		return nil, errors.New("neutron engine is not available")
	}
	if strings.TrimSpace(target) == "" {
		return nil, errors.New("target cannot be empty")
	}

	if debug {
		common.NeutronLog = telemetry.EnableLogsDebug()
	} else {
		common.NeutronLog = telemetry.GlobalLogs()
	}
	if len(selected) == 0 {
		out := make(chan *neutronExecutionItem)
		close(out)
		return out, nil
	}

	if concurrency > 1 {
		return neutronExecuteTemplatesConcurrent(ctx, engine, target, selected, concurrency, rateLimit), nil
	}

	if cap := engine.Capacity(); cap != nil {
		if err := cap.Acquire(ctx, 1); err != nil {
			return nil, err
		}
	}

	out := make(chan *neutronExecutionItem)
	go func() {
		defer telemetry.SDKGoRecover("neutron")
		defer close(out)
		if cap := engine.Capacity(); cap != nil {
			defer cap.Release(1)
		}
		for _, tmpl := range selected {
			if ctx.Err() != nil {
				return
			}
			item := executeTracedTemplate(ctx, tmpl, target)
			if item == nil {
				continue
			}
			scanengine.ObserveNeutronTemplate(ctx, target, item.Template, item.Matched(), item.Err)
			select {
			case out <- item:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func neutronExecuteTemplatesConcurrent(ctx context.Context, engine *sdkneutron.Engine, target string, selected []*templates.Template, concurrency, rateLimit int) <-chan *neutronExecutionItem {
	if concurrency <= 0 {
		concurrency = 1
	}
	if concurrency > len(selected) {
		concurrency = len(selected)
	}
	out := make(chan *neutronExecutionItem)
	jobs := make(chan *templates.Template)

	var limiter <-chan time.Time
	var ticker *time.Ticker
	if rateLimit > 0 {
		interval := time.Second / time.Duration(rateLimit)
		if interval <= 0 {
			interval = time.Nanosecond
		}
		ticker = time.NewTicker(interval)
		limiter = ticker.C
	}

	go func() {
		defer close(out)
		if ticker != nil {
			defer ticker.Stop()
		}

		var wg sync.WaitGroup
		wg.Add(concurrency)
		for i := 0; i < concurrency; i++ {
			go func() {
				defer telemetry.SDKGoRecover("neutron")
				defer wg.Done()
				for tmpl := range jobs {
					if limiter != nil {
						select {
						case <-limiter:
						case <-ctx.Done():
							return
						}
					}
					if cap := engine.Capacity(); cap != nil {
						if err := cap.Acquire(ctx, 1); err != nil {
							return
						}
					}
					item := executeTracedTemplate(ctx, tmpl, target)
					if cap := engine.Capacity(); cap != nil {
						cap.Release(1)
					}
					if item == nil {
						continue
					}
					scanengine.ObserveNeutronTemplate(ctx, target, item.Template, item.Matched(), item.Err)
					select {
					case out <- item:
					case <-ctx.Done():
						return
					}
				}
			}()
		}

		for _, tmpl := range selected {
			select {
			case jobs <- tmpl:
			case <-ctx.Done():
				close(jobs)
				wg.Wait()
				return
			}
		}
		close(jobs)
		wg.Wait()
	}()
	return out
}

func executeTracedTemplate(ctx context.Context, tmpl *templates.Template, target string) *neutronExecutionItem {
	if tmpl == nil {
		return nil
	}
	if tmpl.Executor == nil {
		if err := tmpl.Compile(nil); err != nil {
			return &neutronExecutionItem{Template: tmpl, Err: err}
		}
	}
	if execOpts := tmpl.Executor.Options(); execOpts != nil && execOpts.Options != nil && execOpts.Options.Opsec && tmpl.Opsec {
		return nil
	}
	scanCtx := protocols.NewScanContext(target, nil)
	scanCtx.Context = ctx
	scanCtx.TraceAll = true

	var (
		lastRequest        string
		lastResponse       string
		lastProbeErr       string
		completedCallbacks int
	)
	scanCtx.OnResult = func(ev *protocols.InternalWrappedEvent) {
		if ev == nil {
			return
		}
		opHit := ev.OperatorsResult != nil && (ev.OperatorsResult.Matched || ev.OperatorsResult.Extracted)
		if !opHit && ev.InternalEvent != nil {
			if probeStatus, hasProbeStatus := ev.InternalEvent["probe_status"].(bool); hasProbeStatus && !probeStatus {
				if errText := eventStringValue(ev.InternalEvent["error"]); errText != "" {
					lastProbeErr = errText
				}
				return
			}
		}
		completedCallbacks++
		if ev.InternalEvent != nil {
			if reqText := eventStringValue(ev.InternalEvent["request"]); reqText != "" {
				lastRequest = reqText
			}
			if respText := eventStringValue(ev.InternalEvent["response"]); respText != "" {
				lastResponse = respText
			}
		}
	}

	opResult, execErr := executeTemplateExecutorSafely(tmpl, scanCtx)
	if errors.Is(execErr, protocols.OpsecError) {
		return nil
	}
	matched := execErr == nil && opResult != nil && opResult.Matched
	var extracts []string
	extracted := false
	if execErr == nil && opResult != nil {
		extracts = opResult.OutputExtracts()
		extracted = opResult.Extracted || len(extracts) > 0
	}
	nonHTTP := isNonHTTPTemplate(tmpl)
	if execErr == nil && !matched && !extracted && completedCallbacks == 0 {
		if lastProbeErr != "" {
			execErr = errors.New(lastProbeErr)
		} else if nonHTTP {
			execErr = errors.New("network probe completed zero exchanges")
		}
	}

	reqText := lastRequest
	respText := lastResponse
	if opResult != nil {
		if opResult.Request != "" {
			reqText = opResult.Request
		}
		if opResult.Response != "" {
			respText = opResult.Response
		}
	}

	return &neutronExecutionItem{
		Template:         tmpl,
		OperatorResult:   opResult,
		Request:          reqText,
		Response:         respText,
		Extracted:        extracted,
		Extracts:         extracts,
		ProtocolComplete: nonHTTP && execErr == nil && completedCallbacks > 0,
		Err:              execErr,
	}
}

func executeTemplateExecutorSafely(tmpl *templates.Template, scanCtx *protocols.ScanContext) (result *operators.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			result = nil
			err = fmt.Errorf("template execution panic: %v", r)
		}
	}()
	return tmpl.Executor.Execute(scanCtx)
}

func isNonHTTPTemplate(tmpl *templates.Template) bool {
	if tmpl == nil || len(tmpl.GetRequests()) > 0 {
		return false
	}
	return len(tmpl.RequestsNetwork) > 0 || len(tmpl.RequestsTCP) > 0 || len(tmpl.RequestsUDP) > 0 || len(tmpl.RequestsSSL) > 0 || len(tmpl.RequestsTLS) > 0
}

func eventStringValue(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	default:
		return ""
	}
}

func selectNeutronTemplates(engine *sdkneutron.Engine, index *association.Index, opts options) ([]*templates.Template, bool) {
	if engine == nil {
		if len(opts.Templates) == 0 && !opts.RestrictToTemplates && len(opts.Fingers) == 0 && len(opts.Tags) == 0 &&
			len(opts.ExcludeTags) == 0 && len(opts.Severities) == 0 && len(opts.ExcludeSeverities) == 0 &&
			len(opts.IDs) == 0 && len(opts.ExcludeIDs) == 0 {
			return nil, false
		}
		return nil, true
	}
	base := engine.Get()
	if opts.RestrictToTemplates {
		base = opts.Templates
	} else if len(opts.Templates) > 0 {
		base = append(append([]*templates.Template(nil), base...), opts.Templates...)
	}
	var allowedByFinger map[string]struct{}
	if len(opts.Fingers) > 0 {
		allowedByFinger = scanengine.FingerAllowedIDs(index, opts.Fingers, opts.MaxPerFinger)
	}
	return selectNeutronTemplatesFrom(base, allowedByFinger, opts)
}

func selectNeutronTemplatesFrom(base []*templates.Template, allowedByFinger map[string]struct{}, opts options) ([]*templates.Template, bool) {
	hasFingerFilter := len(opts.Fingers) > 0
	hasTagFilter := len(opts.Tags) > 0
	hasExcludeTagFilter := len(opts.ExcludeTags) > 0
	hasSeverityFilter := len(opts.Severities) > 0
	hasExcludeSeverityFilter := len(opts.ExcludeSeverities) > 0
	hasIDFilter := len(opts.IDs) > 0
	hasExcludeIDFilter := len(opts.ExcludeIDs) > 0
	hasExplicitTemplates := len(opts.Templates) > 0 || opts.RestrictToTemplates
	filtered := hasExplicitTemplates || hasFingerFilter || hasTagFilter || hasExcludeTagFilter || hasSeverityFilter || hasExcludeSeverityFilter || hasIDFilter || hasExcludeIDFilter
	allowedFingers := stringSet(opts.Fingers)

	allowedTags := stringSet(opts.Tags)
	excludedTags := stringSet(opts.ExcludeTags)
	allowedSeverities := stringSet(opts.Severities)
	excludedSeverities := stringSet(opts.ExcludeSeverities)
	allowedIDs := stringSet(opts.IDs)
	excludedIDs := stringSet(opts.ExcludeIDs)

	selected := make([]*templates.Template, 0, len(base))
	seen := make(map[string]struct{}, len(base))
	skippedFingerBound := false
	for _, tmpl := range base {
		if tmpl == nil {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(tmpl.Id))
		if hasFingerFilter {
			if _, ok := allowedByFinger[id]; !ok && !templateHasAnyFinger(tmpl, allowedFingers) {
				continue
			}
		} else if len(tmpl.Fingers) > 0 && !hasIDFilter && !opts.TemplateList {
			// Template declares required fingerprints (e.g. shiro-brute-key
			// needs "shiro"). Without --finger context the caller has no
			// fingerprint evidence for the target, so running these templates
			// produces false positives (e.g. shiro matcher hitting a generic
			// nginx 200). Skip unless the user explicitly selects by --id.
			// The scan pipeline always provides --finger from gogo/spray
			// fingerprint results, so this only affects the neutron CLI path.
			skippedFingerBound = true
			continue
		}
		if hasTagFilter && !templateHasAnyTag(tmpl, allowedTags) {
			continue
		}
		if hasExcludeTagFilter && templateHasAnyTag(tmpl, excludedTags) {
			continue
		}
		severity := strings.ToLower(strings.TrimSpace(tmpl.Info.Severity))
		if hasSeverityFilter {
			if _, ok := allowedSeverities[severity]; !ok {
				continue
			}
		}
		if hasExcludeSeverityFilter {
			if _, ok := excludedSeverities[severity]; ok {
				continue
			}
		}
		if hasIDFilter {
			if _, ok := allowedIDs[id]; !ok {
				continue
			}
		}
		if hasExcludeIDFilter {
			if _, ok := excludedIDs[id]; ok {
				continue
			}
		}
		key := id
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(tmpl.Info.Name))
		}
		if key != "" {
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
		}
		selected = append(selected, tmpl)
	}
	sortTemplates(selected)
	return selected, filtered || skippedFingerBound
}

func templateHasAnyTag(tmpl *templates.Template, tags map[string]struct{}) bool {
	if len(tags) == 0 {
		return true
	}
	for _, tag := range tmpl.GetTags() {
		if _, ok := tags[strings.ToLower(strings.TrimSpace(tag))]; ok {
			return true
		}
	}
	return false
}

func templateHasAnyFinger(tmpl *templates.Template, fingers map[string]struct{}) bool {
	if len(fingers) == 0 {
		return true
	}
	for _, finger := range tmpl.Fingers {
		if _, ok := fingers[strings.ToLower(strings.TrimSpace(finger))]; ok {
			return true
		}
	}
	return false
}

func stringSet(values []string) map[string]struct{} {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.ToLower(strings.TrimSpace(part))
			if part != "" {
				set[part] = struct{}{}
			}
		}
	}
	return set
}

func nonNilSortedTemplates(in []*templates.Template) []*templates.Template {
	out := make([]*templates.Template, 0, len(in))
	for _, tmpl := range in {
		if tmpl != nil {
			out = append(out, tmpl)
		}
	}
	sortTemplates(out)
	return out
}

func sortTemplates(items []*templates.Template) {
	sort.SliceStable(items, func(i, j int) bool {
		return strings.ToLower(items[i].Id) < strings.ToLower(items[j].Id)
	})
}
