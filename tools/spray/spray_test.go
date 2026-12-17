package spray

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
	sdkspray "github.com/chainreactors/sdk/spray"
	spraypkg "github.com/chainreactors/spray/pkg"
	"github.com/chainreactors/utils/parsers"
)

func TestWithDefaultNoBarAppendsFlag(t *testing.T) {
	got := withDefaultBoolFlag([]string{"-u", "http://127.0.0.1", "--finger"}, "--no-bar")
	want := []string{"-u", "http://127.0.0.1", "--finger", "--no-bar"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("withDefaultNoBar() = %#v, want %#v", got, want)
	}
}

func TestSprayHelpIsReadable(t *testing.T) {
	help := New(nil).Usage()
	for _, required := range []string{
		"Usage:", "Input Options:", "Plugin Options:", "Request Options:",
		"--poc", "--poc-config", "--client-fingerprint", "tls-random",
		"custom poc template directory",
	} {
		if !strings.Contains(help, required) {
			t.Errorf("help is missing %q", required)
		}
	}
	for number, line := range strings.Split(help, "\n") {
		if len(line) > helpWidth {
			t.Errorf("help line %d is %d columns wide: %q", number+1, len(line), line)
		}
		if len(line)-len(strings.TrimLeft(line, " ")) > helpDescription {
			t.Errorf("help line %d has excessive indentation: %q", number+1, line)
		}
	}
}

func TestSprayHelpExecutionMatchesUsage(t *testing.T) {
	command := New(nil)
	for _, flag := range []string{"-h", "--help"} {
		t.Run(flag, func(t *testing.T) {
			var output bytes.Buffer
			_, err := command.Run(context.Background(), &coretool.Execution{Args: []string{flag}, Stdout: &output})
			if err != nil {
				t.Fatalf("Run(%q): %v", flag, err)
			}
			if got, want := output.String(), command.Usage(); got != want {
				t.Fatalf("Run(%q) help differs from Usage()", flag)
			}
		})
	}
}

func TestWithDefaultNoBarKeepsExplicitFlag(t *testing.T) {
	args := []string{"-u", "http://127.0.0.1", "--no-bar=false"}
	got := withDefaultBoolFlag(args, "--no-bar")
	if !reflect.DeepEqual(got, args) {
		t.Fatalf("withDefaultNoBar() = %#v, want %#v", got, args)
	}
}

func TestWithDefaultNoStatAppendsFlag(t *testing.T) {
	got := withDefaultBoolFlag([]string{"-u", "http://127.0.0.1", "--finger"}, "--no-stat")
	want := []string{"-u", "http://127.0.0.1", "--finger", "--no-stat"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("withDefaultNoStat() = %#v, want %#v", got, want)
	}
}

func TestWithDefaultNoStatKeepsExplicitFlag(t *testing.T) {
	args := []string{"-u", "http://127.0.0.1", "--no-stat=false"}
	got := withDefaultBoolFlag(args, "--no-stat")
	if !reflect.DeepEqual(got, args) {
		t.Fatalf("withDefaultNoStat() = %#v, want %#v", got, args)
	}
}

func TestWithDefaultScannerFlagsAppendsFlags(t *testing.T) {
	got := withDefaultScannerFlags([]string{"-u", "http://127.0.0.1"})
	want := []string{"-u", "http://127.0.0.1", "--no-bar", "--no-stat", "--client", "req"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("withDefaultScannerFlags() = %#v, want %#v", got, want)
	}
}

func TestWithDefaultClientKeepsExplicitClient(t *testing.T) {
	for _, args := range [][]string{
		{"-u", "https://example.test", "--client", "standard"},
		{"-u", "https://example.test", "--client=fast"},
		{"-u", "https://example.test", "-C", "standard"},
		{"-u", "https://example.test", "-C=req"},
	} {
		got := withDefaultClient(args)
		if !reflect.DeepEqual(got, args) {
			t.Fatalf("withDefaultClient(%#v) = %#v", args, got)
		}
	}
}

func TestWriteResultSupportsTextAndJSON(t *testing.T) {
	result := &parsers.SprayResult{
		UrlString: "http://example.test",
		Status:    200,
		Source:    parsers.CheckSource,
	}

	var textOutput bytes.Buffer
	writeResult(&textOutput, result, false)
	if got := textOutput.String(); !strings.Contains(got, "http://example.test") || !strings.Contains(got, "200") {
		t.Fatalf("text output = %q", got)
	}

	var jsonOutput bytes.Buffer
	writeResult(&jsonOutput, result, true)
	if got := jsonOutput.String(); !strings.Contains(got, `"url":"http://example.test"`) || !strings.Contains(got, `"status":200`) {
		t.Fatalf("JSON output = %q", got)
	}
}

func TestResolveRelativePathsOnlyRewritesSprayFileFlags(t *testing.T) {
	dir := t.TempDir()
	got := toolargs.ResolveRelativePaths([]string{
		"-l", "targets.txt",
		"-w", "admin{?ld#2}",
		"-o", "full",
		"-d", "dict.txt",
		"--dict=more.txt",
		"-r", "rules.txt",
		"--rules=more-rules.txt",
		"-R", "append.rule",
		"--append=append.txt",
		"--raw", "request.txt",
		"-f", "out.json",
		"--dump-file=dump.jsonl",
		"-c", "spray.yaml",
		"--config=custom.yaml",
		"--extract-config", "extract.yaml",
	}, sprayFileFlags, dir)
	want := []string{
		"-l", filepath.Join(dir, "targets.txt"),
		"-w", "admin{?ld#2}",
		"-o", "full",
		"-d", filepath.Join(dir, "dict.txt"),
		"--dict=" + filepath.Join(dir, "more.txt"),
		"-r", filepath.Join(dir, "rules.txt"),
		"--rules=" + filepath.Join(dir, "more-rules.txt"),
		"-R", filepath.Join(dir, "append.rule"),
		"--append=" + filepath.Join(dir, "append.txt"),
		"--raw", filepath.Join(dir, "request.txt"),
		"-f", filepath.Join(dir, "out.json"),
		"--dump-file=" + filepath.Join(dir, "dump.jsonl"),
		"-c", filepath.Join(dir, "spray.yaml"),
		"--config=" + filepath.Join(dir, "custom.yaml"),
		"--extract-config", filepath.Join(dir, "extract.yaml"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolveRelativePaths() = %#v, want %#v", got, want)
	}
}

func TestExecuteInstallsResourceProviderBeforePrint(t *testing.T) {
	defer spraypkg.ResetResourceProvider()

	var calls atomic.Int32
	engine, err := sdkspray.NewEngine(sdkspray.NewConfig().WithResourceProvider(func(name string) []byte {
		calls.Add(1)
		switch name {
		case "http", "socket":
			return []byte("[]")
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	_, err = New(engine).Run(context.Background(), &coretool.Execution{Args: []string{"--print"}, Stdout: &output, Stderr: &output})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if calls.Load() == 0 {
		t.Fatal("resource provider was not called during spray print")
	}
}

func TestExecuteDebugActivatesTelemetryLogger(t *testing.T) {
	var logs bytes.Buffer
	cmd := New(nil).WithLogger(telemetry.NewLogger(telemetry.LogConfig{Output: &logs}))

	var output bytes.Buffer
	if _, err := cmd.Run(context.Background(), &coretool.Execution{Args: []string{"--debug", "--help"}, Stdout: &output, Stderr: &output}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "● spray debug enabled") {
		t.Fatalf("debug logs = %q", got)
	}
}

func TestRunReadsURLFileFromExecutionDir(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	cmd := New(nil)
	cmd.SetWorkDir(t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "urls.txt"), []byte(server.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"-l", "urls.txt", "-j"},
		Dir:    dir,
		Stdout: &output,
		Stderr: &output,
	})
	if err != nil {
		t.Fatalf("Run() error = %v\n%s", err, output.String())
	}
	if !strings.Contains(output.String(), server.URL) {
		t.Fatalf("Run() did not scan the URL file from the execution directory:\n%s", output.String())
	}
}

func TestRunZeroHitsWithProxy502ReportsErrorSummary(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream gateway error", http.StatusBadGateway)
	}))
	defer proxy.Close()

	cmd := New(nil)
	cmd.SetWorkDir(t.TempDir())

	t.Run("text mode writes summary to stdout", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		_, err := cmd.Run(context.Background(), &coretool.Execution{
			Args:   []string{"-u", "http://127.0.0.1:1", "--proxy", proxy.URL, "-T", "2", "-t", "2"},
			Stdout: &stdout,
			Stderr: &stderr,
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		got := stdout.String()
		if strings.TrimSpace(got) == "" {
			t.Fatal("expected non-empty summary when all requests fail through proxy")
		}
		if !strings.Contains(got, "[spray] completed: 0 hits, requests=") || !strings.Contains(got, ", errors=") {
			t.Fatalf("stdout = %q, want zero-hit error summary", got)
		}
		if !strings.Contains(got, "502") {
			t.Fatalf("stdout = %q, want 502 error sample", got)
		}
	})

	t.Run("json mode keeps stdout clean and writes summary to stderr", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		_, err := cmd.Run(context.Background(), &coretool.Execution{
			Args:   []string{"-u", "http://127.0.0.1:1", "--proxy", proxy.URL, "-T", "2", "-t", "2", "-j"},
			Stdout: &stdout,
			Stderr: &stderr,
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("json mode stdout must remain empty on 0 hits, got %q", stdout.String())
		}
		gotErr := stderr.String()
		if !strings.Contains(gotErr, "[spray] completed: 0 hits, requests=") || !strings.Contains(gotErr, ", errors=") || !strings.Contains(gotErr, "502") {
			t.Fatalf("stderr = %q, want zero-hit error summary with 502 sample", gotErr)
		}
	})
}

func TestRunZeroHitsBruteInitFailureReportsSummary(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream gateway error", http.StatusBadGateway)
	}))
	defer proxy.Close()

	dir := t.TempDir()
	dictPath := filepath.Join(dir, "dict.txt")
	if err := os.WriteFile(dictPath, []byte("admin\nlogin\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := New(nil)
	cmd.SetWorkDir(dir)

	var stdout, stderr bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"-u", "http://127.0.0.1:1", "-d", "dict.txt", "--proxy", proxy.URL, "-T", "2", "-t", "2"},
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got := stdout.String()
	if !strings.Contains(got, "[spray] completed: 0 hits, requests=") || !strings.Contains(got, ", errors=") || !strings.Contains(got, "502") {
		t.Fatalf("stdout = %q, want brute init error summary with 502 sample", got)
	}
}

func TestRunJSONModeStdoutRemainsValidJSONL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><head><title>OK</title></head><body>ok</body></html>"))
	}))
	defer server.Close()

	cmd := New(nil)
	cmd.SetWorkDir(t.TempDir())

	var stdout, stderr bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"-u", server.URL, "-j"},
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatalf("expected at least one JSONL hit, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	for i, line := range lines {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("line %d is not valid JSON (%q): %v", i+1, line, err)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on successful hit, got %q", stderr.String())
	}
}

func TestRunZeroHitsNoErrorsReportsSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	cmd := New(nil)
	cmd.SetWorkDir(t.TempDir())

	t.Run("text mode writes zero-hit summary to stdout", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		_, err := cmd.Run(context.Background(), &coretool.Execution{
			Args:   []string{"-u", server.URL, "--offset", "5"},
			Stdout: &stdout,
			Stderr: &stderr,
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if got, want := stdout.String(), "[spray] completed: 0 hits, requests=1 (no matching endpoints)\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
	})

	t.Run("json mode writes zero-hit summary to stderr only", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		_, err := cmd.Run(context.Background(), &coretool.Execution{
			Args:   []string{"-u", server.URL, "--offset", "5", "-j"},
			Stdout: &stdout,
			Stderr: &stderr,
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("json mode stdout = %q, want empty", stdout.String())
		}
		if got, want := stderr.String(), "[spray] completed: 0 hits, requests=1 (no matching endpoints)\n"; got != want {
			t.Fatalf("stderr = %q, want %q", got, want)
		}
	})
}
