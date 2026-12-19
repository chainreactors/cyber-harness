package toolargs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	"github.com/chainreactors/cyber/core/operation"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Base struct {
	Logger  telemetry.Logger
	Proxy   string
	WorkDir string
	Events  aop.EventPublisher
}

func (b *Base) SetWorkDir(dir string) { b.WorkDir = dir }
func (b *Base) SetProxy(proxy string) { b.Proxy = proxy }

// ExecutionDir returns the directory of one invocation, checking the explicit
// execution directory, then the operation context working directory, and
// finally the provided fallback directory.
func ExecutionDir(ctx context.Context, dir, fallback string) string {
	if dir != "" {
		return dir
	}
	return operation.WorkDirFromContext(ctx, fallback)
}

// ExecutionDir returns the directory of one invocation, checking the explicit
// execution directory, then the operation context working directory, and
// finally the command's fallback WorkDir.
func (b *Base) ExecutionDir(ctx context.Context, dir string) string {
	return ExecutionDir(ctx, dir, b.WorkDir)
}

func (b *Base) InitLogger(logger telemetry.Logger) {
	if logger != nil {
		b.Logger = logger
	} else {
		b.Logger = telemetry.NopLogger()
	}
}

func (b *Base) EmitArtifactCtx(ctx context.Context, tool, kind, target string, data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		if b.Logger != nil {
			b.Logger.Warnf("marshal %s artifact: %s", tool, err)
		}
		return
	}
	if err := b.EmitArtifactJSONCtx(ctx, ArtifactResultIDFromJSON(tool, kind, target, raw), tool, kind, target, raw); err != nil && b.Logger != nil {
		b.Logger.Warnf("emit %s artifact: %s", tool, err)
	}
}

// ArtifactResultID returns a stable identity for one scanner-native record.
// The same value is carried by its aop.tool.Loot marker.
func ArtifactResultID(tool, kind, target string, data any) string {
	raw, _ := json.Marshal(data)
	return ArtifactResultIDFromJSON(tool, kind, target, raw)
}

func ArtifactResultIDFromJSON(tool, kind, target string, raw []byte) string {
	digest := sha256.New()
	_, _ = digest.Write([]byte(tool + "\x00" + kind + "\x00" + target + "\x00"))
	_, _ = digest.Write(raw)
	return fmt.Sprintf("%x", digest.Sum(nil)[:16])
}

func (b *Base) EmitArtifactResultCtx(ctx context.Context, resultID, tool, kind, target string, data any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.Events == nil || data == nil {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		b.Logger.Warnf("marshal %s artifact: %s", tool, err)
		return err
	}
	return b.EmitArtifactJSONCtx(ctx, resultID, tool, kind, target, raw)
}

// EmitArtifactJSONCtx publishes a native record already encoded by its producer.
func (b *Base) EmitArtifactJSONCtx(ctx context.Context, resultID, tool, kind, target string, raw []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.Events == nil || len(raw) == 0 {
		return nil
	}
	// One artifact event is one control-plane frame. A record that outgrows the
	// frame is trimmed to fit here, at the sole point every tool's artifact is
	// built, rather than dropped whole by a frame guard downstream. resultID stays
	// keyed on the untrimmed data above, so a record's identity is stable whether
	// or not its transport representation had to shed bulk.
	if bounded := boundArtifactData(raw); len(bounded) < len(raw) {
		b.Logger.Warnf("artifact budget: %s %s for %.200s trimmed %d → %d bytes", tool, kind, target, len(raw), len(bounded))
		raw = bounded
	}
	invocation := operation.InvocationFromContext(ctx)
	artifact := &toolpb.Artifact{
		Tool: tool, Kind: kind, Target: target, Data: raw,
		MediaType: aop.JSONMediaType, Timestamp: timestamppb.New(time.Now()),
		ResultId: resultID,
	}
	emitter := invocation.Emitter
	if emitter == "" {
		emitter = tool
	}
	event := &aop.Event{
		SessionId: invocation.SessionID, TurnId: invocation.TurnID, Emitter: emitter,
		Payload: &aop.Event_Extension{},
	}
	extension, err := anypb.New(artifact)
	if err != nil {
		b.Logger.Warnf("encode %s artifact: %s", tool, err)
		return err
	}
	event.Payload.(*aop.Event_Extension).Extension = extension
	if ref := operation.Correlation(ctx); ref != nil {
		if err := aop.SetTypedExtension(event, ref); err != nil {
			b.Logger.Warnf("encode %s artifact correlation: %s", tool, err)
			return err
		}
	}
	b.Events.Publish(event)
	return nil
}

func (b *Base) EmitLootCtx(
	ctx context.Context,
	resultID, tool, kind, target, priority, description, verificationStatus string,
	tags []string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.Events == nil || resultID == "" {
		return nil
	}
	invocation := operation.InvocationFromContext(ctx)
	loot := &toolpb.Loot{
		ResultId:           resultID,
		Tool:               tool,
		Kind:               kind,
		Target:             target,
		Priority:           priority,
		Tags:               append([]string(nil), tags...),
		Description:        description,
		VerificationStatus: verificationStatus,
	}
	emitter := invocation.Emitter
	if emitter == "" {
		emitter = tool
	}
	event := &aop.Event{
		SessionId: invocation.SessionID, TurnId: invocation.TurnID, Emitter: emitter,
		Payload: &aop.Event_Extension{},
	}
	extension, err := anypb.New(loot)
	if err != nil {
		b.Logger.Warnf("encode %s loot: %s", tool, err)
		return err
	}
	event.Payload.(*aop.Event_Extension).Extension = extension
	if ref := operation.Correlation(ctx); ref != nil {
		if err := aop.SetTypedExtension(event, ref); err != nil {
			b.Logger.Warnf("encode %s loot correlation: %s", tool, err)
			return err
		}
	}
	b.Events.Publish(event)
	return nil
}

// LocalArtifactHandler returns a host-side callback that publishes artifacts
// forwarded from a shim-local subprocess into b.Events with host correlation.
func (b *Base) LocalArtifactHandler() func(context.Context, coretool.LocalArtifact) error {
	return func(ctx context.Context, art coretool.LocalArtifact) error {
		resultID := art.ResultID
		if resultID == "" {
			resultID = ArtifactResultIDFromJSON(art.Tool, art.Kind, art.Target, art.Data)
		}
		return b.EmitArtifactJSONCtx(ctx, resultID, art.Tool, art.Kind, art.Target, art.Data)
	}
}

// LocalLootHandler returns a host-side callback that publishes loots forwarded
// from a shim-local subprocess into b.Events with host correlation.
func (b *Base) LocalLootHandler() func(context.Context, coretool.LocalLoot) error {
	return func(ctx context.Context, loot coretool.LocalLoot) error {
		return b.EmitLootCtx(ctx, loot.ResultID, loot.Tool, loot.Kind, loot.Target, loot.Priority, loot.Description, loot.VerificationStatus, loot.Tags)
	}
}

// EmitLocalArtifact marshals data and forwards one artifact from a shim-local
// subprocess to the host event stream.
func EmitLocalArtifact(rt *coretool.LocalRuntime, tool, kind, target string, data any) {
	if rt == nil || data == nil {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	_ = rt.EmitArtifact(coretool.LocalArtifact{
		ResultID: ArtifactResultIDFromJSON(tool, kind, target, raw),
		Tool:     tool,
		Kind:     kind,
		Target:   target,
		Data:     raw,
	})
}
