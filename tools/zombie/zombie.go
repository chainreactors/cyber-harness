package zombie

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/chainreactors/proxyclient"
	sdkzombie "github.com/chainreactors/sdk/zombie"
	zombiecore "github.com/chainreactors/zombie/core"
	zombiepkg "github.com/chainreactors/zombie/pkg"
)

type Command struct {
	toolargs.Base
	engine *sdkzombie.Engine
}

func New(engine *sdkzombie.Engine) *Command {
	c := &Command{engine: engine}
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

func (c *Command) Name() string { return "zombie" }

func (c *Command) Usage() string {
	var options zombiecore.Option
	return toolargs.GoFlagsHelp(c.Name(), &options)
}

func (c *Command) QuickReference() string {
	return `### zombie — weak credential checks on discovered services (authorized checks only)
  -i <ip> -s <service>          Check one service on an IP
  -I <file> / -c <cidr>         Target file, or a CIDR range
  -u <user> / -U <file>         Single username (repeatable: -u a -u b; NOT comma-separated), or username list file
  -p <pwd> / -P <file>          Single password (repeatable: -p p1 -p p2; NOT comma-separated), or password list file
  -a user::pass / -A <file>     Explicit credentials, or a credential list file
  -j <file> / -g <file>         Reuse gogo or JSON results as input (not output)
  --weakpass                    Apply the built-in common weak-password rule
  --force-continue              Keep testing after a first success
  NOTE: -f/-O write results to a file (-O json for JSON Lines); -o sets the stdout format.`
}

func (c *Command) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("zombie", &err)
	args := toolargs.ExpandGoFlagsShortArgs(execution.Args, zombieBoolShortFlags, zombieValueFlags, nil)
	workDir := c.ExecutionDir(ctx, execution.Dir)
	args = toolargs.ResolveRelativePaths(args, zombieFileFlags, zombieValueFlags, workDir)
	args = toolargs.ResolveRelativeExistingPaths(args, zombieExistingFileFlags, zombieValueFlags, workDir)
	if !toolargs.HasHelpFlag(args, zombieValueFlags) {
		mat, matErr := toolargs.MaterializeStreamFlags(ctx, args, zombieStreamFlags, zombieValueFlags, execution.Stdin)
		if matErr != nil {
			return nil, fmt.Errorf("zombie: %w", matErr)
		}
		defer mat.Cleanup()
		args = mat.Args
		if err := toolargs.ValidateFileFlags(ctx, args, zombieNonStreamFileFlags, zombieValueFlags); err != nil {
			return nil, fmt.Errorf("zombie: %w", err)
		}
		if mat.AllTargetsEmpty() && !hasExplicitZombieInput(args) {
			return nil, nil
		}
		warnCommaSeparatedUsers(args, execution.Stderr)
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

func hasExplicitZombieInput(args []string) bool {
	return toolargs.HasAnyFlag(args, zombieExplicitInputFlags, zombieValueFlags)
}

func warnCommaSeparatedUsers(args []string, stderr io.Writer) {
	if stderr == nil || toolargs.HasAnyFlag(args, map[string]bool{"-d": true, "--dict": true}, zombieValueFlags) {
		return
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return
		}
		var val string
		var matched bool
		if key, v, ok := strings.Cut(arg, "="); ok {
			if key == "-u" || key == "--user" {
				val, matched = v, true
			}
		} else if (arg == "-u" || arg == "--user") && i+1 < len(args) {
			i++
			val, matched = args[i], true
		} else if zombieValueFlags[arg] && i+1 < len(args) {
			i++
		}
		if matched && strings.Contains(val, ",") {
			fmt.Fprintf(stderr, "[zombie] warning: -u value %q contains a comma; zombie treats each -u as a literal username (repeat -u or use -U <file> for multiple users)\n", val)
		}
	}
}

var (
	zombieBoolShortFlags = toolargs.GoFlagsBoolShortFlags(&zombiecore.Option{})
	zombieValueFlags     = toolargs.GoFlagsValueFlags(&zombiecore.Option{})
)

var zombieOutputFlags = map[string]bool{
	"-f": true, "--file": true,
}

var zombieNonStreamFileFlags = map[string]bool{
	"-f": true, "--file": true,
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

var zombieStreamFlags = map[string]toolargs.StreamFlagSpec{
	"-I":         {Mode: toolargs.StreamFlagLines, Target: true},
	"--IP":       {Mode: toolargs.StreamFlagLines, Target: true},
	"-j":         {Mode: toolargs.StreamFlagBytes, Target: true},
	"--json":     {Mode: toolargs.StreamFlagBytes, Target: true},
	"-g":         {Mode: toolargs.StreamFlagBytes, Target: true},
	"--gogo":     {Mode: toolargs.StreamFlagBytes, Target: true},
	"-U":         {Mode: toolargs.StreamFlagLines},
	"--USER":     {Mode: toolargs.StreamFlagLines},
	"-P":         {Mode: toolargs.StreamFlagLines},
	"--PWD":      {Mode: toolargs.StreamFlagLines},
	"-A":         {Mode: toolargs.StreamFlagLines},
	"--AUTH":     {Mode: toolargs.StreamFlagLines},
	"-d":         {Mode: toolargs.StreamFlagLines},
	"--dict":     {Mode: toolargs.StreamFlagLines},
	"--userrule": {Mode: toolargs.StreamFlagBytes},
	"--pwdrule":  {Mode: toolargs.StreamFlagBytes},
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
