package spray

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	scanengine "github.com/chainreactors/cyber/tools/scan/engine"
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
	for _, name := range []string{"dict.txt", "more.txt", "rules.txt", "more-rules.txt", "append.rule", "append.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{
		"-l", "targets.txt",
		"-w", "admin{?ld#2}",
		"-o", "full",
		"-d", "dict.txt",
		"-d", "default",
		"--dict=more.txt",
		"-r", "rules.txt",
		"-r", "default",
		"--rules=more-rules.txt",
		"-R", "append.rule",
		"--append=append.txt",
		"--raw", "request.txt",
		"-f", "out.json",
		"--dump-file=dump.jsonl",
		"-c", "spray.yaml",
		"--config=custom.yaml",
		"--extract-config", "extract.yaml",
	}
	got := toolargs.ResolveRelativePaths(args, sprayFileFlags, sprayValueFlags, dir)
	got = toolargs.ResolveRelativeExistingPaths(got, sprayExistingFileFlags, sprayValueFlags, dir)
	want := []string{
		"-l", filepath.Join(dir, "targets.txt"),
		"-w", "admin{?ld#2}",
		"-o", "full",
		"-d", filepath.Join(dir, "dict.txt"),
		"-d", "default",
		"--dict=" + filepath.Join(dir, "more.txt"),
		"-r", filepath.Join(dir, "rules.txt"),
		"-r", "default",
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

func TestRunStdinListReadsBeforeAcquiringGlobalLock(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	cmd := New(nil)
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, err := cmd.Run(t.Context(), &coretool.Execution{
			Args:   []string{"-l", "-", "-j"},
			Dir:    t.TempDir(),
			Stdin:  pr,
			Stdout: &out,
			Stderr: &out,
		})
		done <- err
	}()

	// Wait briefly to ensure spray is blocked reading stdin, then prove the
	// global spray lock is still free (no starvation or pipeline deadlock).
	time.Sleep(50 * time.Millisecond)
	acquireCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	release, err := scanengine.AcquireSpray(acquireCtx)
	if err != nil {
		t.Fatalf("spray -l - held global spray lock while waiting for stdin: %v", err)
	}
	release()

	_, _ = io.WriteString(pw, server.URL+"\n")
	_ = pw.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("spray -l - failed: %v\n%s", err, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("spray -l - did not complete after stdin closed")
	}
	if !strings.Contains(out.String(), server.URL) {
		t.Fatalf("spray -l - output missing target %s:\n%s", server.URL, out.String())
	}
}

func TestRunEmptyStdinListReturnsCleanly(t *testing.T) {
	dir := t.TempDir()
	// Place a bogus .spray.yaml in dir to verify empty stdin does not fall back to it.
	if err := os.WriteFile(filepath.Join(dir, ".spray.yaml"), []byte("invalid: [yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := New(nil)
	var out bytes.Buffer
	_, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-l", "-", "-j"},
		Dir:    dir,
		Stdin:  strings.NewReader("# only comment\n\n"),
		Stdout: &out,
		Stderr: &out,
	})
	if err != nil {
		t.Fatalf("empty stdin list returned error: %v (out=%q)", err, out.String())
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty output for empty stdin list, got %q", out.String())
	}
}

func TestSprayFDAllowlistAndHelpValueBoundary(t *testing.T) {
	cmd := New(nil)
	// -H -h has "-h" as a header value, NOT a help request.
	if toolargs.HasHelpFlag([]string{"-u", "http://127.0.0.1", "-H", "-h"}, sprayValueFlags) {
		t.Fatal("HasHelpFlag mistook header value -h for help")
	}
	if toolargs.HasHelpFlag([]string{"--", "-h"}, sprayValueFlags) {
		t.Fatal("HasHelpFlag scanned past --")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	guarded := toolargs.WithAllowedFDs(t.Context(), nil)
	for _, badArgs := range [][]string{
		{"-u", "http://127.0.0.1:1", "-d", fmt.Sprintf("/dev/fd/%d", r.Fd())},
		{"-u", "http://127.0.0.1:1", "-f", "/dev/stdout"},
		{"-u", "http://127.0.0.1:1", "-f", fmt.Sprintf("/dev/fd/%d", w.Fd())},
		{"-u", "http://127.0.0.1:1", "--poc-config", fmt.Sprintf("/dev/fd/%d", r.Fd())},
		{"-u", "http://127.0.0.1:1", "--finger-file", fmt.Sprintf("/dev/fd/%d", r.Fd())},
	} {
		var out bytes.Buffer
		if _, err := cmd.Run(guarded, &coretool.Execution{Args: badArgs, Dir: t.TempDir(), Stdout: &out, Stderr: &out}); err == nil {
			t.Fatalf("spray %v succeeded under WithAllowedFDs guard", badArgs)
		}
	}
}

func TestSprayTargetlessMultiStdinAndOrderedLists(t *testing.T) {
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("one"))
	}))
	defer srv1.Close()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("two"))
	}))
	defer srv2.Close()

	cmd := New(nil)
	dir := t.TempDir()

	// 1. Targetless spray must return an explicit error instead of falling back to host os.Stdin.
	var out bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-j"},
		Dir:    dir,
		Stdout: &out,
		Stderr: &out,
	}); err == nil || !strings.Contains(err.Error(), "no input targets specified") {
		t.Fatalf("targetless spray err = %v, want explicit no-target error", err)
	}

	// 2. `-l` follows last-flag-wins order whether `-l -` comes first or last
	// (no `-u` rewrite that would override a later `-l extra.txt`).
	if err := os.WriteFile(filepath.Join(dir, "extra.txt"), []byte(srv2.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-l", "-", "-l", "extra.txt", "-j"},
		Dir:    dir,
		Stdin:  strings.NewReader(srv1.URL + "\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("spray -l - -l extra.txt error = %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), srv2.URL) || strings.Contains(out.String(), srv1.URL) {
		t.Fatalf("spray -l - -l extra.txt should scan only %s (last -l wins):\n%s", srv2.URL, out.String())
	}

	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-l", "extra.txt", "-l", "-", "-j"},
		Dir:    dir,
		Stdin:  strings.NewReader(srv1.URL + "\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("spray -l extra.txt -l - error = %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), srv1.URL) || strings.Contains(out.String(), srv2.URL) {
		t.Fatalf("spray -l extra.txt -l - should scan only %s (last -l wins):\n%s", srv1.URL, out.String())
	}

	// 3. Repeated stdin stream flags (`-l - -l -`) share cached stdin instead of draining to empty.
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-l", "-", "-l", "-", "-j"},
		Dir:    dir,
		Stdin:  strings.NewReader(srv1.URL + "\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("spray -l - -l - error = %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), srv1.URL) {
		t.Fatalf("spray -l - -l - missed cached stdin target:\n%s", out.String())
	}
}

func TestRunReportsZeroHitSummary(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream gateway error", http.StatusBadGateway)
	}))
	defer proxy.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dict.txt"), []byte("admin\nlogin\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		args     []string
		toStderr bool
		want     []string
	}{
		{"proxy errors", []string{"-u", "http://127.0.0.1:1", "--proxy", proxy.URL, "-T", "2"}, false, []string{", errors=", "502"}},
		{"proxy errors json", []string{"-u", "http://127.0.0.1:1", "--proxy", proxy.URL, "-T", "2", "-j"}, true, []string{", errors=", "502"}},
		{"brute init failure", []string{"-u", "http://127.0.0.1:1", "-d", "dict.txt", "--proxy", proxy.URL, "-T", "2"}, false, []string{", init_failures=1", "502"}},
		{"no errors", []string{"-u", server.URL, "--offset", "5"}, false, []string{", errors=0\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if _, err := New(nil).Run(context.Background(), &coretool.Execution{
				Args:   tc.args,
				Dir:    dir,
				Stdout: &stdout,
				Stderr: &stderr,
			}); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			summary, other := stdout.String(), stderr.String()
			if tc.toStderr {
				summary, other = other, summary
			}
			if other != "" {
				t.Fatalf("unexpected output on the other stream: %q", other)
			}
			if !strings.HasPrefix(summary, "[spray] completed: 0 hits, requests=") {
				t.Fatalf("summary = %q, want zero-hit summary", summary)
			}
			for _, want := range tc.want {
				if !strings.Contains(summary, want) {
					t.Fatalf("summary = %q, want %q", summary, want)
				}
			}
		})
	}
}

func TestRunWithHitsPrintsNoSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><head><title>OK</title></head><body>ok</body></html>"))
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	if _, err := New(nil).Run(context.Background(), &coretool.Execution{
		Args:   []string{"-u", server.URL, "-j"},
		Dir:    t.TempDir(),
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if stdout.Len() == 0 || strings.Contains(stdout.String()+stderr.String(), "[spray] completed") {
		t.Fatalf("stdout = %q, stderr = %q, want hits without a summary", stdout.String(), stderr.String())
	}
}

func TestRunReportsZeroHitSummaryInBruteModeWhenOnlyIndexBaselineMatches(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><head><title>Root</title></head><body>root</body></html>"))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dict.txt"), []byte("nonexistent-alpha\nnonexistent-beta\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if _, err := New(nil).Run(context.Background(), &coretool.Execution{
		Args:   []string{"-u", server.URL, "-d", "dict.txt"},
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !strings.Contains(stdout.String(), "[spray] completed: 0 hits, requests=") {
		t.Fatalf("brute scan with only [index] baseline did not emit zero-hit summary:\nstdout=%q\nstderr=%q", stdout.String(), stderr.String())
	}
}

func TestRunTargetlessFailsFastWithoutWaitingForGlobalLock(t *testing.T) {
	release, err := scanengine.AcquireSpray(t.Context())
	if err != nil {
		t.Fatalf("AcquireSpray: %v", err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	_, runErr := New(nil).Run(ctx, &coretool.Execution{
		Args:   []string{"-j"},
		Dir:    t.TempDir(),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "no input targets specified") {
		t.Fatalf("targetless spray err = %v, want immediate no-target error while lock held", runErr)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr on targetless fast-fail: %q", stderr.String())
	}
}

func TestRunEmitsWaitNoticeWhenQueuedBehindGlobalLock(t *testing.T) {
	prevDelay := sprayWaitNoticeDelay
	sprayWaitNoticeDelay = 20 * time.Millisecond
	defer func() { sprayWaitNoticeDelay = prevDelay }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	release, err := scanengine.AcquireSpray(t.Context())
	if err != nil {
		t.Fatalf("AcquireSpray: %v", err)
	}

	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, runErr := New(nil).Run(t.Context(), &coretool.Execution{
			Args:   []string{"-u", server.URL, "-j"},
			Dir:    t.TempDir(),
			Stdout: &stdout,
			Stderr: &stderr,
		})
		done <- runErr
	}()

	time.Sleep(80 * time.Millisecond)
	release()

	if runErr := <-done; runErr != nil {
		t.Fatalf("Run() error = %v", runErr)
	}
	if !strings.Contains(stderr.String(), "waiting for another spray scan to finish") {
		t.Fatalf("stderr = %q, want lock wait notice", stderr.String())
	}
}
