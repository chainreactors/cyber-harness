package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/chainreactors/cyber/core/telemetry"
	"github.com/chainreactors/neutron/common"
	"github.com/chainreactors/neutron/templates"
	"github.com/chainreactors/sdk/neutron"
	"github.com/chainreactors/sdk/pkg/association"
	sdktypes "github.com/chainreactors/sdk/pkg/types"
)

var ErrNoNeutronTemplates = errors.New("no neutron templates selected")

type NeutronResultObserver func(ctx context.Context, target string, result *neutron.ExecuteResult)

type NeutronTemplateObserver func(ctx context.Context, target string, tmpl *templates.Template, matched bool, execErr error)

type neutronObserverKey struct{}

type neutronTemplateObserverKey struct{}

func WithNeutronResultObserver(ctx context.Context, observer NeutronResultObserver) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, neutronObserverKey{}, observer)
}

func WithNeutronTemplateObserver(ctx context.Context, observer NeutronTemplateObserver) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, neutronTemplateObserverKey{}, observer)
}

func ObserveNeutronTemplate(ctx context.Context, target string, tmpl *templates.Template, matched bool, execErr error) {
	if ctx == nil || ctx.Err() != nil || tmpl == nil {
		return
	}
	if observer, ok := ctx.Value(neutronTemplateObserverKey{}).(NeutronTemplateObserver); ok && observer != nil {
		observer(ctx, target, tmpl, matched, execErr)
	}
}

func ObserveNeutronResult(ctx context.Context, target string, result *neutron.ExecuteResult) {
	if ctx == nil || ctx.Err() != nil || result == nil {
		return
	}
	if observer, ok := ctx.Value(neutronObserverKey{}).(NeutronResultObserver); ok && observer != nil {
		observer(ctx, target, result)
	}
	ObserveNeutronTemplate(ctx, target, result.Template(), result.Matched(), result.Error())
}

func DrainNeutronStream(ctx context.Context, target string, input <-chan sdktypes.Result, out chan<- *neutron.ExecuteResult) {
	for result := range input {
		if ctx != nil && ctx.Err() != nil {
			continue
		}
		execResult, ok := result.(*neutron.ExecuteResult)
		if !ok || execResult == nil {
			continue
		}
		ObserveNeutronResult(ctx, target, execResult)
		select {
		case out <- execResult:
		case <-ctx.Done():
		}
	}
}

type NeutronOptions struct {
	Target       string
	Fingers      []string
	MaxPerFinger int
	Broad        bool
	Debug        bool
}

func NeutronExecuteStream(ctx context.Context, eng *neutron.Engine, index *association.Index, opts NeutronOptions) (<-chan *neutron.ExecuteResult, error) {
	if eng == nil {
		return nil, fmt.Errorf("neutron engine is not available")
	}

	if opts.Debug {
		common.NeutronLog = telemetry.EnableLogsDebug()
	} else {
		common.NeutronLog = telemetry.GlobalLogs()
	}
	task := neutron.NewExecuteTask(opts.Target)
	selected, filtered := SelectNeutronTemplates(eng, index, opts)
	if filtered {
		if len(selected) == 0 {
			return nil, ErrNoNeutronTemplates
		}
		task.Templates = selected
	}

	resultCh, err := eng.Execute(neutron.NewContext().WithContext(ctx), task)
	if err != nil {
		return nil, err
	}

	return forwardResults(ctx, resultCh, func(result sdktypes.Result) (*neutron.ExecuteResult, bool) {
		value, ok := result.(*neutron.ExecuteResult)
		if !ok || value == nil {
			return nil, false
		}
		ObserveNeutronResult(ctx, opts.Target, value)
		return value, true
	}, nil), nil
}

// FingerAllowedIDs builds the set of template IDs allowed by the given
// fingerprints and index. This is shared between the scan pipeline and
// the standalone neutron command.
func FingerAllowedIDs(index *association.Index, fingers []string, maxPerFinger int) map[string]struct{} {
	allowed := make(map[string]struct{})
	if index == nil {
		return allowed
	}
	for _, finger := range fingers {
		result := index.Lookup(association.NewQuery().WithFingers(finger))
		if result == nil {
			continue
		}
		tpls := result.Templates
		if maxPerFinger > 0 && len(tpls) > maxPerFinger {
			tpls = tpls[:maxPerFinger]
		}
		for _, tpl := range tpls {
			if tpl != nil && tpl.Id != "" {
				allowed[tpl.Id] = struct{}{}
			}
		}
	}
	return allowed
}

func SelectNeutronTemplates(eng *neutron.Engine, index *association.Index, opts NeutronOptions) ([]*templates.Template, bool) {
	if len(opts.Fingers) == 0 {
		if opts.Broad {
			return nil, false
		}
		return nil, true
	}
	if eng == nil {
		return nil, true
	}

	allowedByFinger := FingerAllowedIDs(index, opts.Fingers, opts.MaxPerFinger)
	if len(allowedByFinger) == 0 {
		return nil, true
	}

	selected := make([]*templates.Template, 0)
	for _, tmpl := range eng.Get() {
		if tmpl == nil {
			continue
		}
		if _, ok := allowedByFinger[tmpl.Id]; !ok {
			continue
		}
		selected = append(selected, tmpl)
	}
	return selected, true
}
