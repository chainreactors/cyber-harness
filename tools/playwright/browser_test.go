package playwright

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/headless"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/go-rod/rod/lib/launcher"
)

// ---------------------------------------------------------------------------
// Argument parsing unit tests (no browser needed)
// ---------------------------------------------------------------------------

func TestParseCommonOpts_URLRequired(t *testing.T) {
	_, err := parseCommonOpts(nil, true, "usage")
	if err == nil {
		t.Fatal("expected error for missing URL")
	}
	if !strings.Contains(err.Error(), "URL is required") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseCommonOpts_DefaultTimeout(t *testing.T) {
	opts, err := parseCommonOpts([]string{"https://example.com"}, true, "usage")
	if err != nil {
		t.Fatal(err)
	}
	if opts.timeout != defaultTimeout {
		t.Fatalf("expected default timeout %v, got %v", defaultTimeout, opts.timeout)
	}
}

func TestParseCommonOpts_CustomTimeout(t *testing.T) {
	opts, err := parseCommonOpts([]string{"https://example.com", "--timeout", "60"}, true, "usage")
	if err != nil {
		t.Fatal(err)
	}
	if opts.timeout != 60*time.Second {
		t.Fatalf("expected 60s timeout, got %v", opts.timeout)
	}
}

func TestParseCommonOpts_UserAgent(t *testing.T) {
	opts, err := parseCommonOpts([]string{"https://example.com", "--user-agent", "MyBot/1.0"}, true, "usage")
	if err != nil {
		t.Fatal(err)
	}
	if opts.userAgent != "MyBot/1.0" {
		t.Fatalf("expected user-agent MyBot/1.0, got %q", opts.userAgent)
	}
}

func TestParseCommonOpts_UnknownFlag(t *testing.T) {
	_, err := parseCommonOpts([]string{"--bogus"}, true, "usage")
	if err == nil {
		t.Fatal("expected error for unknown flag")
	}
	if !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseCommonOpts_TimeoutMissingValue(t *testing.T) {
	_, err := parseCommonOpts([]string{"https://example.com", "--timeout"}, true, "usage")
	if err == nil {
		t.Fatal("expected error for --timeout without value")
	}
}

func TestParseScreenshotOpts_FullPage(t *testing.T) {
	opts, err := parseScreenshotOpts([]string{"https://example.com", "--full-page", "--output", "test.png"}, "usage")
	if err != nil {
		t.Fatal(err)
	}
	if !opts.fullPage {
		t.Fatal("expected fullPage to be true")
	}
	if opts.output != "test.png" {
		t.Fatalf("expected output test.png, got %q", opts.output)
	}
}

func TestParseEvalOpts_Positional(t *testing.T) {
	opts, err := parseEvalOpts([]string{"https://example.com", "document.title"}, "usage")
	if err != nil {
		t.Fatal(err)
	}
	if opts.url != "https://example.com" {
		t.Fatalf("expected url https://example.com, got %q", opts.url)
	}
	if opts.script != "document.title" {
		t.Fatalf("expected script 'document.title', got %q", opts.script)
	}
}

func TestParseEvalOpts_ScriptFlag(t *testing.T) {
	opts, err := parseEvalOpts([]string{"https://example.com", "--script", "1+1"}, "usage")
	if err != nil {
		t.Fatal(err)
	}
	if opts.script != "1+1" {
		t.Fatalf("expected script '1+1', got %q", opts.script)
	}
}

func TestParseEvalOpts_MissingScript(t *testing.T) {
	_, err := parseEvalOpts([]string{"https://example.com"}, "usage")
	if err == nil {
		t.Fatal("expected error for missing JS expression")
	}
}

func TestParsePDFOpts_Output(t *testing.T) {
	opts, err := parsePDFOpts([]string{"https://example.com", "--output", "report.pdf"}, "usage")
	if err != nil {
		t.Fatal(err)
	}
	if opts.output != "report.pdf" {
		t.Fatalf("expected output report.pdf, got %q", opts.output)
	}
}

func TestParseAutofillOpts_NegativeForm(t *testing.T) {
	_, _, _, err := parseAutofillOpts([]string{"s1", "--form", "-1"})
	if err == nil {
		t.Fatal("expected error for negative form index")
	}
	if !strings.Contains(err.Error(), ">= 0") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseAutofillOpts_RejectsUnknownFlag(t *testing.T) {
	_, _, _, err := parseAutofillOpts([]string{"s1", "--bogus"})
	if err == nil {
		t.Fatal("expected error for unknown flag")
	}
	if !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseOpenOpts_OperationTimeout(t *testing.T) {
	o, err := parseOpenOpts([]string{
		"https://example.com", "--op-timeout", "7",
	}, "usage")
	if err != nil {
		t.Fatal(err)
	}
	if o.opTimeout != 7*time.Second {
		t.Fatalf("expected op timeout 7s, got %v", o.opTimeout)
	}
}

func TestParseOpenOpts_NoSpeedUp(t *testing.T) {
	o, err := parseOpenOpts([]string{"https://example.com", "--no-speed-up"}, "usage")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !o.noSpeedUp {
		t.Fatal("expected noSpeedUp to be true")
	}
}

func TestExecute_NoSubcommand(t *testing.T) {
	cmd := New(t.TempDir())
	_, err := cmd.Run(context.Background(), &coretool.Execution{Stdout: io.Discard, Stderr: io.Discard})
	if err == nil {
		t.Fatal("expected error for no subcommand")
	}
	if !strings.Contains(err.Error(), "subcommand required") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExecute_UnknownSubcommand(t *testing.T) {
	cmd := New(t.TempDir())
	_, err := cmd.Run(context.Background(), &coretool.Execution{Args: []string{"bogus"}, Stdout: io.Discard, Stderr: io.Discard})
	if err == nil {
		t.Fatal("expected error for unknown subcommand")
	}
	if !strings.Contains(err.Error(), "unknown subcommand") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolvePath_Absolute(t *testing.T) {
	cmd := New(t.TempDir())
	absolute := filepath.Join(t.TempDir(), "abs", "path.png")
	got := cmd.resolveExecPath(context.Background(), absolute)
	if got != absolute {
		t.Fatalf("expected %q, got %q", absolute, got)
	}
}

func TestResolvePath_Relative(t *testing.T) {
	workDir := t.TempDir()
	cmd := New(workDir)
	want := filepath.Join(workDir, "file.png")
	got := cmd.resolveExecPath(context.Background(), "file.png")
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}

	execDir := t.TempDir()
	ctx := withExecIO(context.Background(), playwrightExecIO{workDir: execDir})
	wantExec := filepath.Join(execDir, "file.png")
	if gotExec := cmd.resolveExecPath(ctx, "file.png"); gotExec != wantExec {
		t.Fatalf("execution.Dir override: expected %q, got %q", wantExec, gotExec)
	}
}

func TestPlaywrightExecutionDirAndFDAllowlist(t *testing.T) {
	baseDir := t.TempDir()
	execDir := t.TempDir()
	cmd := New(baseDir)

	// Relative record --save and writeFile honor execution.Dir over cmd.workDir.
	cmd.initSessions()
	rec := &recorder{}
	rec.record(RecordedAction{Action: headless.ActionNavigate, Args: map[string]string{"url": "https://example.com"}})
	cmd.sessions["s1"] = &Session{Name: "s1", rec: rec}

	var stdout bytes.Buffer
	if _, err := cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"record", "s1", "--save", "nested/poc.yaml"},
		Dir:    execDir,
		Stdout: &stdout,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("record --save: %v", err)
	}
	if _, err := os.Stat(filepath.Join(execDir, "nested", "poc.yaml")); err != nil {
		t.Fatalf("expected template written under execution.Dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(baseDir, "nested", "poc.yaml")); !os.IsNotExist(err) {
		t.Fatalf("template unexpectedly written under baseDir: err=%v", err)
	}

	// Stream output ("-") routes to execution.Stdout without creating a literal "-" file.
	stdout.Reset()
	if _, err := cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"record", "s1", "--save", "-"},
		Dir:    execDir,
		Stdout: &stdout,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("record --save -: %v", err)
	}
	if !strings.Contains(stdout.String(), "recorded-template") {
		t.Fatalf("expected recorded YAML on execution.Stdout, got %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(execDir, "-")); !os.IsNotExist(err) {
		t.Fatalf("record --save - unexpectedly created literal '-' file")
	}

	if runtime.GOOS == "windows" {
		return
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	fdPath := fmt.Sprintf("/dev/fd/%d", r.Fd())
	fdLink := filepath.Join(execDir, "fd-link")
	if err := os.Symlink(fdPath, fdLink); err != nil {
		t.Fatalf("os.Symlink: %v", err)
	}

	guarded := toolargs.WithHostBridge(context.Background())

	// Unforwarded FDs and symlinks to them must be rejected across all file paths.
	cases := [][]string{
		{"screenshot", "https://example.com", "--output", fdPath},
		{"screenshot", "https://example.com", "--output", "fd-link"},
		{"screenshot", "s1", "--output", "fd-link"},
		{"pdf", "https://example.com", "--output", "fd-link"},
		{"open", "https://example.com", "--load-storage", "fd-link"},
		{"open", "https://example.com", "--save-storage", "fd-link"},
		{"open", "https://example.com", "--save-har", "fd-link"},
		{"record", "s1", "--save", "fd-link"},
		{"template", "fd-link", "https://example.com"},
		{"set-input-files", "s1", "input[type=file]", "fd-link"},
	}
	for _, argv := range cases {
		_, runErr := cmd.Run(guarded, &coretool.Execution{
			Args:   argv,
			Dir:    execDir,
			Stdout: io.Discard,
			Stderr: io.Discard,
		})
		if runErr == nil || !strings.Contains(runErr.Error(), "not forwarded") {
			t.Fatalf("playwright %v err = %v, want unforwarded FD rejection", argv, runErr)
		}
	}

	// Dual-stdout conflict on open and close must be rejected cleanly.
	if _, err := cmd.Run(guarded, &coretool.Execution{
		Args:   []string{"open", "https://example.com", "--save-storage", "-", "--save-har", "-"},
		Dir:    execDir,
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err == nil || !strings.Contains(err.Error(), "stdout") {
		t.Fatalf("open dual stdout err = %v, want stdout conflict", err)
	}
	// Close write failure preserves the session instead of dropping it.
	badDir := filepath.Join(execDir, "not-a-dir")
	if err := os.WriteFile(badDir, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd.sessionsMu.Lock()
	cmd.sessions["s_keep"] = &Session{Name: "s_keep", networkRecorder: &networkRecorder{}}
	cmd.sessionsMu.Unlock()
	if _, err := cmd.Run(guarded, &coretool.Execution{
		Args:   []string{"close", "s_keep", "--save-har", filepath.Join(badDir, "out.har")},
		Dir:    execDir,
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err == nil {
		t.Fatal("close with unwritable HAR path succeeded unexpectedly")
	}
	cmd.sessionsMu.Lock()
	_, stillPresent := cmd.sessions["s_keep"]
	cmd.sessionsMu.Unlock()
	if !stillPresent {
		t.Fatal("session was deleted despite save-har write failure")
	}

	// Retry after write failure must still work (closing flag cleared on error).
	harOK := filepath.Join(execDir, "ok.har")
	if _, err := cmd.Run(guarded, &coretool.Execution{
		Args:   []string{"close", "s_keep", "--save-har", harOK},
		Dir:    execDir,
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("retry close after write failure failed: %v", err)
	}

	// Concurrent close calls on the same session must serialize cleanly with
	// exactly one success and zero data races.
	cmd.sessionsMu.Lock()
	cmd.sessions["s_race"] = &Session{Name: "s_race", networkRecorder: &networkRecorder{}}
	cmd.sessionsMu.Unlock()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = cmd.Run(guarded, &coretool.Execution{
				Args:   []string{"close", "s_race", "--save-har", filepath.Join(execDir, fmt.Sprintf("race-%d.har", idx))},
				Dir:    execDir,
				Stdout: io.Discard,
				Stderr: io.Discard,
			})
		}(i)
	}
	wg.Wait()
	succeeded := 0
	for _, e := range errs {
		if e == nil {
			succeeded++
		}
	}
	if succeeded != 1 {
		t.Fatalf("concurrent close succeeded %d times, want 1 (errs=%v)", succeeded, errs)
	}
}

func TestNameAndUsage(t *testing.T) {
	cmd := New(t.TempDir())
	if cmd.Name() != "playwright" {
		t.Fatalf("expected name 'playwright', got %q", cmd.Name())
	}
	if !strings.Contains(cmd.Usage(), "goto") {
		t.Fatal("Usage() should mention goto subcommand")
	}
	if !strings.Contains(cmd.Usage(), "screenshot") {
		t.Fatal("Usage() should mention screenshot subcommand")
	}
}

func TestWithDefaultSession(t *testing.T) {
	command := New(".").WithDefaultSession(" session-1 ")
	if command.defaultSession != "session-1" {
		t.Fatalf("default session = %q", command.defaultSession)
	}
}

func TestFormatTextOutput_Truncation(t *testing.T) {
	long := strings.Repeat("a", maxOutputLen+100)
	out := formatTextOutput("https://example.com", long)
	if !strings.Contains(out, "[Content truncated") {
		t.Fatal("expected truncation notice")
	}
}

func TestFormatNetworkOutput_Empty(t *testing.T) {
	out := formatNetworkOutput("https://example.com", nil)
	if !strings.Contains(out, "0 requests") {
		t.Fatal("expected 0 requests")
	}
	if !strings.Contains(out, "No network requests") {
		t.Fatal("expected no-requests message")
	}
}

// ---------------------------------------------------------------------------
// Integration tests (require Chromium)
// ---------------------------------------------------------------------------

func skipIfNoBrowser(t *testing.T) {
	t.Helper()
	if _, exists := launcher.LookPath(); !exists {
		t.Skip("no Chromium/Chrome found, skipping browser integration test")
	}
}

func newTestServer(handler http.HandlerFunc) *httptest.Server {
	return httptest.NewServer(handler)
}

// execString is a test helper that runs cmd.Execute and returns the output as a string.
func execString(t *testing.T, cmd *Command, ctx context.Context, args []string) string {
	t.Helper()
	var output bytes.Buffer
	if _, err := cmd.Run(ctx, &coretool.Execution{Args: args, Stdout: &output, Stderr: &output}); err != nil {
		t.Fatalf("Execute(%v) error = %v", args, err)
	}
	return output.String()
}

// execStringErr is a test helper that runs cmd.Execute and returns (output, error).
func execStringErr(cmd *Command, ctx context.Context, args []string) (string, error) {
	var output bytes.Buffer
	_, err := cmd.Run(ctx, &coretool.Execution{Args: args, Stdout: &output, Stderr: &output})
	return output.String(), err
}

func TestIntegration_Goto(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html><body>
<div id="app"></div>
<script>document.getElementById('app').textContent = 'JS rendered content';</script>
</body></html>`)
	})
	defer srv.Close()

	cmd := New(t.TempDir())
	defer cmd.Close()

	out := execString(t, cmd, context.Background(), []string{"goto", srv.URL})
	if !strings.Contains(out, "JS rendered content") {
		t.Fatalf("expected JS-rendered content in output, got:\n%s", out)
	}
}

func TestIntegration_Screenshot(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html><html><body><h1>Hello</h1></body></html>`)
	})
	defer srv.Close()

	workDir := t.TempDir()
	cmd := New(workDir)
	defer cmd.Close()

	out := execString(t, cmd, context.Background(), []string{
		"screenshot", srv.URL, "--output", "test.png",
	})
	if !strings.Contains(out, "test.png") {
		t.Fatalf("expected output to mention test.png, got:\n%s", out)
	}

	path := filepath.Join(workDir, "test.png")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("screenshot file not found: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("screenshot file is empty")
	}
}

func TestIntegration_Content(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html><html><body>
<script>document.body.innerHTML += '<p id="dynamic">injected</p>';</script>
</body></html>`)
	})
	defer srv.Close()

	cmd := New(t.TempDir())
	defer cmd.Close()

	out := execString(t, cmd, context.Background(), []string{"content", srv.URL})
	if !strings.Contains(out, "dynamic") || !strings.Contains(out, "injected") {
		t.Fatalf("expected JS-injected element in HTML, got:\n%s", out)
	}
}

func TestIntegration_Evaluate(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html><html><head><title>Test Page</title></head><body></body></html>`)
	})
	defer srv.Close()

	cmd := New(t.TempDir())
	defer cmd.Close()

	out := execString(t, cmd, context.Background(), []string{"evaluate", srv.URL, "document.title"})
	if !strings.Contains(out, "Test Page") {
		t.Fatalf("expected 'Test Page' in eval result, got:\n%s", out)
	}
}

func TestIntegration_Network(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/data" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!DOCTYPE html><html><body>
<script>fetch('%s/api/data').then(r=>r.json());</script>
</body></html>`, "")
	})
	defer srv.Close()

	cmd := New(t.TempDir())
	defer cmd.Close()

	out := execString(t, cmd, context.Background(), []string{"network", srv.URL, "--timeout", "10"})
	// At minimum, the page itself should be captured.
	if !strings.Contains(out, "Captured:") {
		t.Fatalf("expected network capture output, got:\n%s", out)
	}
	if !strings.Contains(out, "/api/data") {
		t.Fatalf("expected fetch request in network output, got:\n%s", out)
	}
	if !strings.Contains(out, "application/json") {
		t.Fatalf("expected response content type in network output, got:\n%s", out)
	}
}

func TestIntegration_PDF(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html><html><body><h1>PDF Test</h1></body></html>`)
	})
	defer srv.Close()

	workDir := t.TempDir()
	cmd := New(workDir)
	defer cmd.Close()

	out := execString(t, cmd, context.Background(), []string{
		"pdf", srv.URL, "--output", "test.pdf",
	})
	if !strings.Contains(out, "test.pdf") {
		t.Fatalf("expected output to mention test.pdf, got:\n%s", out)
	}

	path := filepath.Join(workDir, "test.pdf")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("PDF file not found: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("PDF file is empty")
	}
}

func TestIntegration_BrowserReuse(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html><html><body>ok</body></html>`)
	})
	defer srv.Close()

	cmd := New(t.TempDir())
	defer cmd.Close()

	// First call launches browser.
	execString(t, cmd, context.Background(), []string{"goto", srv.URL})

	// Second call should reuse the same browser.
	execString(t, cmd, context.Background(), []string{"goto", srv.URL})
}

func TestIntegration_UnifiedSessionCommands(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/data" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"session":true}`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html>
<head><title>Session Page</title></head>
<body>
  <div id="app">Session text</div>
  <button id="fetcher" onclick="fetch('/api/data').then(r=>r.json())">Fetch</button>
</body>
</html>`)
	})
	defer srv.Close()

	workDir := t.TempDir()
	cmd := New(workDir)
	defer cmd.Close()

	execString(t, cmd, context.Background(), []string{"open", srv.URL, "--session", "s1", "--timeout", "10"})

	out := execString(t, cmd, context.Background(), []string{"goto", "s1", "xpath://*[@id='app']"})
	if !strings.Contains(out, "Session text") {
		t.Fatalf("expected session text, got:\n%s", out)
	}

	out = execString(t, cmd, context.Background(), []string{"goto", "s1", "#app"})
	if !strings.Contains(out, "Session text") {
		t.Fatalf("expected session text via alias, got:\n%s", out)
	}

	out = execString(t, cmd, context.Background(), []string{"content", "s1", "#app"})
	if !strings.Contains(out, `id="app"`) {
		t.Fatalf("expected selected HTML, got:\n%s", out)
	}

	out = execString(t, cmd, context.Background(), []string{"evaluate", "s1", "document.title"})
	if !strings.Contains(out, "Session Page") {
		t.Fatalf("expected title in eval result, got:\n%s", out)
	}

	out = execString(t, cmd, context.Background(), []string{"screenshot", "s1", "--selector", "#app", "--output", "session.png"})
	if !strings.Contains(out, "session.png") {
		t.Fatalf("expected screenshot output path, got:\n%s", out)
	}
	if info, err := os.Stat(filepath.Join(workDir, "session.png")); err != nil || info.Size() == 0 {
		t.Fatalf("session screenshot missing or empty: info=%v err=%v", info, err)
	}

	execString(t, cmd, context.Background(), []string{"network", "s1", "--start"})
	time.Sleep(100 * time.Millisecond)
	execString(t, cmd, context.Background(), []string{"click", "s1", "#fetcher"})
	_, _ = execStringErr(cmd, context.Background(), []string{"wait-for", "s1", "--idle"})
	out = execString(t, cmd, context.Background(), []string{"network", "s1", "--dump"})
	if !strings.Contains(out, "/api/data") {
		t.Fatalf("expected captured API request, got:\n%s", out)
	}
	execString(t, cmd, context.Background(), []string{"network", "s1", "--stop"})

	execString(t, cmd, context.Background(), []string{"dialog", "s1", "--arm"})
	execString(t, cmd, context.Background(), []string{"evaluate", "s1", "alert('cyber_dialog_canary')"})
	out = execString(t, cmd, context.Background(), []string{"dialog", "s1", "--check"})
	if !strings.Contains(out, "cyber_dialog_canary") {
		t.Fatalf("expected captured dialog, got:\n%s", out)
	}
}

func TestIntegration_DiscoverKatanaHooks(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/hook" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":true}`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html>
<body>
  <button id="listener">Hook me</button>
  <script>
    document.getElementById('listener').addEventListener('click', function () {});
    history.pushState({}, '', '/spa-route');
    fetch('/api/hook').catch(function () {});
  </script>
</body>
</html>`)
	})
	defer srv.Close()

	cmd := New(t.TempDir())
	defer cmd.Close()

	execString(t, cmd, context.Background(), []string{"open", srv.URL, "--session", "hooks", "--timeout", "10"})

	out := execString(t, cmd, context.Background(), []string{"discover", "hooks"})
	for _, want := range []string{
		"Event Listeners",
		"click on <button>",
		"Navigated Links",
		"source: history.pushState",
		"source: fetch",
		"/api/hook",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("discover output missing %q:\n%s", want, out)
		}
	}
}

func TestExecute_HelpFlags(t *testing.T) {
	cmd := New(t.TempDir())
	want := cmd.Usage() + "\n"

	for _, args := range [][]string{
		{"--help"},
		{"-h"},
		{"help"},
		{"open", "--help"},
		{"open", "-h"},
		{"screenshot", "--help"},
		{"-s", "s1", "open", "--help"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			_, err := cmd.Run(context.Background(), &coretool.Execution{Args: args, Stdout: &stdout, Stderr: &stderr})
			if err != nil {
				t.Fatalf("Run(%v) error = %v", args, err)
			}
			if stdout.String() != want {
				t.Fatalf("Run(%v) stdout mismatch", args)
			}
			if stderr.Len() != 0 {
				t.Fatalf("Run(%v) stderr = %q, want empty", args, stderr.String())
			}
		})
	}

	var out bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"evaluate", "--script", "-h"},
		Stdout: &out,
		Stderr: &out,
	})
	if err == nil || !strings.Contains(err.Error(), "URL is required") {
		t.Fatalf("evaluate --script -h error = %v, want URL is required", err)
	}
}

func TestIntegration_GotoAndOpenReportLandedURL(t *testing.T) {
	skipIfNoBrowser(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/landed", http.StatusFound)
	})
	mux.HandleFunc("/landed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html><html><head><title>Landed</title></head><body><main>Redirect landed content</main></body></html>`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cmd := New(t.TempDir())
	defer cmd.Close()

	want := "URL: " + srv.URL + "/landed\n"
	if out := execString(t, cmd, context.Background(), []string{"goto", srv.URL + "/"}); !strings.Contains(out, want) {
		t.Fatalf("goto output missing %q:\n%s", want, out)
	}
	if out := execString(t, cmd, context.Background(), []string{"open", srv.URL + "/", "--session", "landed", "--timeout", "10"}); !strings.Contains(out, want) {
		t.Fatalf("open output missing %q:\n%s", want, out)
	}
}

func TestIntegration_NoSpeedUpDisablesTimerAcceleration(t *testing.T) {
	skipIfNoBrowser(t)

	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html><html><body>timer</body></html>`)
	})
	defer srv.Close()

	cmd := New(t.TempDir())
	defer cmd.Close()

	execString(t, cmd, context.Background(), []string{"open", srv.URL, "--session", "fast", "--timeout", "10"})
	execString(t, cmd, context.Background(), []string{"open", srv.URL, "--session", "native", "--timeout", "10", "--no-speed-up"})

	measure := func(session string) time.Duration {
		t.Helper()
		start := time.Now()
		execString(t, cmd, context.Background(), []string{
			"evaluate", session,
			"new Promise(resolve => setTimeout(() => resolve('done'), 300))",
		})
		return time.Since(start)
	}

	fastElapsed := measure("fast")
	nativeElapsed := measure("native")
	if fastElapsed > 200*time.Millisecond {
		t.Fatalf("expected accelerated timer to finish quickly, took %s", fastElapsed)
	}
	if nativeElapsed < 250*time.Millisecond {
		t.Fatalf("expected --no-speed-up timer to stay near native delay, took %s", nativeElapsed)
	}
}
