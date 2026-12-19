package tool

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
)

// RunCommand invokes one expanded argv. Registered commands take precedence
// over programs in PATH; a rejected registered command never falls through.
func RunCommand(ctx context.Context, registry CommandExecutor, argv []string, parent *Execution) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("empty command")
	}
	if parent == nil {
		return nil, fmt.Errorf("command %s requires an execution", argv[0])
	}
	name := argv[0]
	if registry != nil && !strings.ContainsAny(name, `/\`) && registry.Has(name) {
		return registry.Run(ctx, argv, parent)
	}
	env := append([]string{}, parent.Env...)
	if !parent.EnvComplete {
		env = MergeEnv(os.Environ(), parent.Env)
	}
	path, err := interp.LookPathDir(parent.Dir, expand.ListEnviron(env...), name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, exec.ErrNotFound)
	}
	cmd := exec.Command(path, argv[1:]...)
	cmd.Dir = parent.Dir
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = parent.Stdin, parent.Stdout, parent.Stderr
	if run, ok := ctx.Value(externalCommandRunnerKey{}).(ExternalCommandRunner); ok && run != nil {
		return nil, run(ctx, cmd)
	}
	if err := runExternalCommand(ctx, cmd); err != nil {
		return nil, err
	}
	return nil, nil
}

// EnvKey normalizes an environment variable name for the host OS.
func EnvKey(key string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

// MergeEnv merges base and overrides while deduplicating keys (last value wins).
func MergeEnv(base, overrides []string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	index := make(map[string]int, len(base)+len(overrides))
	for _, list := range [][]string{base, overrides} {
		for _, kv := range list {
			k, _, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			ek := EnvKey(k)
			if i, exists := index[ek]; exists {
				out[i] = kv
				continue
			}
			index[ek] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

// LookupEnv returns the last value for key in env, matching OS key casing rules.
func LookupEnv(env []string, key string) (string, bool) {
	target := EnvKey(key)
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && EnvKey(k) == target {
			return v, true
		}
	}
	return "", false
}
