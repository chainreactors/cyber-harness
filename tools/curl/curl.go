package curl

import (
	"context"
	"fmt"
	"os"

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
)

// Command is a pure-Go, observation-native reimplementation of curl. It exposes a
// curl-shaped flag surface so the agent uses it exactly as it would use system
// curl (this command shadows the system binary), while every request routes
// through the runner's MITM hub — attributed by tool-call id and captured as
// typed HTTP observation — and carries a browser-shaped header set by default
// instead of announcing itself as a scanner.
type Command struct {
	toolargs.Base
	onArtifact func(ctx context.Context, target string, summary any)
}

// compatibilityVersion is intentionally explicit instead of inheriting the
// host's curl version. Agents can therefore use --version to discover that
// they are talking to the deterministic in-process implementation.
const compatibilityVersion = "curl 8.14.1 (cyber pure-Go)"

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

func (c *Command) Name() string { return "curl" }

func (c *Command) Usage() string {
	return `curl - transfer a URL (pure-Go, browser-naturalized, observation-native)

Usage: curl [options] <url>

Supported options:
  -X, --request <method>       HTTP method
  -H, --header <line>          Extra header ("Name: value"); repeatable
  -d, --data <data>            POST body (@file to read a file); --data-raw / --data-binary
      --data-urlencode <data>  Like -d, but percent-encode the content (name=content, name@file)
  -F, --form <name=content>    Multipart form field; name=@file uploads a file (;type=mime), name=<file reads text
  -G, --get                    Send -d data as a query string
  -b, --cookie <data|file>     Cookie string ("k=v") or file to read
  -c, --cookie-jar <file>      Write cookies to this file after the exchange
  -L, --location               Follow redirects   (--max-redirs <n>)
  -A, --user-agent <ua>        Override the User-Agent
  -e, --referer <url>          Referer header
  -u, --user <user:password>   Basic authentication
  -o, --output <file>          Write body to file instead of stdout
  -D, --dump-header <file>     Write response headers to a separate file
      --trace-ascii <file>     Write an ASCII trace (- stdout, % stderr)
  -i, --include                Include response headers in the output
  -I, --head                   Fetch headers only (HEAD request)
  -s, --silent                 Silent mode
  -S, --show-error             Show errors even with -s
  -f, --fail                   Fail on HTTP 4xx/5xx responses
  -w, --write-out <format>     Print status/URL/type/size/redirect variables after completion
  -v, --verbose                Log request/response headers
  -N, --no-buffer              Stream response output without buffering
  -k, --insecure               Do not verify TLS
  -x, --proxy <url>            Use this proxy instead of the runner egress
      --connect-timeout <s>    Connection timeout, seconds
  -m, --max-time <s>           Timeout per attempt, seconds
      --retry <n>              Retry transient failures up to n additional times
      --retry-delay <s>        Fixed retry delay (0 uses exponential backoff)
      --retry-max-time <s>     Window for starting retries (0 is unlimited)
      --http2                  Prefer HTTP/2
      --http1.1                Force HTTP/1.1
      --resolve host:port:addr Route a host/port to an explicit address
      --connect-to h1:p1:h2:p2  Connect to h2:p2 while preserving the URL host and TLS name
      --path-as-is             Preserve dot segments in the URL path
      --version, -V            Print the compatibility version and exit

Connection mappings preserve the URL, HTTP Host and TLS verification name.
Mapped calls through HTTP/HTTPS proxies use CONNECT, including HTTP targets;
the proxy must permit CONNECT to the selected port. Unlike system curl's
ordinary HTTP proxy mode, --resolve is applied before opening the tunnel.

Retries cover timeouts and HTTP 408, 429, 500, 502, 503, 504, 522 and 524.
The default delay doubles from 1 second up to 10 minutes; Retry-After can
extend it. The caller's cancellation/deadline still bounds the whole command.
Retry output files are rewound; stdout/pipes retain bytes already written.
Use --fail to suppress HTTP error bodies. Request bodies are replayed on retry.

Unlisted flags are rejected rather than silently ignored. Requests are routed
through the runner proxy and published as a typed HTTP observation; a browser User-Agent and
header set are applied unless you override them.`
}

func (c *Command) QuickReference() string {
	return `### curl — HTTP requests (pure-Go, browser-naturalized, observation-native)
  curl <url>                     GET a URL
  curl -X POST -d 'a=1' <url>    POST form data
  curl -H 'Authorization: ...' <url>
  curl -i -L <url>               Include headers, follow redirects
  curl -I <url>                  HEAD request (headers only)
  curl -D headers.txt <url>      Save response headers separately
  curl -fsSL <url>               Follow redirects and fail on HTTP errors
  curl -fsSL --retry 2 --retry-max-time 30 <url>   Retry transient failures
  curl -b 'sid=abc' -c jar.txt <url>   Send and persist cookies
  curl -F 'file=@a.png' <url>    Multipart form upload`
}

// Run parses the curl-shaped argument vector and performs one exchange. The
// proxy and CA that route/trust the MITM hub arrive in execution.Env (the
// builtin runs in-process and does not inherit them from os.Environ).
func (c *Command) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("curl", &err)
	if sess := coretool.LocalSessionFromContext(ctx); sess != nil && sess.Supports("curl") {
		egress := coretool.ResolveExecutionEgress(execution, c.Proxy)
		return nil, sess.RunLocal(ctx, coretool.LocalSpec{
			Command:    "curl",
			Args:       execution.Args,
			ProxyURL:   egress.ProxyURL,
			CAPath:     egress.CAPath,
			OnArtifact: c.LocalArtifactHandler(),
		})
	}

	req, err := Parse(execution.Args)
	if err != nil {
		return nil, err
	}
	if req.Version {
		_, err := fmt.Fprintln(execution.Stdout, compatibilityVersion)
		return nil, err
	}

	workDir := c.ExecutionDir(ctx, execution.Dir)
	return nil, c.do(ctx, req, coretool.ResolveExecutionEgress(execution, c.Proxy), workDir, execution.Stdin, execution.Stdout, execution.Stderr)
}

// RunLocal executes curl natively inside the shim OS subprocess using host-
// authorized MITM hub egress while preserving native OS pipes, /dev/fd/N, and CWD.
func RunLocal(ctx context.Context, rt *coretool.LocalRuntime) error {
	c := New()
	c.onArtifact = func(_ context.Context, target string, summary any) {
		toolargs.EmitLocalArtifact(rt, "spray", toolpb.ArtifactKindWeb, target, summary)
	}
	req, err := Parse(rt.Args)
	if err != nil {
		return err
	}
	if req.Version {
		_, err := fmt.Fprintln(os.Stdout, compatibilityVersion)
		return err
	}
	workDir, _ := os.Getwd()
	return c.do(ctx, req, coretool.Egress{ProxyURL: rt.ProxyURL, CAPath: rt.CAPath}, workDir, os.Stdin, os.Stdout, os.Stderr)
}
