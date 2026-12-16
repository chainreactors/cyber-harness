package curl

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	toolpb "github.com/chainreactors/cyber/aop/tool"
	traffic "github.com/chainreactors/cyber/aop/traffic"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
)

// A single stable, modern Chrome identity. Keeping one fingerprint per process
// (rather than rotating per request) is itself the natural shape: a real client
// does not change its User-Agent between requests from the same egress. The
// version is aligned with the uTLS HelloChrome preset used at the hub upstream
// so the header story and the (future) TLS story agree.
const chromeUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36"

// browserDefaults are added only when the caller has not set the same header.
// They complete the "looks like a browser navigation" shape without overriding
// anything the caller deliberately chose. Accept-Encoding is intentionally left
// to the transport (transparent gzip) so it is real rather than advertised.
var browserDefaults = []Header{
	{Name: "Accept", Value: "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"},
	{Name: "Accept-Language", Value: "en-US,en;q=0.9"},
	{Name: "Sec-Ch-Ua", Value: `"Chromium";v="133", "Google Chrome";v="133", "Not(A:Brand";v="24"`},
	{Name: "Sec-Ch-Ua-Mobile", Value: "?0"},
	{Name: "Sec-Ch-Ua-Platform", Value: `"Linux"`},
	{Name: "Sec-Fetch-Dest", Value: "document"},
	{Name: "Sec-Fetch-Mode", Value: "navigate"},
	{Name: "Sec-Fetch-Site", Value: "none"},
	{Name: "Sec-Fetch-User", Value: "?1"},
	{Name: "Upgrade-Insecure-Requests", Value: "1"},
}

// do runs one parsed curl request end to end: builds the client (routing through
// the runner's MITM hub when the resolved egress provides it), applies the
// browser naturalization defaults, performs the exchange, and writes
// curl-shaped output. Egress and workDir are per-invocation; nothing here
// mutates the shared Command.
func (c *Command) do(ctx context.Context, req *Request, egress coretool.Egress, workDir string, stdin io.Reader, stdout, stderr io.Writer) error {
	if req.Version {
		_, err := fmt.Fprintln(stdout, compatibilityVersion)
		return err
	}

	proxyURL, caPath := egress.ProxyURL, egress.CAPath
	if req.Proxy != "" {
		// -x overrides the injected hub egress for this invocation only.
		proxyURL = req.Proxy
		if !strings.Contains(proxyURL, "://") {
			proxyURL = "http://" + proxyURL
		}
	}
	client, err := c.buildClient(proxyURL, caPath, req)
	if err != nil {
		return err
	}
	// Each invocation owns its transport, including mapping-specific tunnels.
	defer client.Transport.(*http.Transport).CloseIdleConnections()
	trace, err := openASCIITrace(ctx, req.TraceASCII, workDir, stdout, stderr)
	if err != nil {
		return err
	}
	if trace != nil {
		defer func() { _ = trace.Close() }()
	}
	responses := make([]http.Response, 0, 1)
	client.Transport = &capturingTransport{base: client.Transport, responses: &responses, trace: trace}

	target, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || target.Scheme == "" || target.Host == "" {
		return fmt.Errorf("curl: (3) URL rejected: %s", req.URL)
	}
	if !req.PathAsIs {
		normalizeCurlURLPath(target)
	}

	setupCtx := ctx
	setupCancel := func() {}
	if req.MaxTime > 0 {
		setupCtx, setupCancel = context.WithTimeout(ctx, req.MaxTime)
	}
	body, contentType, err := buildBody(setupCtx, req, target, workDir, stdin)
	if err != nil {
		setupCancel()
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("curl: (28) %w", err)
		}
		return err
	}
	if req.Head {
		// --head suppresses the response body even when -X explicitly selects a
		// different method (curl uses this combination for header-only probes).
		// A HEAD transfer also never carries a request body.
		body = nil
		contentType = ""
	}

	httpReq, err := http.NewRequestWithContext(ctx, req.Method, target.String(), body)
	if err != nil {
		setupCancel()
		return fmt.Errorf("curl: %w", err)
	}
	applyHeaders(httpReq, req, contentType)

	if req.CookieIn != "" {
		if err := seedCookies(setupCtx, client.Jar, target, req.CookieIn, workDir, stdin); err != nil {
			setupCancel()
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("curl: (28) %w", err)
			}
			return err
		}
	}
	setupCancel()
	if trace != nil {
		traceCtx := &httptrace.ClientTrace{
			ConnectStart: func(network, addr string) {
				trace.info("  Trying %s...", addr)
			},
			ConnectDone: func(network, addr string, connectErr error) {
				if connectErr != nil {
					trace.info("  Failed to connect to %s: %v", addr, connectErr)
					return
				}
				trace.info("  Connected to %s", addr)
			},
		}
		httpReq = httpReq.WithContext(httptrace.WithClientTrace(httpReq.Context(), traceCtx))
	}

	var out io.Writer
	var closeOut func()
	defer func() {
		if closeOut != nil {
			closeOut()
		}
	}()
	headersDumped := false
	started := time.Now()
	for attempt := 0; ; attempt++ {
		// Clone the original request, not a redirect or a cookie-mutated attempt.
		// buildBody's in-memory readers give net/http a replayable GetBody; files
		// and multipart boundaries are read/generated just once per invocation.
		attemptCtx := httpReq.Context()
		cancel := func() {}
		if req.MaxTime > 0 {
			attemptCtx, cancel = context.WithTimeout(attemptCtx, req.MaxTime)
		}
		request := httpReq.Clone(attemptCtx)
		if attempt > 0 && httpReq.GetBody != nil {
			request.Body, err = httpReq.GetBody()
			if err != nil {
				cancel()
				return fmt.Errorf("curl: (26) Failed to replay request body: %w", err)
			}
		}
		responses = responses[:0]
		var resp *http.Response
		var written int64
		// End the body and timeout lifetime before waiting or starting a retry.
		err = func() error {
			if req.Verbose && !req.Silent {
				writeVerboseRequest(stderr, request)
			}
			attemptResp, exchangeErr := client.Do(request)
			if exchangeErr != nil {
				if isTimeoutError(exchangeErr) {
					return fmt.Errorf("curl: (28) %w", exchangeErr)
				}
				return fmt.Errorf("curl: (7) %w", exchangeErr)
			}
			defer attemptResp.Body.Close()
			resp = attemptResp
			if req.Verbose && !req.Silent {
				writeVerboseResponse(stderr, resp)
			}
			if err := dumpResponseHeaders(attemptCtx, req, responses, workDir, stdout, stderr, headersDumped); err != nil {
				return err
			}
			headersDumped = true
			failed := req.Fail && resp.StatusCode >= http.StatusBadRequest
			if failed && !req.Include {
				// --fail leaves -o untouched unless headers were requested with -i.
				return nil
			}
			if out == nil {
				out, closeOut, exchangeErr = outputWriter(ctx, req, workDir, stdout, stderr)
				if exchangeErr != nil {
					return exchangeErr
				}
			}
			if req.Include {
				for i := range responses {
					writeStatusAndHeaders(out, &responses[i])
				}
			}
			if failed {
				return nil
			}
			if req.Head {
				_, exchangeErr = io.Copy(io.Discard, resp.Body)
			} else {
				written, exchangeErr = copyResponse(out, resp.Body, req.NoBuffer)
			}
			if exchangeErr != nil {
				if isTimeoutError(exchangeErr) {
					return fmt.Errorf("curl: (28) %w", exchangeErr)
				}
				return fmt.Errorf("curl: (56) %w", exchangeErr)
			}
			return nil
		}()
		cancel()

		transient := isTimeoutError(err) || (err == nil && retryableStatus(resp.StatusCode))
		if ctx.Err() == nil && transient && attempt < req.Retry {
			again, waitErr := req.waitForRetry(ctx, started, attempt, resp, stderr)
			if waitErr != nil {
				if isTimeoutError(waitErr) {
					return fmt.Errorf("curl: (28) %w", waitErr)
				}
				return fmt.Errorf("curl: %w", waitErr)
			}
			if again {
				// Only rewind regular files opened by -o. Stdout, stderr, and pipes
				// cannot be retracted, matching curl's streaming retry behavior.
				if file, ok := out.(*os.File); ok && req.Output != "" && req.Output != "-" {
					info, err := file.Stat()
					if err != nil {
						return fmt.Errorf("curl: (23) Failed to inspect output: %w", err)
					}
					if info.Mode().IsRegular() {
						if _, err := file.Seek(0, io.SeekStart); err != nil {
							return fmt.Errorf("curl: (23) Failed to rewind output: %w", err)
						}
						if err := file.Truncate(0); err != nil {
							return fmt.Errorf("curl: (23) Failed to truncate output: %w", err)
						}
					}
				}
				if resp != nil {
					c.emitArtifact(ctx, traffic.FlowFromHTTP(resp.Request, resp, nil, nil), written)
				}
				continue
			}
		}
		if err != nil {
			return err
		}
		if req.Fail && resp.StatusCode >= http.StatusBadRequest {
			return c.failResponse(ctx, client, req, resp, workDir, stdout, stderr)
		}
		if err := persistResponseCookies(ctx, c, client, req, resp, workDir, stdout, stderr); err != nil {
			return err
		}
		if req.WriteOut != "" {
			fmt.Fprint(stdout, expandWriteOut(req.WriteOut, resp, written))
		}
		c.emitArtifact(ctx, traffic.FlowFromHTTP(resp.Request, resp, nil, nil), written)
		return nil
	}
}

func (c *Command) failResponse(ctx context.Context, client *http.Client, req *Request, resp *http.Response, workDir string, stdout, stderr io.Writer) error {
	if err := persistResponseCookies(ctx, c, client, req, resp, workDir, stdout, stderr); err != nil {
		return err
	}
	if req.WriteOut != "" {
		fmt.Fprint(stdout, expandWriteOut(req.WriteOut, resp, 0))
	}
	c.emitArtifact(ctx, traffic.FlowFromHTTP(resp.Request, resp, nil, nil), 0)
	return fmt.Errorf("curl: (22) The requested URL returned error: %s", resp.Status)
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (c *Command) buildClient(proxyURL, caPath string, req *Request) (*http.Client, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	switch {
	case req.Insecure:
		tlsConfig.InsecureSkipVerify = true
	case caPath != "":
		pool, err := caPool(caPath)
		if err != nil {
			return nil, err
		}
		tlsConfig.RootCAs = pool
	}

	dialTimeout := req.ConnectTimeout
	if dialTimeout == 0 {
		dialTimeout = 30 * time.Second
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	dialContext := dialer.DialContext
	var proxyAddress *url.URL
	if proxyURL != "" {
		var err error
		proxyAddress, err = url.Parse(proxyURL)
		if err != nil || proxyAddress.Hostname() == "" {
			return nil, fmt.Errorf("curl: invalid proxy URL")
		}
	}
	mapped := len(req.Resolve) > 0 || len(req.ConnectTo) > 0
	if mapped {
		var err error
		dialContext, err = mappedDialer(req, proxyAddress, tlsConfig, dialTimeout)
		if err != nil {
			return nil, err
		}
	}
	forceHTTP2 := req.HTTP2 || !req.HTTP11
	transport := &http.Transport{
		TLSClientConfig:   tlsConfig,
		DialContext:       dialContext,
		ForceAttemptHTTP2: forceHTTP2,
		// Trace the bytes delivered by the transport rather than an implicit
		// auto-decompressed gzip stream. An explicit Accept-Encoding header is
		// still honored; this only disables Go's automatic compression behavior
		// while --trace-ascii is active.
		DisableCompression:  req.TraceASCII != "",
		MaxIdleConns:        100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: dialTimeout,
	}
	if proxyAddress != nil && !mapped {
		transport.Proxy = http.ProxyURL(proxyAddress)
	}

	jar, _ := cookiejar.New(nil)
	maxRedirs := req.MaxRedirs
	client := &http.Client{
		Transport: transport,
		Jar:       jar,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if !req.Follow {
				return http.ErrUseLastResponse
			}
			if maxRedirs >= 0 && len(via) >= maxRedirs {
				return fmt.Errorf("curl: (47) Maximum (%d) redirects followed", maxRedirs)
			}
			return nil
		},
	}
	return client, nil
}

// caPool builds a root pool seeded from the system pool plus the hub CA, so the
// tool trusts intercepted HTTPS without losing trust in the rest of the world.
func caPool(caPath string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("curl: read CA bundle: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("curl: CA bundle %q contained no certificates", caPath)
	}
	return pool, nil
}

func readCurlInput(ctx context.Context, workDir, path string, stdin io.Reader) ([]byte, error) {
	raw, err := toolargs.ReadInputBytes(ctx, toolargs.ResolvePath(path, workDir), stdin)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("curl: (26) Failed to open %q: %w", path, err)
	}
	return raw, nil
}

// buildBody assembles the request body from -d parts or -F parts. With -G the
// data is folded into the URL query and no body is sent. Parse already rejects
// combining -d with -F and -G with -F.
func buildBody(ctx context.Context, req *Request, target *url.URL, workDir string, stdin io.Reader) (io.Reader, string, error) {
	if len(req.Form) > 0 {
		return buildForm(ctx, req.Form, workDir, stdin)
	}
	if len(req.Data) == 0 {
		return nil, "", nil
	}
	segments := make([]string, 0, len(req.Data))
	for _, part := range req.Data {
		value := part.Value
		if part.File {
			raw, err := readCurlInput(ctx, workDir, part.Value, stdin)
			if err != nil {
				return nil, "", err
			}
			value = string(raw)
			if !part.Binary && !part.URLEncode {
				// Non-binary -d strips line breaks from file content, like curl.
				value = strings.NewReplacer("\r", "", "\n", "").Replace(value)
			}
		}
		if part.URLEncode {
			var err error
			value, err = encodeDataValue(ctx, value, part.File, workDir, stdin)
			if err != nil {
				return nil, "", err
			}
		}
		segments = append(segments, value)
	}
	joined := strings.Join(segments, "&")

	if req.Get {
		// curl appends -d data to the query verbatim (no re-encoding); encoding
		// is --data-urlencode's job, applied above.
		if target.RawQuery == "" {
			target.RawQuery = joined
		} else {
			target.RawQuery += "&" + joined
		}
		return nil, "", nil
	}
	return strings.NewReader(joined), "application/x-www-form-urlencoded", nil
}

// encodeDataValue applies --data-urlencode semantics to one part: the name
// before the first '=' stays verbatim while the content is percent-encoded;
// name@file (unreachable when File is already set) reads and encodes a file.
func encodeDataValue(ctx context.Context, value string, fromFile bool, workDir string, stdin io.Reader) (string, error) {
	if fromFile {
		return pctEncode(value), nil
	}
	if name, content, ok := strings.Cut(value, "="); ok {
		return name + "=" + pctEncode(content), nil
	}
	if name, path, ok := strings.Cut(value, "@"); ok && name != "" {
		raw, err := readCurlInput(ctx, workDir, path, stdin)
		if err != nil {
			return "", err
		}
		return name + "=" + pctEncode(string(raw)), nil
	}
	return pctEncode(value), nil
}

// pctEncode percent-encodes every byte outside the RFC 3986 unreserved set,
// matching curl's --data-urlencode (space becomes %20, not +).
func pctEncode(s string) string {
	const upperhex = "0123456789ABCDEF"
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			sb.WriteByte(c)
		default:
			sb.WriteByte('%')
			sb.WriteByte(upperhex[c>>4])
			sb.WriteByte(upperhex[c&0xF])
		}
	}
	return sb.String()
}

// buildForm assembles a multipart/form-data body from -F parts.
func buildForm(ctx context.Context, parts []FormPart, workDir string, stdin io.Reader) (io.Reader, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, part := range parts {
		switch {
		case part.File:
			data, err := readCurlInput(ctx, workDir, part.Value, stdin)
			if err != nil {
				return nil, "", err
			}
			header := make(textproto.MIMEHeader)
			header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`,
				formQuoteEscape.Replace(part.Name), formQuoteEscape.Replace(filepath.Base(part.Value))))
			ct := part.Type
			if ct == "" {
				ct = mime.TypeByExtension(filepath.Ext(part.Value))
			}
			if ct == "" {
				ct = "application/octet-stream"
			}
			header.Set("Content-Type", ct)
			pw, err := w.CreatePart(header)
			if err != nil {
				return nil, "", fmt.Errorf("curl: form part %q: %w", part.Name, err)
			}
			if _, err := pw.Write(data); err != nil {
				return nil, "", fmt.Errorf("curl: form part %q: %w", part.Name, err)
			}
		case part.Content:
			data, err := readCurlInput(ctx, workDir, part.Value, stdin)
			if err != nil {
				return nil, "", err
			}
			// name=<file keeps the text but drops line breaks, like curl.
			value := strings.NewReplacer("\r", "", "\n", "").Replace(string(data))
			if err := w.WriteField(part.Name, value); err != nil {
				return nil, "", fmt.Errorf("curl: form part %q: %w", part.Name, err)
			}
		default:
			if err := w.WriteField(part.Name, part.Value); err != nil {
				return nil, "", fmt.Errorf("curl: form part %q: %w", part.Name, err)
			}
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", fmt.Errorf("curl: close multipart body: %w", err)
	}
	return &buf, w.FormDataContentType(), nil
}

var formQuoteEscape = strings.NewReplacer("\\", "\\\\", `"`, "\\\"")

func applyHeaders(httpReq *http.Request, req *Request, contentType string) {
	set := make(map[string]bool)
	for _, h := range req.Headers {
		canonical := http.CanonicalHeaderKey(h.Name)
		set[canonical] = true
		switch {
		case h.Remove:
			httpReq.Header.Del(canonical)
		case canonical == "Host":
			httpReq.Host = h.Value
		default:
			httpReq.Header.Add(canonical, h.Value)
		}
	}

	if req.UserAgent != "" {
		httpReq.Header.Set("User-Agent", req.UserAgent)
		set["User-Agent"] = true
	}
	if req.Referer != "" {
		httpReq.Header.Set("Referer", req.Referer)
		set["Referer"] = true
	}
	if req.User != "" {
		token := base64.StdEncoding.EncodeToString([]byte(req.User))
		httpReq.Header.Set("Authorization", "Basic "+token)
		set["Authorization"] = true
	}
	if contentType != "" && !set["Content-Type"] {
		httpReq.Header.Set("Content-Type", contentType)
		set["Content-Type"] = true
	}

	// Fill browser defaults only where the caller was silent.
	if !set["User-Agent"] {
		httpReq.Header.Set("User-Agent", chromeUserAgent)
	}
	for _, d := range browserDefaults {
		if !set[http.CanonicalHeaderKey(d.Name)] {
			httpReq.Header.Set(d.Name, d.Value)
		}
	}
}

func outputWriter(ctx context.Context, req *Request, workDir string, stdout, stderr io.Writer) (io.Writer, func(), error) {
	if req.Output == "" {
		return stdout, func() {}, nil
	}
	path := toolargs.ResolvePath(req.Output, workDir)
	w, err := toolargs.OpenOutput(ctx, path, false, stdout, stderr)
	if err != nil {
		return nil, nil, fmt.Errorf("curl: (23) Failed to create %q: %w", req.Output, err)
	}
	return w, func() { _ = w.Close() }, nil
}

type capturingTransport struct {
	base      http.RoundTripper
	responses *[]http.Response
	trace     *asciiTrace
}

func (t *capturingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.trace != nil {
		header, body := traceRequestParts(req)
		t.trace.block("=>", "Send header", header)
		if len(body) > 0 {
			t.trace.block("=>", "Send data", body)
		}
	}
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp != nil && t.responses != nil {
		captured := *resp
		captured.Body = nil
		captured.Header = resp.Header.Clone()
		*t.responses = append(*t.responses, captured)
	}
	if err == nil && resp != nil && t.trace != nil {
		for _, header := range traceResponseHeaderBlocks(resp) {
			t.trace.block("<=", "Recv header", header)
		}
		if resp.Body != nil {
			resp.Body = &traceReadCloser{ReadCloser: resp.Body, trace: t.trace}
		}
	}
	return resp, err
}

// asciiTrace is the local diagnostic writer used by --trace-ascii. It is kept
// separate from the Hub observation path: tracing copies the request and
// response but never changes attribution or transport routing.
type asciiTrace struct {
	mu     sync.Mutex
	w      io.Writer
	closef func() error
}

func openASCIITrace(ctx context.Context, path, workDir string, stdout, stderr io.Writer) (*asciiTrace, error) {
	if path == "" {
		return nil, nil
	}
	if path == "%" {
		return &asciiTrace{w: stderr}, nil
	}
	w, err := toolargs.OpenOutput(ctx, toolargs.ResolvePath(path, workDir), false, stdout, stderr)
	if err != nil {
		return nil, fmt.Errorf("curl: (23) Failed to create trace-ascii %q: %w", path, err)
	}
	return &asciiTrace{w: w, closef: w.Close}, nil
}

func (t *asciiTrace) Close() error {
	if t == nil || t.closef == nil {
		return nil
	}
	return t.closef()
}

func (t *asciiTrace) info(format string, args ...any) {
	t.writef("== Info: "+format+"\n", args...)
}

func (t *asciiTrace) writef(format string, args ...any) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, _ = fmt.Fprintf(t.w, format, args...)
}

// block renders the same useful shape as curl's ASCII trace: a direction and
// event line followed by 64-byte offset rows with non-printable bytes shown as
// dots. CRLF pairs become line breaks while offsets continue to count the raw
// bytes, matching libcurl's ASCII dump callback. The wire bytes are
// intentionally kept local and are never emitted as an HTTP artifact.
func (t *asciiTrace) block(direction, event string, data []byte) {
	if t == nil {
		return
	}
	const width = 64
	t.mu.Lock()
	defer t.mu.Unlock()
	fmt.Fprintf(t.w, "%s %s, %d bytes (0x%x)\n", direction, event, len(data), len(data))
	for offset := 0; offset < len(data); {
		lineOffset := offset
		line := make([]byte, 0, width)
		nextOffset := offset + width
		for column := 0; column < width && offset+column < len(data); column++ {
			if offset+column+1 < len(data) && data[offset+column] == '\r' && data[offset+column+1] == '\n' {
				// libcurl removes CRLF from the visible row but advances the
				// offset by both raw bytes.
				nextOffset = offset + column + 2
				break
			}
			value := data[offset+column]
			if value >= 0x20 && value < 0x80 {
				line = append(line, value)
			} else {
				line = append(line, '.')
			}
			if offset+column+2 < len(data) && data[offset+column+1] == '\r' && data[offset+column+2] == '\n' {
				nextOffset = offset + column + 3
				break
			}
		}
		if len(line) > 0 {
			fmt.Fprintf(t.w, "%04x: %s\n", lineOffset, line)
		}
		offset = nextOffset
	}
}

type traceReadCloser struct {
	io.ReadCloser
	trace *asciiTrace
}

func (r *traceReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 && r.trace != nil {
		r.trace.block("<=", "Recv data", p[:n])
	}
	return n, err
}

func traceRequestParts(req *http.Request) (header, body []byte) {
	if req == nil {
		return nil, nil
	}
	if req.GetBody != nil {
		if bodyReader, err := req.GetBody(); err == nil {
			body, _ = io.ReadAll(bodyReader)
			_ = bodyReader.Close()
		}
	}
	var buf bytes.Buffer
	proto := req.Proto
	if proto == "" {
		proto = "HTTP/1.1"
	}
	uri := "/"
	if req.URL != nil {
		uri = req.URL.RequestURI()
		if uri == "" {
			uri = "/"
		}
	}
	host := req.Host
	if host == "" && req.URL != nil {
		host = req.URL.Host
	}
	fmt.Fprintf(&buf, "%s %s %s\r\n", req.Method, uri, proto)
	fmt.Fprintf(&buf, "Host: %s\r\n", host)
	_ = req.Header.Write(&buf)
	if len(body) > 0 && req.ContentLength >= 0 && req.Header.Get("Content-Length") == "" {
		fmt.Fprintf(&buf, "Content-Length: %d\r\n", req.ContentLength)
	}
	buf.WriteString("\r\n")
	return buf.Bytes(), body
}

func traceResponseHeaders(resp *http.Response) []byte {
	if resp == nil {
		return nil
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%s %s\r\n", resp.Proto, resp.Status)
	_ = resp.Header.Write(&buf)
	buf.WriteString("\r\n")
	return buf.Bytes()
}

// traceResponseHeaderBlocks mirrors libcurl's usual debug callback granularity:
// the status line, each response header, and the terminating CRLF are separate
// HEADER_IN blocks. Keeping the aggregate serializer above is useful for tests
// and makes the wire representation easy to inspect before splitting.
func traceResponseHeaderBlocks(resp *http.Response) [][]byte {
	raw := traceResponseHeaders(resp)
	if len(raw) == 0 {
		return nil
	}
	blocks := make([][]byte, 0, 1+len(resp.Header))
	for start := 0; start < len(raw); {
		relEnd := bytes.Index(raw[start:], []byte("\r\n"))
		if relEnd < 0 {
			blocks = append(blocks, append([]byte(nil), raw[start:]...))
			break
		}
		end := start + relEnd + 2
		blocks = append(blocks, append([]byte(nil), raw[start:end]...))
		start = end
	}
	return blocks
}

func dumpResponseHeaders(ctx context.Context, req *Request, responses []http.Response, workDir string, stdout, stderr io.Writer, appendHeaders bool) error {
	if req.DumpHeader == "" {
		return nil
	}
	path := toolargs.ResolvePath(req.DumpHeader, workDir)
	w, err := toolargs.OpenOutput(ctx, path, appendHeaders, stdout, stderr)
	if err != nil {
		return fmt.Errorf("curl: (23) Failed to create dump-header %q: %w", req.DumpHeader, err)
	}
	for i := range responses {
		writeStatusAndHeaders(w, &responses[i])
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("curl: (23) Failed to close dump-header %q: %w", req.DumpHeader, err)
	}
	return nil
}

func persistResponseCookies(ctx context.Context, c *Command, client *http.Client, req *Request, resp *http.Response, workDir string, stdout, stderr io.Writer) error {
	if req.CookieJar == "" {
		return nil
	}
	if resp == nil || resp.Request == nil {
		return nil
	}
	targetPath := toolargs.ResolvePath(req.CookieJar, workDir)
	if err := writeCookieJar(ctx, client.Jar, resp.Request.URL, targetPath, stdout, stderr); err != nil && !req.Silent {
		c.Logger.Warnf("curl: write cookie jar: %s", err)
	}
	return nil
}

// copyResponse keeps the normal io.Copy fast path while making -N meaningful
// for writers that expose Flush. net/http response bodies are already streamed;
// this loop only adds an explicit flush after each chunk when requested.
func copyResponse(dst io.Writer, src io.Reader, noBuffer bool) (int64, error) {
	if !noBuffer {
		return io.Copy(dst, src)
	}
	buf := make([]byte, 32*1024)
	var written int64
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			m, writeErr := dst.Write(buf[:n])
			written += int64(m)
			if writeErr != nil {
				return written, writeErr
			}
			if m != n {
				return written, io.ErrShortWrite
			}
			flushWriter(dst)
		}
		if readErr != nil {
			if readErr == io.EOF {
				return written, nil
			}
			return written, readErr
		}
	}
}

type flusher interface{ Flush() }

func flushWriter(w io.Writer) {
	if f, ok := w.(flusher); ok {
		f.Flush()
	}
}

func makeResolveMap(entries []ResolveEntry) map[string]ResolveEntry {
	resolved := make(map[string]ResolveEntry, len(entries))
	for _, entry := range entries {
		key := resolveKey(entry.Host, entry.Port)
		// The last --resolve entry for a host/port wins, matching curl's
		// resolver table. A leading '+' only changes the DNS-cache lifetime;
		// this client resolves per invocation, so Temporary is informational.
		resolved[key] = entry
	}
	return resolved
}

func lookupResolve(entries map[string]ResolveEntry, host, port string) (ResolveEntry, bool) {
	for _, key := range []string{
		resolveKey(host, port),
		resolveKey("*", port),
		resolveKey(host, "*"),
		resolveKey("*", "*"),
	} {
		if entry, ok := entries[key]; ok {
			return entry, true
		}
	}
	return ResolveEntry{}, false
}

func resolveKey(host, port string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return host + ":" + strings.TrimSpace(port)
}

func (c *Command) emitArtifact(ctx context.Context, flow *traffic.Flow, size int64) {
	if c.Events == nil || flow == nil || flow.GetRequest() == nil || flow.GetResponse() == nil {
		return
	}
	summary := struct {
		URL         string `json:"url"`
		Status      int    `json:"status"`
		ContentType string `json:"content_type,omitempty"`
		BodyLength  int64  `json:"body_length"`
	}{
		URL:         flow.GetRequest().GetUrl(),
		Status:      int(flow.GetResponse().GetStatusCode()),
		ContentType: headerValue(flow.GetResponse().GetHeaders(), "Content-Type"),
		BodyLength:  size,
	}
	// The compact observation follows CSTX's spray artifact schema. The event
	// emitter records the producer independently.
	c.EmitArtifactCtx(ctx, "spray", toolpb.ArtifactKindWeb, summary.URL, summary)
}

func headerValue(headers []*traffic.Header, name string) string {
	for _, h := range headers {
		if h != nil && strings.EqualFold(h.GetName(), name) {
			return h.GetValue()
		}
	}
	return ""
}

// normalizeCurlURLPath implements the URL dot-segment cleanup performed by
// curl unless --path-as-is is selected. Dot segments are recognized after
// unescaping the segment, so encoded forms such as %2e%2e behave like .. while
// other escapes remain intact in the request target.
func normalizeCurlURLPath(u *url.URL) {
	raw := u.EscapedPath()
	if raw == "" {
		u.Path = "/"
		u.RawPath = ""
		return
	}
	trailingSlash := strings.HasSuffix(raw, "/")
	parts := strings.Split(raw, "/")
	out := make([]string, 0, len(parts))
	for i, part := range parts {
		if i == 0 {
			// Absolute HTTP URLs always have a leading slash. Keep an empty
			// first segment so joining below preserves that invariant.
			out = append(out, part)
			continue
		}
		switch dotSegment(part) {
		case ".":
			if i == len(parts)-1 {
				trailingSlash = true
			}
		case "..":
			if i == len(parts)-1 {
				trailingSlash = true
			}
			if len(out) > 1 {
				// Pop one segment, including an empty segment. This is why
				// /a//../b becomes /a/b rather than /b.
				out = out[:len(out)-1]
			}
		case "":
			// curl collapses duplicate slashes at the beginning of an HTTP
			// path, while preserving empty segments in the middle.
			if len(out) == 1 {
				continue
			}
			out = append(out, part)
		default:
			out = append(out, part)
		}
	}
	cleaned := strings.Join(out, "/")
	if cleaned == "" {
		cleaned = "/"
	}
	if trailingSlash && cleaned != "/" && !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	decoded, err := url.PathUnescape(cleaned)
	if err != nil {
		// Keep the original URL if it contains malformed escaping; the request
		// constructor will return curl's normal URL error downstream.
		return
	}
	u.Path = decoded
	if decoded == cleaned {
		u.RawPath = ""
	} else {
		u.RawPath = cleaned
	}
}

func dotSegment(raw string) string {
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return raw
	}
	if decoded == "." || decoded == ".." {
		return decoded
	}
	return raw
}

func writeStatusAndHeaders(w io.Writer, resp *http.Response) {
	fmt.Fprintf(w, "%s %s\r\n", resp.Proto, resp.Status)
	_ = resp.Header.Write(w)
	fmt.Fprint(w, "\r\n")
}

func writeVerboseRequest(w io.Writer, req *http.Request) {
	fmt.Fprintf(w, "> %s %s %s\r\n", req.Method, req.URL.RequestURI(), req.Proto)
	fmt.Fprintf(w, "> Host: %s\r\n", req.Host)
	for name, values := range req.Header {
		for _, v := range values {
			fmt.Fprintf(w, "> %s: %s\r\n", name, v)
		}
	}
	fmt.Fprint(w, ">\r\n")
}

func writeVerboseResponse(w io.Writer, resp *http.Response) {
	fmt.Fprintf(w, "< %s %s\r\n", resp.Proto, resp.Status)
	for name, values := range resp.Header {
		for _, v := range values {
			fmt.Fprintf(w, "< %s: %s\r\n", name, v)
		}
	}
	fmt.Fprint(w, "<\r\n")
}

// expandWriteOut supports the curl -w variables the agent uses most.
func expandWriteOut(format string, resp *http.Response, size int64) string {
	redirects := 0
	for request := resp.Request; request != nil && request.Response != nil; request = request.Response.Request {
		redirects++
	}
	replacer := strings.NewReplacer(
		"%{http_code}", strconv.Itoa(resp.StatusCode),
		"%{response_code}", strconv.Itoa(resp.StatusCode),
		"%{url_effective}", resp.Request.URL.String(),
		"%{content_type}", resp.Header.Get("Content-Type"),
		"%{size_download}", strconv.FormatInt(size, 10),
		"%{num_redirects}", strconv.Itoa(redirects),
		"\\n", "\n", "\\t", "\t", "\\r", "\r",
	)
	return replacer.Replace(format)
}
