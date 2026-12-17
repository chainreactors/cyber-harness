package search

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/core/truncate"
	"github.com/chainreactors/cyber/tools/toolargs"
)

const (
	fetchTimeout   = 60 * time.Second
	maxFetchBody   = truncate.MaxFetchBody
	errPreviewLen  = 500
	errPreviewRead = 32 << 10
	maxURLLength   = 2000
	maxRedirects   = 10
	fetchUserAgent = "Mozilla/5.0 (compatible; cyber/1.0; +https://github.com/chainreactors/cyber-harness)"

	cacheTTL      = 15 * time.Minute
	maxCacheBytes = 50 * 1024 * 1024
)

// ---------------------------------------------------------------------------
// URL cache
// ---------------------------------------------------------------------------

type cacheEntry struct {
	content     string
	contentType string
	binary      bool
	bytes       int
	code        int
	codeText    string
	size        int
	fetchedAt   time.Time
}

type urlCache struct {
	mu        sync.Mutex
	entries   map[string]*cacheEntry
	order     []string
	totalSize int
}

func newURLCache() *urlCache {
	return &urlCache{entries: make(map[string]*cacheEntry)}
}

func (c *urlCache) Get(key string) (*cacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if time.Since(e.fetchedAt) > cacheTTL {
		c.removeLocked(key)
		return nil, false
	}
	c.touchLocked(key)
	return e, true
}

func (c *urlCache) Set(key string, e *cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if old, ok := c.entries[key]; ok {
		c.totalSize -= old.size
		delete(c.entries, key)
		c.removeFromOrderLocked(key)
	}

	for c.totalSize+e.size > maxCacheBytes && len(c.order) > 0 {
		victim := c.order[0]
		c.order = c.order[1:]
		if v, ok := c.entries[victim]; ok {
			c.totalSize -= v.size
			delete(c.entries, victim)
		}
	}

	c.entries[key] = e
	c.order = append(c.order, key)
	c.totalSize += e.size
}

func (c *urlCache) removeLocked(key string) {
	if e, ok := c.entries[key]; ok {
		c.totalSize -= e.size
		delete(c.entries, key)
	}
	c.removeFromOrderLocked(key)
}

func (c *urlCache) touchLocked(key string) {
	c.removeFromOrderLocked(key)
	c.order = append(c.order, key)
}

func (c *urlCache) removeFromOrderLocked(key string) {
	for i, existing := range c.order {
		if existing == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

func (c *urlCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]*cacheEntry)
	c.order = nil
	c.totalSize = 0
}

// ---------------------------------------------------------------------------
// FetchCommand
// ---------------------------------------------------------------------------

type FetchCommand struct {
	cache *urlCache
	proxy string
	ca    string
}

func (c *FetchCommand) Name() string { return "fetch" }

func (c *FetchCommand) Usage() string {
	return `fetch <url> [--extract <hint>]

Fetch a URL and return the content as readable text.
Useful for reading advisories, documentation, and vulnerability details.`
}

func NewFetchCommand() *FetchCommand {
	return &FetchCommand{
		cache: newURLCache(),
	}
}

// WithProxy sets the startup fallback. Each Run still resolves the
// call-scoped Runner environment before constructing its private client.
func (c *FetchCommand) WithProxy(proxy string) *FetchCommand {
	c.proxy = proxy
	return c
}

func (c *FetchCommand) WithProxyCA(ca string) *FetchCommand {
	c.ca = ca
	return c
}

func fetchClientForProxy(ctx context.Context, workDir, proxy, caPath string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck // DefaultTransport is always *http.Transport
	// Never inherit an ambient process proxy; the invocation's resolved route is
	// the sole egress authority for this request.
	transport.Proxy = nil
	proxy = strings.TrimSpace(proxy)
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Scheme == "" || u.Host == "" {
			if err == nil {
				err = fmt.Errorf("expected URL with scheme and host")
			}
			return nil, fmt.Errorf("fetch: invalid proxy %q: %w", proxy, err)
		}
		transport.Proxy = http.ProxyURL(u)
	}
	if caPath = strings.TrimSpace(caPath); caPath != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		pem, err := toolargs.ReadInputBytes(ctx, toolargs.ResolvePath(caPath, workDir), nil)
		if err != nil {
			return nil, fmt.Errorf("fetch: read CA bundle %q: %w", caPath, err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("fetch: CA bundle %q contains no certificates", caPath)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   fetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func (c *FetchCommand) ClearCache() { c.cache.Clear() }

func (c *FetchCommand) Run(ctx context.Context, execution *coretool.Execution) (_ any, err error) {
	defer telemetry.RecoverAsError("fetch", &err)
	args := execution.Args
	rawURL, extract, err := parseFetchArgs(args)
	if errors.Is(err, errFetchHelp) {
		fmt.Fprintln(execution.Stdout, c.Usage())
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	normalizedURL, err := normalizeURL(rawURL)
	if err != nil {
		return nil, err
	}
	if err := validateURL(normalizedURL); err != nil {
		return nil, err
	}

	if cached, ok := c.cache.Get(normalizedURL); ok {
		if cached.binary {
			fmt.Fprint(execution.Stdout, formatBinaryOutput(normalizedURL, cached))
			return nil, nil
		}
		fmt.Fprint(execution.Stdout, formatFetchOutput(normalizedURL, cached, extract))
		return nil, nil
	}

	egress := coretool.ResolveExecutionEgress(execution, c.proxy)
	workDir := toolargs.ExecutionDir(ctx, execution.Dir, "")
	client, err := fetchClientForProxy(ctx, workDir, egress.ProxyURL, egress.CAPath)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	result, redir, err := c.fetchWithRedirects(ctx, client, normalizedURL, 0)
	if err != nil {
		return nil, err
	}

	if redir != nil {
		fmt.Fprint(execution.Stdout, formatRedirectMessage(redir))
		return nil, nil
	}

	if isBinaryContentType(result.contentType) {
		entry := &cacheEntry{
			contentType: result.contentType,
			binary:      true,
			bytes:       result.bytes,
			code:        result.code,
			codeText:    result.codeText,
			size:        binaryCacheEntrySize(result),
			fetchedAt:   time.Now(),
		}
		c.cache.Set(normalizedURL, entry)
		fmt.Fprint(execution.Stdout, formatBinaryOutput(normalizedURL, entry))
		return nil, nil
	}

	content := result.body
	if strings.Contains(result.contentType, "text/html") || strings.Contains(result.contentType, "application/xhtml") {
		content = htmlToMarkdown(content)
	}

	entry := &cacheEntry{
		content:     content,
		contentType: result.contentType,
		bytes:       result.bytes,
		code:        result.code,
		codeText:    result.codeText,
		size:        len(content),
		fetchedAt:   time.Now(),
	}
	c.cache.Set(normalizedURL, entry)

	fmt.Fprint(execution.Stdout, formatFetchOutput(normalizedURL, entry, extract))
	return nil, nil
}

// ---------------------------------------------------------------------------
// Redirect handling
// ---------------------------------------------------------------------------

type fetchResult struct {
	body        string
	contentType string
	bytes       int
	code        int
	codeText    string
}

type redirectInfo struct {
	originalURL string
	redirectURL string
	statusCode  int
}

func (c *FetchCommand) fetchWithRedirects(ctx context.Context, client *http.Client, targetURL string, depth int) (*fetchResult, *redirectInfo, error) {
	if depth > maxRedirects {
		return nil, nil, fmt.Errorf("too many redirects (exceeded %d)", maxRedirects)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", fetchUserAgent)
	req.Header.Set("Accept", "text/markdown, text/html, text/plain, */*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9,zh-CN;q=0.8,zh;q=0.7")

	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch failed: %w", err)
	}
	defer resp.Body.Close()

	if isRedirectStatus(resp.StatusCode) {
		location := resp.Header.Get("Location")
		if location == "" {
			return nil, nil, fmt.Errorf("redirect missing Location header")
		}
		redirectURL, err := resolveRedirectURL(targetURL, location)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve redirect: %w", err)
		}

		if isPermittedRedirect(targetURL, redirectURL) {
			return c.fetchWithRedirects(ctx, client, redirectURL, depth+1)
		}
		return nil, &redirectInfo{
			originalURL: targetURL,
			redirectURL: redirectURL,
			statusCode:  resp.StatusCode,
		}, nil
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("HTTP %d %s%s", resp.StatusCode, http.StatusText(resp.StatusCode), errorBodyPreview(resp))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBody))
	if err != nil {
		return nil, nil, fmt.Errorf("read body: %w", err)
	}

	return &fetchResult{
		body:        string(body),
		contentType: resp.Header.Get("Content-Type"),
		bytes:       len(body),
		code:        resp.StatusCode,
		codeText:    http.StatusText(resp.StatusCode),
	}, nil, nil
}

func errorBodyPreview(resp *http.Response) string {
	contentType := resp.Header.Get("Content-Type")
	if isBinaryContentType(contentType) {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, errPreviewRead))
	if err != nil || len(body) == 0 {
		return ""
	}
	if contentType == "" && isBinaryContentType(http.DetectContentType(body)) {
		return ""
	}
	content := string(body)
	if strings.Contains(contentType, "text/html") || strings.Contains(contentType, "application/xhtml") {
		content = htmlToMarkdown(content)
	}
	preview := truncate.Clip(content, errPreviewLen)
	if preview == "" {
		return ""
	}
	return "\nBody preview: " + preview
}

func isRedirectStatus(code int) bool {
	return code == 301 || code == 302 || code == 303 || code == 307 || code == 308
}

func resolveRedirectURL(base, location string) (string, error) {
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(location)
	if err != nil {
		return "", err
	}
	return baseURL.ResolveReference(ref).String(), nil
}

func isPermittedRedirect(originalURL, redirectURL string) bool {
	orig, err := url.Parse(originalURL)
	if err != nil {
		return false
	}
	redir, err := url.Parse(redirectURL)
	if err != nil {
		return false
	}
	if orig.Scheme != redir.Scheme {
		return false
	}
	if orig.Port() != redir.Port() {
		return false
	}
	if redir.User != nil {
		return false
	}
	return stripWWW(orig.Hostname()) == stripWWW(redir.Hostname())
}

func stripWWW(host string) string {
	return strings.TrimPrefix(strings.ToLower(host), "www.")
}

// ---------------------------------------------------------------------------
// URL validation
// ---------------------------------------------------------------------------

func normalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	} else if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("URL must include a hostname")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("unsupported URL scheme %q (supported: http, https)", parsed.Scheme)
	}
	return parsed.String(), nil
}

func validateURL(normalized string) error {
	if len(normalized) > maxURLLength {
		return fmt.Errorf("URL too long (%d chars, max %d)", len(normalized), maxURLLength)
	}
	parsed, err := url.Parse(normalized)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.User != nil {
		return fmt.Errorf("URL must not contain username or password")
	}
	parts := strings.Split(parsed.Hostname(), ".")
	if len(parts) < 2 {
		return fmt.Errorf("URL hostname must have at least two parts (got %q)", parsed.Hostname())
	}
	return nil
}

// ---------------------------------------------------------------------------
// Binary content detection
// ---------------------------------------------------------------------------

func isBinaryContentType(ct string) bool {
	ct = strings.ToLower(ct)
	for _, prefix := range []string{
		"image/",
		"audio/",
		"video/",
		"application/pdf",
		"application/zip",
		"application/gzip",
		"application/x-tar",
		"application/x-7z",
		"application/x-rar",
		"application/octet-stream",
		"application/x-executable",
		"application/x-mach-binary",
		"application/java-archive",
		"application/wasm",
	} {
		if strings.HasPrefix(ct, prefix) || strings.Contains(ct, prefix) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Output formatting
// ---------------------------------------------------------------------------

func formatFetchOutput(fetchedURL string, entry *cacheEntry, extract string) string {
	content := entry.content
	if strings.TrimSpace(extract) != "" {
		content = extractRelevantContent(content, extract)
	}

	if tr := truncate.Head(content, truncate.Options{MaxBytes: truncate.MaxContentLength}); tr.Truncated {
		content = tr.Content + fmt.Sprintf(
			"\n\n[Content truncated: showing %d/%d lines (%s of %s). Use --extract to focus on specific content.]",
			tr.OutputLines, tr.TotalLines, truncate.FormatSize(tr.OutputBytes), truncate.FormatSize(tr.TotalBytes))
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Fetched: %s\n", fetchedURL))
	sb.WriteString(fmt.Sprintf("Status: %d %s\n", entry.code, entry.codeText))
	sb.WriteString(fmt.Sprintf("Content-Type: %s\n", entry.contentType))
	sb.WriteString(fmt.Sprintf("Size: %d bytes\n", entry.bytes))
	sb.WriteString("---\n\n")
	sb.WriteString(content)
	return sb.String()
}

func formatBinaryOutput(fetchedURL string, entry *cacheEntry) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Fetched: %s\n", fetchedURL))
	sb.WriteString(fmt.Sprintf("Status: %d %s\n", entry.code, entry.codeText))
	sb.WriteString(fmt.Sprintf("Content-Type: %s\n", entry.contentType))
	sb.WriteString(fmt.Sprintf("Size: %d bytes\n", entry.bytes))
	sb.WriteString("---\n\n")
	sb.WriteString(fmt.Sprintf("[Binary content: %s, %d bytes. Download the file to inspect it.]", entry.contentType, entry.bytes))
	return sb.String()
}

func binaryCacheEntrySize(result *fetchResult) int {
	return len(result.contentType) + len(result.codeText) + 64
}

func formatRedirectMessage(redir *redirectInfo) string {
	statusText := http.StatusText(redir.statusCode)
	var sb strings.Builder
	sb.WriteString("REDIRECT DETECTED: The URL redirects to a different host.\n\n")
	sb.WriteString(fmt.Sprintf("Original URL: %s\n", redir.originalURL))
	sb.WriteString(fmt.Sprintf("Redirect URL: %s\n", redir.redirectURL))
	sb.WriteString(fmt.Sprintf("Status: %d %s\n\n", redir.statusCode, statusText))
	sb.WriteString(fmt.Sprintf("To fetch the redirected content, run:\n  search fetch %s", redir.redirectURL))
	return sb.String()
}

// ---------------------------------------------------------------------------
// Argument parsing
// ---------------------------------------------------------------------------

var errFetchHelp = errors.New("search fetch: help requested")

func parseFetchArgs(args []string) (rawURL, extract string, err error) {
	var extractParts []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			return "", "", errFetchHelp
		case "--extract":
			if i+1 >= len(args) {
				return "", "", fmt.Errorf("search fetch: --extract requires a value")
			}
			i++
			extract = args[i]
		default:
			if strings.HasPrefix(args[i], "-") {
				return "", "", fmt.Errorf("search fetch: unknown flag: %s", args[i])
			}
			if rawURL == "" {
				rawURL = args[i]
			} else {
				extractParts = append(extractParts, args[i])
			}
		}
	}

	if rawURL == "" {
		return "", "", fmt.Errorf("search fetch: url is required\n\nUsage: search fetch <url> [--extract <hint>]")
	}
	if extract == "" && len(extractParts) > 0 {
		extract = strings.Join(extractParts, " ")
	}
	return rawURL, extract, nil
}

// ---------------------------------------------------------------------------
// HTML → Markdown conversion
// ---------------------------------------------------------------------------

var (
	stripScriptRe   = regexp.MustCompile(`(?si)<script[^>]*>.*?</script>`)
	stripStyleRe    = regexp.MustCompile(`(?si)<style[^>]*>.*?</style>`)
	stripNoscriptRe = regexp.MustCompile(`(?si)<noscript[^>]*>.*?</noscript>`)
	stripSvgRe      = regexp.MustCompile(`(?si)<svg[^>]*>.*?</svg>`)
	stripIframeRe   = regexp.MustCompile(`(?si)<iframe[^>]*>.*?</iframe>`)
	stripObjectRe   = regexp.MustCompile(`(?si)<object[^>]*>.*?</object>`)
	stripEmbedRe    = regexp.MustCompile(`(?si)<embed[^>]*>.*?</embed>`)

	headingH1Re = regexp.MustCompile(`(?si)<h1[^>]*>(.*?)</h1>`)
	headingH2Re = regexp.MustCompile(`(?si)<h2[^>]*>(.*?)</h2>`)
	headingH3Re = regexp.MustCompile(`(?si)<h3[^>]*>(.*?)</h3>`)
	headingH4Re = regexp.MustCompile(`(?si)<h4[^>]*>(.*?)</h4>`)
	headingH5Re = regexp.MustCompile(`(?si)<h5[^>]*>(.*?)</h5>`)
	headingH6Re = regexp.MustCompile(`(?si)<h6[^>]*>(.*?)</h6>`)

	linkRe       = regexp.MustCompile(`(?si)<a[^>]*href="([^"]*)"[^>]*>(.*?)</a>`)
	boldBRe      = regexp.MustCompile(`(?si)<b[^>]*>(.*?)</b>`)
	boldStrongRe = regexp.MustCompile(`(?si)<strong[^>]*>(.*?)</strong>`)
	italicIRe    = regexp.MustCompile(`(?si)<i[^>]*>(.*?)</i>`)
	italicEmRe   = regexp.MustCompile(`(?si)<em[^>]*>(.*?)</em>`)
	codeInlineRe = regexp.MustCompile(`(?si)<code[^>]*>(.*?)</code>`)
	codeBlockRe  = regexp.MustCompile(`(?si)<pre[^>]*>(.*?)</pre>`)
	listItemRe   = regexp.MustCompile(`(?si)<li[^>]*>(.*?)</li>`)
	paragraphRe  = regexp.MustCompile(`(?si)<p[^>]*>(.*?)</p>`)
	brRe         = regexp.MustCompile(`(?i)<br\s*/?>`)
	hrRe         = regexp.MustCompile(`(?i)<hr[^>]*>`)
	imgRe        = regexp.MustCompile(`(?si)<img[^>]*alt="([^"]*)"[^>]*>`)

	tableRowRe  = regexp.MustCompile(`(?si)<tr[^>]*>(.*?)</tr>`)
	tableCellRe = regexp.MustCompile(`(?si)<t[dh][^>]*>(.*?)</t[dh]>`)

	blockEndRe = regexp.MustCompile(`(?i)</?(div|section|article|header|footer|main|nav|aside|blockquote|ul|ol|table|thead|tbody|tfoot|dl|dd|dt|figure|figcaption|details|summary|form|fieldset)[^>]*>`)

	allTagRe = regexp.MustCompile(`<[^>]+>`)

	multiNewlineRe   = regexp.MustCompile(`\n{4,}`)
	multiSpaceRe     = regexp.MustCompile(`[ \t]{2,}`)
	blankLineSplitRe = regexp.MustCompile(`\n\s*\n`)

	commentRe = regexp.MustCompile(`(?s)<!--.*?-->`)
)

func htmlToMarkdown(html string) string {
	s := html

	s = commentRe.ReplaceAllString(s, "")

	for _, re := range []*regexp.Regexp{stripScriptRe, stripStyleRe, stripNoscriptRe, stripSvgRe, stripIframeRe, stripObjectRe, stripEmbedRe} {
		s = re.ReplaceAllString(s, "")
	}

	s = codeBlockRe.ReplaceAllStringFunc(s, func(match string) string {
		inner := codeBlockRe.FindStringSubmatch(match)
		if len(inner) > 1 {
			code := allTagRe.ReplaceAllString(inner[1], "")
			code = fetchDecodeHTMLEntities(code)
			return "\n```\n" + strings.TrimSpace(code) + "\n```\n"
		}
		return match
	})

	s = headingH1Re.ReplaceAllString(s, "\n# $1\n")
	s = headingH2Re.ReplaceAllString(s, "\n## $1\n")
	s = headingH3Re.ReplaceAllString(s, "\n### $1\n")
	s = headingH4Re.ReplaceAllString(s, "\n#### $1\n")
	s = headingH5Re.ReplaceAllString(s, "\n##### $1\n")
	s = headingH6Re.ReplaceAllString(s, "\n###### $1\n")

	s = linkRe.ReplaceAllString(s, "[$2]($1)")
	s = boldBRe.ReplaceAllString(s, "**$1**")
	s = boldStrongRe.ReplaceAllString(s, "**$1**")
	s = italicIRe.ReplaceAllString(s, "*$1*")
	s = italicEmRe.ReplaceAllString(s, "*$1*")
	s = codeInlineRe.ReplaceAllString(s, "`$1`")
	s = imgRe.ReplaceAllString(s, "![$1]")
	s = listItemRe.ReplaceAllString(s, "\n- $1")
	s = paragraphRe.ReplaceAllString(s, "\n\n$1\n\n")
	s = brRe.ReplaceAllString(s, "\n")
	s = hrRe.ReplaceAllString(s, "\n---\n")

	s = tableRowRe.ReplaceAllStringFunc(s, func(row string) string {
		cells := tableCellRe.FindAllStringSubmatch(row, -1)
		if len(cells) == 0 {
			return ""
		}
		var parts []string
		for _, cell := range cells {
			text := strings.TrimSpace(allTagRe.ReplaceAllString(cell[1], ""))
			parts = append(parts, text)
		}
		return "| " + strings.Join(parts, " | ") + " |\n"
	})

	s = blockEndRe.ReplaceAllString(s, "\n")
	s = allTagRe.ReplaceAllString(s, "")
	s = fetchDecodeHTMLEntities(s)
	s = multiSpaceRe.ReplaceAllString(s, " ")

	lines := strings.Split(s, "\n")
	var trimmed []string
	for _, line := range lines {
		trimmed = append(trimmed, strings.TrimSpace(line))
	}
	s = strings.Join(trimmed, "\n")
	s = multiNewlineRe.ReplaceAllString(s, "\n\n")
	s = strings.TrimSpace(s)

	return s
}

func fetchDecodeHTMLEntities(s string) string {
	replacer := strings.NewReplacer(
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&quot;", `"`,
		"&#39;", "'",
		"&apos;", "'",
		"&nbsp;", " ",
		"&mdash;", "—",
		"&ndash;", "–",
		"&hellip;", "...",
	)
	return replacer.Replace(s)
}

func extractRelevantContent(content, hint string) string {
	terms := extractTerms(hint)
	if len(terms) == 0 {
		return content
	}

	blocks := splitContentBlocks(content)
	if len(blocks) == 0 {
		return content
	}

	selected := make([]string, 0)
	seen := make(map[int]struct{})
	for i, block := range blocks {
		if !blockMatchesTerms(block, terms) {
			continue
		}
		for _, idx := range []int{i - 1, i, i + 1} {
			if idx < 0 || idx >= len(blocks) {
				continue
			}
			if _, ok := seen[idx]; ok {
				continue
			}
			seen[idx] = struct{}{}
			selected = append(selected, blocks[idx])
		}
	}
	if len(selected) == 0 {
		return fmt.Sprintf("[No exact matches for extract hint: %s]\n\n%s", hint, content)
	}

	return fmt.Sprintf("Extract hint: %s\n\n%s", hint, strings.Join(selected, "\n\n"))
}

func extractTerms(hint string) []string {
	fields := strings.FieldsFunc(strings.ToLower(hint), func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.')
	})
	terms := make([]string, 0, len(fields))
	seen := make(map[string]struct{})
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if len(field) < 2 {
			continue
		}
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		terms = append(terms, field)
	}
	return terms
}

func splitContentBlocks(content string) []string {
	parts := blankLineSplitRe.Split(content, -1)
	blocks := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			blocks = append(blocks, part)
		}
	}
	return blocks
}

func blockMatchesTerms(block string, terms []string) bool {
	block = strings.ToLower(block)
	for _, term := range terms {
		if strings.Contains(block, term) {
			return true
		}
	}
	return false
}
