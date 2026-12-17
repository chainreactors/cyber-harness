package katana

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	coretool "github.com/chainreactors/cyber/core/tool"
	browserutil "github.com/chainreactors/cyber/tools/headless"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/projectdiscovery/gologger"
	"github.com/projectdiscovery/katana/pkg/navigation"
	katanaoutput "github.com/projectdiscovery/katana/pkg/output"
	katanatypes "github.com/projectdiscovery/katana/pkg/types"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfigureBrowserOptionsPriority(t *testing.T) {
	tests := []struct {
		name          string
		options       katanatypes.Options
		discovered    browserutil.Binary
		discoveryErr  error
		wantPath      string
		wantInstalled bool
		wantCalls     int
		wantErr       bool
	}{
		{
			name:      "CDP endpoint takes precedence",
			options:   katanatypes.Options{Headless: true, ChromeWSUrl: "ws://127.0.0.1:9222/devtools/browser/test"},
			wantCalls: 0,
		},
		{
			name:          "explicit Katana path takes precedence",
			options:       katanatypes.Options{Headless: true, SystemChromePath: "/explicit/chrome"},
			wantPath:      "/explicit/chrome",
			wantInstalled: true,
			wantCalls:     0,
		},
		{
			name:          "headless uses shared discovery",
			options:       katanatypes.Options{Headless: true},
			discovered:    browserutil.Binary{Path: "/system/chromium", Source: browserutil.SourceSystem},
			wantPath:      "/system/chromium",
			wantInstalled: true,
			wantCalls:     1,
		},
		{
			name:          "hybrid uses shared discovery",
			options:       katanatypes.Options{HeadlessHybrid: true},
			discovered:    browserutil.Binary{Path: "/system/edge", Source: browserutil.SourceSystem},
			wantPath:      "/system/edge",
			wantInstalled: true,
			wantCalls:     1,
		},
		{
			name:      "standard crawler does not need a browser",
			options:   katanatypes.Options{},
			wantCalls: 0,
		},
		{
			name:      "missing browser preserves Rod fallback",
			options:   katanatypes.Options{Headless: true},
			wantCalls: 1,
		},
		{
			name:         "discovery errors are returned",
			options:      katanatypes.Options{Headless: true},
			discoveryErr: errors.New("bad browser override"),
			wantCalls:    1,
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			err := configureBrowserOptionsWith(&tt.options, func() (browserutil.Binary, error) {
				calls++
				return tt.discovered, tt.discoveryErr
			}, false)
			if (err != nil) != tt.wantErr {
				t.Fatalf("configureBrowserOptionsWith error = %v, wantErr %v", err, tt.wantErr)
			}
			if calls != tt.wantCalls {
				t.Fatalf("discover calls = %d, want %d", calls, tt.wantCalls)
			}
			if tt.options.SystemChromePath != tt.wantPath {
				t.Fatalf("SystemChromePath = %q, want %q", tt.options.SystemChromePath, tt.wantPath)
			}
			if tt.options.UseInstalledChrome != tt.wantInstalled {
				t.Fatalf("UseInstalledChrome = %v, want %v", tt.options.UseInstalledChrome, tt.wantInstalled)
			}
		})
	}
}

func TestConfigureBrowserOptionsDisablesSandboxForLocalBrowserAsRoot(t *testing.T) {
	discover := func() (browserutil.Binary, error) { return browserutil.Binary{}, nil }
	tests := []struct {
		name    string
		options katanatypes.Options
		root    bool
		want    bool
	}{
		{name: "headless as root", options: katanatypes.Options{Headless: true}, root: true, want: true},
		{name: "hybrid as root", options: katanatypes.Options{HeadlessHybrid: true}, root: true, want: true},
		{name: "explicit browser path as root", options: katanatypes.Options{Headless: true, SystemChromePath: "/explicit/chrome"}, root: true, want: true},
		{name: "remote CDP as root", options: katanatypes.Options{Headless: true, ChromeWSUrl: "ws://127.0.0.1:9222/devtools/browser/test"}, root: true},
		{name: "standard crawler as root", options: katanatypes.Options{}, root: true},
		{name: "headless as non-root", options: katanatypes.Options{Headless: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := configureBrowserOptionsWith(&tt.options, discover, tt.root); err != nil {
				t.Fatal(err)
			}
			if tt.options.HeadlessNoSandbox != tt.want {
				t.Fatalf("HeadlessNoSandbox = %v, want %v", tt.options.HeadlessNoSandbox, tt.want)
			}
		})
	}
}

func TestReadFlagsV17CrawlerOptions(t *testing.T) {
	options, err := readFlags([]string{
		"-u", "https://example.com",
		"--kb-secrets",
		"--kb-validate-secrets",
		"--kb-endpoints",
		"--page-content-similar",
		"--similarity-deduplication",
		"--page-content-similar-mode", "bm25",
		"--page-content-similar-distance", "7",
		"--page-content-similar-threshold", "0.72",
		"--page-content-similar-budget", "4",
	})
	if err != nil {
		t.Fatalf("readFlags() error = %v", err)
	}
	if !options.Secrets || !options.ValidateSecrets || !options.Endpoints {
		t.Fatalf("knowledge base options = (secrets=%v validate=%v endpoints=%v), want all true", options.Secrets, options.ValidateSecrets, options.Endpoints)
	}
	if !options.PageContentSimilar || !options.SimilarityDeduplication {
		t.Fatalf("similarity flags = (page=%v alias=%v), want both true", options.PageContentSimilar, options.SimilarityDeduplication)
	}
	if options.PageContentSimilarMode != "bm25" || options.PageContentSimilarDistance != 7 || options.PageContentSimilarThresholdStr != "0.72" || options.PageContentSimilarBudget != 4 {
		t.Fatalf("similarity options = (%q, %d, %q, %d), want (bm25, 7, 0.72, 4)", options.PageContentSimilarMode, options.PageContentSimilarDistance, options.PageContentSimilarThresholdStr, options.PageContentSimilarBudget)
	}

	defaults, err := readFlags([]string{"-u", "https://example.com"})
	if err != nil {
		t.Fatalf("readFlags(defaults) error = %v", err)
	}
	if defaults.PageContentSimilarMode != "simhash" || defaults.PageContentSimilarDistance != 3 || defaults.PageContentSimilarThresholdStr != "0.85" || defaults.PageContentSimilarBudget != 1 {
		t.Fatalf("similarity defaults = (%q, %d, %q, %d), want (simhash, 3, 0.85, 1)", defaults.PageContentSimilarMode, defaults.PageContentSimilarDistance, defaults.PageContentSimilarThresholdStr, defaults.PageContentSimilarBudget)
	}
}

func TestRunHonorsContextCancellation(t *testing.T) {
	requestStarted := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case requestStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		var output bytes.Buffer
		_, err := New().Run(ctx, &coretool.Execution{
			Args:   []string{"-u", srv.URL, "-d", "1", "-timeout", "30"},
			Stdout: &output,
			Stderr: &output,
		})
		done <- err
	}()

	select {
	case <-requestStarted:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("Katana did not start the test request")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Katana error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Katana did not stop after context cancellation")
	}
}

func TestResultCollectorGetResultCount(t *testing.T) {
	collector := &resultCollector{}
	result := &katanaoutput.Result{Request: &navigation.Request{URL: "https://example.com/a"}}
	if err := collector.Write(result); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if err := collector.Write(result); err != nil {
		t.Fatalf("duplicate Write() error = %v", err)
	}
	if got := collector.GetResultCount(); got != 1 {
		t.Fatalf("GetResultCount() = %d, want 1", got)
	}
}

func TestRunReadsStreamListAndExecutionDir(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<html><body><a href="/found">ok</a></body></html>`)
	}))
	defer srv.Close()

	// 1. Relative -list resolved against execution.Dir, not shared cmd.WorkDir.
	cmd := New()
	cmd.SetWorkDir(t.TempDir())
	execDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(execDir, "urls.txt"), []byte(srv.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-list", "urls.txt", "-d", "1", "-timeout", "10"},
		Dir:    execDir,
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("katana -list urls.txt in execution.Dir failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), srv.URL) {
		t.Fatalf("katana -list urls.txt output = %q", out.String())
	}

	// 2. -list <URL> with execution.Dir set must NOT rewrite the URL as a file path.
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-list", srv.URL, "-d", "1", "-timeout", "10"},
		Dir:    execDir,
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("katana -list <URL> with execution.Dir failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), srv.URL) {
		t.Fatalf("katana -list <URL> output = %q", out.String())
	}

	// 3. -list - reads targets from execution.Stdin.
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-list", "-", "-d", "1", "-timeout", "10"},
		Stdin:  strings.NewReader(srv.URL + "\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("katana -list - failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), srv.URL) {
		t.Fatalf("katana -list - output = %q", out.String())
	}
}

func TestE2EHeadlessReusesDiscoveredBrowser(t *testing.T) {
	binary, err := browserutil.Discover()
	if err != nil {
		t.Fatalf("discover browser: %v", err)
	}
	if binary.Path == "" {
		t.Skip("no system browser available; CI installs Chrome for this test")
	}
	t.Setenv(browserutil.PathEnv, binary.Path)

	const (
		sessionToken  = "cyber-session-42"
		workspacePath = "/workspace/session-42?view=issues"
	)
	var rootHits atomic.Int32
	var sessionHits atomic.Int32
	var authenticatedWorkspaceHits atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		rootHits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html>
<html><head><title>Cyber Workspace Login</title></head>
<body><main id="app">Signing in...</main>
<script>
(async () => {
  const response = await fetch('/api/session', {
    method: 'POST',
    headers: {'Content-Type': 'application/json', 'X-CSRF-Token': 'browser-e2e'},
    body: JSON.stringify({username: 'analyst', workspace: 'security'})
  });
  const session = await response.json();
  localStorage.setItem('cyber.token', session.token);
  document.cookie = 'cyber_session=' + session.token + '; Path=/; SameSite=Lax';
  location.assign(session.next);
})();
</script></body></html>`)
	})
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		sessionHits.Add(1)
		if r.Method != http.MethodPost || r.Header.Get("X-CSRF-Token") != "browser-e2e" {
			http.Error(w, "invalid session request", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"token":%q,"next":%q}`, sessionToken, workspacePath)
	})
	mux.HandleFunc("/workspace/session-42", func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("cyber_session")
		if err != nil || cookie.Value != sessionToken {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		authenticatedWorkspaceHits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><html><body><h1>Security issues</h1><a href="/issues/critical?id=7">Critical issue</a></body></html>`)
	})
	mux.HandleFunc("/issues/critical", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "confirmed issue")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	options, err := readFlags([]string{"-u", srv.URL, "-hl", "-d", "2"})
	if err != nil {
		t.Fatalf("parse headless options: %v", err)
	}
	if err := configureBrowserOptionsWith(options, browserutil.Discover, os.Geteuid() == 0); err != nil {
		t.Fatalf("configure browser options: %v", err)
	}
	if options.SystemChromePath != binary.Path || !options.UseInstalledChrome {
		t.Fatalf("Katana browser = (%q, installed=%v), want (%q, true)", options.SystemChromePath, options.UseInstalledChrome, binary.Path)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	var output bytes.Buffer
	command := New()
	command.WorkDir = t.TempDir()
	_, err = command.Run(ctx, &coretool.Execution{
		Args:   []string{"-u", srv.URL, "-hl", "-d", "2", "-timeout", "15", "-ct", "45s", "-j"},
		Stdout: &output,
		Stderr: &output,
	})
	if err != nil {
		t.Fatalf("Katana headless crawl failed: %v\noutput:\n%s", err, output.String())
	}
	if authenticatedWorkspaceHits.Load() == 0 {
		t.Fatalf("browser never reached the authenticated workspace (root=%d session=%d)\noutput:\n%s", rootHits.Load(), sessionHits.Load(), output.String())
	}
	if !strings.Contains(output.String(), "/workspace/session-42") {
		t.Fatalf("Katana output does not contain the browser-only workspace route\noutput:\n%s", output.String())
	}
}

type ownedTestWriter struct {
	resultCollector
	closed int
}

func (w *ownedTestWriter) Close() error { w.closed++; return nil }
func TestEmbeddedCrawlerOwnsOutputWithoutChangingProcessState(t *testing.T) {
	before := fmt.Sprintf("%#v", gologger.DefaultLogger)
	path := filepath.Join(t.TempDir(), "not-created", "results.json")
	options := &katanatypes.Options{OutputFile: path, Silent: true, RateLimit: 1}
	writer := &ownedTestWriter{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	crawler, err := katanatypes.NewCrawlerOptionsWithOutput(options, writer, logger)
	if err != nil {
		t.Fatal(err)
	}
	if crawler.Logger != logger || crawler.OutputWriter != writer {
		t.Fatal("lost injected output")
	}
	if fmt.Sprintf("%#v", gologger.DefaultLogger) != before {
		t.Fatal("modified global logger")
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("created unused output: %v", err)
	}
	if options.MaxOnclickLinks != 0 {
		t.Fatal("mutated caller options")
	}
	if err := crawler.Close(); err != nil {
		t.Fatal(err)
	}
	if writer.closed != 1 {
		t.Fatalf("writer close count: %d", writer.closed)
	}
	rejected := &ownedTestWriter{}
	if _, err := katanatypes.NewCrawlerOptionsWithOutput(&katanatypes.Options{OutputMatchRegex: []string{"["}}, rejected, logger); err == nil {
		t.Fatal("accepted invalid regex")
	}
	if rejected.closed != 0 {
		t.Fatal("failed constructor took caller writer ownership")
	}
}

func TestRunReportsRequestErrorSummaryOnStderr(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := "http://" + listener.Addr().String()
	listener.Close()

	var stdout, stderr bytes.Buffer
	_, _ = New().Run(context.Background(), &coretool.Execution{
		Args:   []string{"-u", target, "-d", "1", "-timeout", "2"},
		Stdout: &stdout,
		Stderr: &stderr,
	})
	got := stderr.String()
	if !strings.Contains(got, "[katana] 1 request errors (samples: "+target) {
		t.Fatalf("stderr = %q, want request error summary for %s", got, target)
	}
}

func TestKatanaBareStreamListHelpFDGuardAndConcurrentParse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<html><body><a href="/bare">ok</a></body></html>`)
	}))
	defer srv.Close()

	cmd := New()

	// 1. Bare `katana -list -` with NO other flags must NOT fall back to host os.Args.
	var out bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-list", "-"},
		Stdin:  strings.NewReader(srv.URL + "\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("bare katana -list - failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), srv.URL) {
		t.Fatalf("bare katana -list - missing URL: %q", out.String())
	}

	// Empty stdin with bare `katana -list -` exits cleanly.
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-list", "-"},
		Stdin:  strings.NewReader("# empty\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("empty bare katana -list - failed: %v", err)
	}

	// 2. -h, --help, and `-list - --help` print Usage() to execution.Stdout without blocking on stdin.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	for _, helpArgs := range [][]string{{"-h"}, {"--help"}, {"-list", "-", "--help"}} {
		out.Reset()
		if _, err := cmd.Run(t.Context(), &coretool.Execution{
			Args:   helpArgs,
			Stdin:  pr,
			Stdout: &out,
			Stderr: &out,
		}); err != nil {
			t.Fatalf("katana %v error = %v", helpArgs, err)
		}
		if !strings.Contains(out.String(), "Usage: katana -u <url>") {
			t.Fatalf("katana %v did not write usage to execution.Stdout: %q", helpArgs, out.String())
		}
	}

	// 3. Unforwarded /dev/fd/N must be rejected across -list, -H, -o, -fc under WithAllowedFDs.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	guarded := toolargs.WithAllowedFDs(t.Context(), nil)
	for _, badArgs := range [][]string{
		{"-list", fmt.Sprintf("/dev/fd/%d", r.Fd())},
		{"-u", srv.URL, "-H", fmt.Sprintf("/dev/fd/%d", r.Fd())},
		{"-u", srv.URL, "-o", fmt.Sprintf("/dev/fd/%d", w.Fd())},
		{"-u", srv.URL, "-fc", fmt.Sprintf("/dev/fd/%d", r.Fd())},
	} {
		out.Reset()
		if _, err := cmd.Run(guarded, &coretool.Execution{Args: badArgs, Stdout: &out, Stderr: &out}); err == nil {
			t.Fatalf("katana %v succeeded under WithAllowedFDs guard", badArgs)
		}
	}

	// 4. Concurrent flag parsing must be race-free (no global goflags optionMap mutation).
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opts, perr := readFlags([]string{"-u", "https://example.com", "-H", "X-Test: 1", "-d", "2", "-ct", "10s"})
			if perr != nil || len(opts.URLs) != 1 || opts.MaxDepth != 2 {
				t.Errorf("concurrent readFlags failed: opts=%+v err=%v", opts, perr)
			}
		}()
	}
	wg.Wait()
}

func TestKatanaPositionalArgsSymlinkFDGuardAndOutputFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<html><body><a href="/found">ok</a></body></html>`)
	}))
	defer srv.Close()

	cmd := New()
	dir := t.TempDir()

	// 1. Unexpected positional arguments must be rejected instead of silently ignored.
	var out bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-u", srv.URL, "stray-positional", "-proxy", "http://127.0.0.1:1"},
		Dir:    dir,
		Stdout: &out,
		Stderr: &out,
	}); err == nil || !strings.Contains(err.Error(), "unexpected positional") {
		t.Fatalf("katana with positional arg err = %v, want unexpected positional error", err)
	}

	// 2. -o writes results to the resolved output file under execution.Dir.
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-u", srv.URL, "-d", "1", "-o", "nested/results.txt"},
		Dir:    dir,
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("katana -o failed: %v\n%s", err, out.String())
	}
	written, err := os.ReadFile(filepath.Join(dir, "nested", "results.txt"))
	if err != nil {
		t.Fatalf("katana -o file not written: %v", err)
	}
	if !strings.Contains(string(written), srv.URL) {
		t.Fatalf("katana -o file missing URL %s: %q", srv.URL, string(written))
	}

	if runtime.GOOS == "windows" {
		return
	}

	// 3. Relative traversal and symlinks pointing to unforwarded /dev/fd/N are rejected
	// across -u, -fc, and -o under WithAllowedFDs.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	fdPath := fmt.Sprintf("/dev/fd/%d", r.Fd())
	fdLink := filepath.Join(dir, "fd-link")
	if err := os.Symlink(fdPath, fdLink); err != nil {
		t.Fatal(err)
	}
	relFD, err := filepath.Rel(dir, fdPath)
	if err != nil {
		t.Fatal(err)
	}

	guarded := toolargs.WithAllowedFDs(t.Context(), nil)
	for _, badArgs := range [][]string{
		{"-u", "fd-link"},
		{"-u", relFD},
		{"-u", srv.URL, "-fc", "fd-link"},
		{"-u", srv.URL, "-fc", relFD},
		{"-u", srv.URL, "-o", "fd-link"},
		{"-u", srv.URL, "-o", relFD},
	} {
		out.Reset()
		if _, err := cmd.Run(guarded, &coretool.Execution{Args: badArgs, Dir: dir, Stdout: &out, Stderr: &out}); err == nil {
			t.Fatalf("katana %v succeeded under WithAllowedFDs guard", badArgs)
		}
	}
}
