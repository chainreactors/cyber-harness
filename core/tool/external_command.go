package tool

import (
	"context"
	"os/exec"
)

// ExternalCommandRunner owns one resolved OS process through exit and cleanup.
// The terminal has already expanded argv and resolved PATH. A host may use this
// boundary to contain descendants without reparsing shell source or replacing
// native command dispatch. The runner must honor ctx, connect the supplied IO,
// preserve argv/env/directory, and wait for cleanup before returning.
type ExternalCommandRunner func(context.Context, *exec.Cmd) error

type externalCommandRunnerKey struct{}

// ContextWithExternalCommandRunner installs a host-owned process lifetime for
// this invocation and its child operations. It never changes global execution.
func ContextWithExternalCommandRunner(ctx context.Context, run ExternalCommandRunner) context.Context {
	return context.WithValue(ctx, externalCommandRunnerKey{}, run)
}

type ShellProcessWrapper func(*exec.Cmd) (func(), error)

type shellProcessWrapperKey struct{}

func ContextWithShellProcessWrapper(ctx context.Context, wrap ShellProcessWrapper) context.Context {
	return context.WithValue(ctx, shellProcessWrapperKey{}, wrap)
}

func ShellProcessWrapperFromContext(ctx context.Context) ShellProcessWrapper {
	wrap, _ := ctx.Value(shellProcessWrapperKey{}).(ShellProcessWrapper)
	return wrap
}
