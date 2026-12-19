package zombie

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/resources"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/chainreactors/proxyclient"
	sdkzombie "github.com/chainreactors/sdk/zombie"
	zombiecore "github.com/chainreactors/zombie/core"
	zombiepkg "github.com/chainreactors/zombie/pkg"
)

type Command struct {
	toolargs.Base
	engine    *sdkzombie.Engine
	resources func(string) []byte
}

func New(engine *sdkzombie.Engine) *Command {
	c := &Command{engine: engine}
	c.InitLogger(nil)
	return c
}

func (c *Command) WithResourceProvider(provider func(string) []byte) *Command {
	c.resources = provider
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

func (c *Command) Name() string { return "zombie" }

func (c *Command) Usage() string {
	var options zombiecore.Option
	return toolargs.GoFlagsHelp(c.Name(), &options)
}

func (c *Command) QuickReference() string {
	return `### zombie — weak credential checks on discovered services (authorized checks only)
  -i <ip> -s <service>          Check one service on an IP
  -I <file> / -c <cidr>         Target file, or a CIDR range
  -u <user> / -U <file>         Usernames, or a username list file
  -p <pwd> / -P <file>          Passwords, or a password list file
  -a user::pass / -A <file>     Explicit credentials, or a credential list file
  -j <file> / -g <file>         Reuse gogo or JSON results as input (not output)
  --weakpass                    Apply the built-in common weak-password rule
  --force-continue              Keep testing after a first success
  NOTE: -f/-O write results to a file (-O json for JSON Lines); -o sets the stdout format.`
}

func (c *Command) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("zombie", &err)
	if sess := coretool.LocalSessionFromContext(ctx); sess != nil && sess.Supports("zombie") {
		egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
		return nil, sess.RunLocal(ctx, coretool.LocalSpec{
			Command:  "zombie",
			Args:     execution.Args,
			ProxyURL: egress.ProxyURL,
			Resource: zombieResourceHandler(c.resources),
		})
	}
	args := toolargs.ExpandGoFlagsShortArgs(execution.Args, zombieBoolShortFlags, zombieValueFlags, nil)
	workDir := c.ExecutionDir(ctx, execution.Dir)
	args = toolargs.ResolveRelativePaths(args, zombieFileFlags, zombieValueFlags, workDir)
	args = toolargs.ResolveRelativeExistingPaths(args, zombieExistingFileFlags, zombieValueFlags, workDir)
	if !toolargs.HasHelpFlag(args, zombieValueFlags) {
		origArgs := args
		rewritten, emptyTarget, cleanup, matErr := toolargs.MaterializeDashStdin(ctx, args, zombieDashFlags, zombieDashLineFlags, zombieDashTargetFlags, zombieValueFlags, execution.Stdin)
		if matErr != nil {
			return nil, fmt.Errorf("zombie: %w", matErr)
		}
		defer cleanup()
		args = rewritten
		if err := toolargs.ValidateHostFileFlags(ctx, args, zombieHostCheckedFlags, zombieValueFlags, workDir); err != nil {
			return nil, fmt.Errorf("zombie: %w", err)
		}
		if emptyTarget && !toolargs.HasNonDashFlag(origArgs, zombieExplicitInputFlags, zombieValueFlags) {
			return nil, nil
		}
	}
	args = ensureOutputDrain(args)
	egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
	proxyDial, err := proxyDialFor(egress.ProxyURL)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if toolargs.BoolFlagEnabledWith(args, map[string]bool{"--debug": true}, zombieValueFlags) {
		restoreDebug := telemetry.ActivateDebug(c.Logger)
		defer restoreDebug()
		c.Logger.Debugf("zombie debug enabled")
	}
	runOpts := zombiecore.RunOptions{
		Output:    &buf,
		ProxyDial: proxyDial,
	}
	if err := zombiecore.RunWithArgs(ctx, args, runOpts); err != nil {
		if buf.Len() > 0 {
			fmt.Fprint(execution.Stdout, buf.String())
		}
		return nil, fmt.Errorf("zombie: %w", err)
	}
	fmt.Fprint(execution.Stdout, buf.String())
	return nil, nil
}

// RunLocal executes zombie natively inside the shim OS subprocess using host-
// authorized egress and on-demand host resources.
func RunLocal(ctx context.Context, rt *coretool.LocalRuntime) error {
	args := toolargs.ExpandGoFlagsShortArgs(rt.Args, zombieBoolShortFlags, zombieValueFlags, nil)
	if !toolargs.HasHelpFlag(args, zombieValueFlags) {
		origArgs := args
		rewritten, emptyTarget, cleanup, err := toolargs.MaterializeDashStdin(ctx, args, zombieDashFlags, zombieDashLineFlags, zombieDashTargetFlags, zombieValueFlags, os.Stdin)
		if err != nil {
			return fmt.Errorf("zombie: %w", err)
		}
		defer cleanup()
		args = rewritten
		if emptyTarget && !toolargs.HasNonDashFlag(origArgs, zombieExplicitInputFlags, zombieValueFlags) {
			return nil
		}
	}
	args = ensureOutputDrain(args)
	proxyDial, err := proxyDialFor(rt.ProxyURL)
	if err != nil {
		return err
	}

	zombiepkg.SetResourceProvider(func(name string) []byte {
		data, err := rt.Resource(ctx, name)
		if err != nil {
			return nil
		}
		return data
	})
	defer zombiepkg.ResetResourceProvider()

	if err := zombiecore.RunWithArgs(ctx, args, zombiecore.RunOptions{
		Output:    os.Stdout,
		ProxyDial: proxyDial,
	}); err != nil {
		return fmt.Errorf("zombie: %w", err)
	}
	return nil
}

func zombieResourceHandler(provider func(string) []byte) func(context.Context, string) ([]byte, error) {
	return func(_ context.Context, name string) ([]byte, error) {
		var data []byte
		if provider != nil {
			data = provider(name)
		} else {
			data = (*resources.Set)(nil).ZombieConfig(name)
		}
		if len(data) == 0 {
			return nil, coretool.ErrLocalResourceNotFound
		}
		return data, nil
	}
}

func proxyDialFor(proxyURL string) (zombiepkg.DialFunc, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return nil, nil
	}
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("zombie: invalid proxy %q: %w", proxyURL, err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("zombie: invalid proxy %q: expected URL with scheme and host", proxyURL)
	}
	dial, err := proxyclient.NewClient(parsed)
	if err != nil {
		return nil, fmt.Errorf("zombie: initialize proxy %q: %w", proxyURL, err)
	}
	return dial.DialContext, nil
}

// zombie core only starts its result consumer when a file output is present,
// while workers always publish to the result channel. Supply the null device
// for normal stdout-only runs so successful and failed attempts cannot deadlock.
func ensureOutputDrain(args []string) []string {
	if toolargs.HasAnyFlag(args, zombieOutputFlags, zombieValueFlags) {
		return args
	}
	return toolargs.InsertBeforeDoubleDash(args, "--file", os.DevNull)
}

// DebugFlagEnabled reports whether args enables zombie's --debug flag.
func DebugFlagEnabled(args []string) bool {
	expanded := toolargs.ExpandGoFlagsShortArgs(args, zombieBoolShortFlags, zombieValueFlags, nil)
	return toolargs.BoolFlagEnabledWith(expanded, map[string]bool{"--debug": true}, zombieValueFlags)
}

var (
	zombieBoolShortFlags = toolargs.GoFlagsBoolShortFlags(&zombiecore.Option{})
	zombieValueFlags     = toolargs.GoFlagsValueFlags(&zombiecore.Option{})
)

var zombieOutputFlags = map[string]bool{
	"-f": true, "--file": true,
}

var zombieHostCheckedFlags = map[string]bool{
	"-I": true, "--IP": true, "-U": true, "--USER": true,
	"-P": true, "--PWD": true, "-A": true, "--AUTH": true,
	"-d": true, "--dict": true,
	"-j": true, "--json": true, "-g": true, "--gogo": true,
	"-f": true, "--file": true,
	"--userrule": true, "--pwdrule": true,
}

var zombieExplicitInputFlags = map[string]bool{
	"-i": true, "--ip": true,
	"-I": true, "--IP": true,
	"-c": true, "--cidr": true,
	"-j": true, "--json": true,
	"-g": true, "--gogo": true,
	"-l": true, "--list": true,
	"--version": true,
}

var zombieDashFlags = map[string]bool{
	"-I": true, "--IP": true,
	"-j": true, "--json": true,
	"-g": true, "--gogo": true,
	"-U": true, "--USER": true,
	"-P": true, "--PWD": true,
	"-A": true, "--AUTH": true,
	"-d": true, "--dict": true,
	"--userrule": true, "--pwdrule": true,
}

var zombieDashLineFlags = map[string]bool{
	"-I": true, "--IP": true,
	"-U": true, "--USER": true,
	"-P": true, "--PWD": true,
	"-A": true, "--AUTH": true,
	"-d": true, "--dict": true,
}

var zombieDashTargetFlags = map[string]bool{
	"-I": true, "--IP": true,
	"-j": true, "--json": true,
	"-g": true, "--gogo": true,
}

var zombieFileFlags = map[string]bool{
	"-I": true, "--IP": true, "-U": true, "--USER": true,
	"-P": true, "--PWD": true, "-A": true, "--AUTH": true,
	"-d": true, "--dict": true,
	"-j": true, "--json": true, "-g": true, "--gogo": true,
	"-f": true, "--file": true,
}

var zombieExistingFileFlags = map[string]bool{
	"--userrule": true, "--pwdrule": true,
}
