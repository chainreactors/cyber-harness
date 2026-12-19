package tool

import (
	"context"
	"errors"
	"fmt"
)

// ErrLocalResourceNotFound is returned by LocalSpec.Resource when the requested
// host resource does not exist.
var ErrLocalResourceNotFound = errors.New("local resource not found")

// LocalArtifact is one structured tool record forwarded from a shim-local
// subprocess back into the host event stream with host correlation.
type LocalArtifact struct {
	ResultID string `json:"result_id,omitempty"`
	Tool     string `json:"tool"`
	Kind     string `json:"kind"`
	Target   string `json:"target,omitempty"`
	Data     []byte `json:"-"`
}

// LocalLoot is one structured finding marker forwarded from a shim-local
// subprocess back into the host event stream with host correlation.
type LocalLoot struct {
	ResultID           string   `json:"result_id"`
	Tool               string   `json:"tool"`
	Kind               string   `json:"kind"`
	Target             string   `json:"target,omitempty"`
	Priority           string   `json:"priority,omitempty"`
	Description        string   `json:"description,omitempty"`
	VerificationStatus string   `json:"verification_status,omitempty"`
	Tags               []string `json:"tags,omitempty"`
}

// LocalSpec configures one shim-local command execution authorized by the host.
type LocalSpec struct {
	Command      string
	Args         []string
	ProxyURL     string
	CAPath       string
	ExcludePaths []string
	Resource     func(ctx context.Context, name string) ([]byte, error)
	OnArtifact   func(ctx context.Context, artifact LocalArtifact) error
	OnLoot       func(ctx context.Context, loot LocalLoot) error
}

// LocalRunner executes one host-authorized command locally inside the shim OS
// subprocess with native stdin/stdout/stderr, CWD, and OS file descriptors.
type LocalRunner func(ctx context.Context, rt *LocalRuntime) error

// LocalRuntime provides a shim-local command with host-authorized parameters
// and control-plane RPCs (read-only host resources, AOP artifacts, and loots).
type LocalRuntime struct {
	Command      string
	Args         []string
	ProxyURL     string
	CAPath       string
	ExcludePaths []string

	resourceFn     func(ctx context.Context, name string) ([]byte, error)
	emitArtifactFn func(artifact LocalArtifact) error
	emitLootFn     func(loot LocalLoot) error
}

// NewLocalRuntime constructs a LocalRuntime wired to the caller's control-plane
// callbacks (the bridge shim client in production or direct callbacks in tests).
func NewLocalRuntime(
	command string,
	args []string,
	proxyURL, caPath string,
	excludePaths []string,
	resourceFn func(ctx context.Context, name string) ([]byte, error),
	emitArtifactFn func(artifact LocalArtifact) error,
	emitLootFn func(loot LocalLoot) error,
) *LocalRuntime {
	return &LocalRuntime{
		Command:        command,
		Args:           append([]string(nil), args...),
		ProxyURL:       proxyURL,
		CAPath:         caPath,
		ExcludePaths:   append([]string(nil), excludePaths...),
		resourceFn:     resourceFn,
		emitArtifactFn: emitArtifactFn,
		emitLootFn:     emitLootFn,
	}
}

// Resource fetches one read-only resource blob from the host control plane.
func (rt *LocalRuntime) Resource(ctx context.Context, name string) ([]byte, error) {
	if rt == nil || rt.resourceFn == nil {
		return nil, ErrLocalResourceNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return rt.resourceFn(ctx, name)
}

// EmitArtifact forwards one structured artifact record to the host event stream.
func (rt *LocalRuntime) EmitArtifact(artifact LocalArtifact) error {
	if rt == nil || rt.emitArtifactFn == nil {
		return nil
	}
	return rt.emitArtifactFn(artifact)
}

// EmitLoot forwards one structured loot marker to the host event stream.
func (rt *LocalRuntime) EmitLoot(loot LocalLoot) error {
	if rt == nil || rt.emitLootFn == nil {
		return nil
	}
	return rt.emitLootFn(loot)
}

// LocalSession delegates an authorized command's data plane to the connected
// shim subprocess while keeping guardrails, egress leases, resources, and AOP
// telemetry on the host.
type LocalSession interface {
	Supports(command string) bool
	RunLocal(ctx context.Context, spec LocalSpec) error
}

// LocalExitError reports a non-zero exit from a shim-local command whose
// diagnostic output was already written directly to the shim's stderr.
type LocalExitError struct {
	Code int
	Err  error
}

func (e *LocalExitError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func (e *LocalExitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *LocalExitError) ExitCode() int {
	if e == nil {
		return 0
	}
	return e.Code
}

type localSessionKey struct{}

// WithLocalSession attaches a shim-local execution session to ctx.
func WithLocalSession(ctx context.Context, session LocalSession) context.Context {
	if ctx == nil || session == nil {
		return ctx
	}
	return context.WithValue(ctx, localSessionKey{}, session)
}

// LocalSessionFromContext returns the shim-local session attached to ctx, if any.
func LocalSessionFromContext(ctx context.Context) LocalSession {
	if ctx == nil {
		return nil
	}
	session, _ := ctx.Value(localSessionKey{}).(LocalSession)
	return session
}
