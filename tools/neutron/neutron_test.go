package neutron

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/chainreactors/fingers/alias"
	"github.com/chainreactors/neutron/operators"
	neutronhttp "github.com/chainreactors/neutron/protocols/http"
	neutronnet "github.com/chainreactors/neutron/protocols/network"
	neutronssl "github.com/chainreactors/neutron/protocols/ssl"
	"github.com/chainreactors/neutron/templates"
	sdkneutron "github.com/chainreactors/sdk/neutron"
	"github.com/chainreactors/sdk/pkg/association"
	sdktypes "github.com/chainreactors/sdk/pkg/types"
	"io"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestNormalizeNucleiStyleArgs(t *testing.T) {
	got := toolargs.NormalizeFlags([]string{
		"-u", "http://127.0.0.1",
		"-tags", "cve,rce",
		"-severity=high,critical",
		"-rl", "20",
		"-eid", "skip-me",
		"-list", "targets.txt",
	}, neutronKnownFlags, neutronFlagAliases)
	want := []string{
		"-u", "http://127.0.0.1",
		"--tags", "cve,rce",
		"--severity=high,critical",
		"--rate-limit", "20",
		"--exclude-id", "skip-me",
		"--list", "targets.txt",
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("NormalizeFlags() = %#v, want %#v", got, want)
	}
}

func TestNeutronNucleiStyleFileFlagsAndEmptyStdinList(t *testing.T) {
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "targets.txt"), []byte(srv.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := New(newTestNeutronEngine(t, testTemplate("low-info", "low", "info", "")), nil)
	cmd.SetWorkDir(t.TempDir())

	// Single-dash nuclei-style -list and -output must resolve against execution.Dir.
	var out bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-list", "targets.txt", "-output", "out.txt", "-id", "low-info"},
		Dir:    dir,
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("neutron -list targets.txt -output out.txt failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "out.txt")); err != nil {
		t.Fatalf("neutron -output out.txt not written in execution.Dir: %v", err)
	}

	// Empty stdin stream list (-l -) returns cleanly without error.
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-l", "-", "-id", "low-info"},
		Dir:    dir,
		Stdin:  strings.NewReader("# comment only\n\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("neutron -l - on empty stdin returned error: %v", err)
	}

	// Writing -o /dev/stderr routes to execution.Stderr instead of host stderr.
	var stderr bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-i", srv.URL, "-o", "/dev/stderr", "-id", "low-info"},
		Dir:    dir,
		Stdout: io.Discard,
		Stderr: &stderr,
	}); err != nil {
		t.Fatalf("neutron -o /dev/stderr failed: %v", err)
	}
	if !strings.Contains(stderr.String(), "completed targets=1") {
		t.Fatalf("neutron -o /dev/stderr stderr = %q", stderr.String())
	}
}

func TestUsageIsGeneratedFromNeutronFlags(t *testing.T) {
	usage := New(nil, nil).Usage()
	if !strings.Contains(usage, "Usage:") || !strings.Contains(usage, "neutron [OPTIONS]") {
		t.Fatalf("usage was not rendered by the neutron go-flags parser:\n%s", usage)
	}
	for _, flag := range []string{"target", "templates", "rate-limit", "restrict-templates"} {
		if !strings.Contains(usage, "--"+flag) && !strings.Contains(usage, "/"+flag) {
			t.Fatalf("usage missing generated flag %q:\n%s", flag, usage)
		}
	}
}

func TestSelectNeutronTemplatesFiltersByCommonMetadata(t *testing.T) {
	engine := newTestNeutronEngine(t,
		testTemplate("critical-cve", "critical", "cve,rce", "nginx"),
		testTemplate("low-info", "low", "info", "php"),
		testTemplate("high-cve", "high", "cve", "nginx"),
	)
	index := association.NewIndex()
	index.Build(nil, engine.Get())

	selected, filtered := selectNeutronTemplates(engine, index, options{
		Fingers:           []string{"nginx"},
		Tags:              []string{"cve"},
		Severities:        []string{"critical", "high"},
		ExcludeSeverities: []string{"high"},
	})
	if !filtered {
		t.Fatal("filtered = false, want true")
	}
	if len(selected) != 1 || selected[0].Id != "critical-cve" {
		t.Fatalf("selected = %#v, want only critical-cve", templateIDs(selected))
	}
}

func TestCommandTemplateListSupportsNucleiStyleFlagsAndJSON(t *testing.T) {
	cmd := New(newTestNeutronEngine(t,
		testTemplate("critical-cve", "critical", "cve,rce", "nginx"),
		testTemplate("low-info", "low", "info", "php"),
	), nil)

	var output bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{Args: []string{"-tl", "-severity", "critical", "-tags", "cve", "-j"}, Stdout: &output, Stderr: &output})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	out := output.String()
	var result map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &result); err != nil {
		t.Fatalf("json output = %q, error = %v", out, err)
	}
	if result["template_id"] != "critical-cve" || result["severity"] != "critical" {
		t.Fatalf("result = %#v", result)
	}
}

func TestCommandLoadsTemplatesFromPathAndCanRestrict(t *testing.T) {
	dir := t.TempDir()
	templatePath := filepath.Join(dir, "custom.yml")
	err := os.WriteFile(templatePath, []byte(`id: custom-poc
info:
  name: Custom POC
  severity: high
  tags: custom
http:
  - method: GET
    path:
      - '{{BaseURL}}'
    matchers:
      - type: word
        words:
          - definitely-not-present
`), 0644)
	if err != nil {
		t.Fatal(err)
	}

	cmd := New(newTestNeutronEngine(t, testTemplate("embedded", "low", "embedded", "")), nil)
	var output bytes.Buffer
	_, err = cmd.Run(context.Background(), &coretool.Execution{Args: []string{"--template-list", "-t", templatePath}, Stdout: &output, Stderr: &output})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	out := output.String()
	if !strings.Contains(out, "custom-poc") || strings.Contains(out, "embedded") {
		t.Fatalf("output = %q", out)
	}
}

func TestExplicitTemplateLoaderBindsCallProxy(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	hit := make(chan struct{}, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			select {
			case hit <- struct{}{}:
			default:
			}
			_ = conn.Close()
		}
	}()

	path := filepath.Join(t.TempDir(), "custom.yml")
	if err := os.WriteFile(path, []byte(`id: proxy-bound
info:
  name: proxy-bound
  severity: info
http:
  - method: GET
    path:
      - '{{BaseURL}}'
`), 0600); err != nil {
		t.Fatal(err)
	}

	proxyURL := "http://" + listener.Addr().String()
	loaded, err := loadNeutronTemplatePaths(t.Context(), []string{path}, nil, proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || len(loaded[0].GetRequests()) != 1 {
		t.Fatalf("loaded templates = %#v, want one HTTP template", loaded)
	}
	client := loaded[0].GetRequests()[0].GetHTTPClient()
	if client == nil {
		t.Fatal("compiled request has no HTTP client")
	}
	transport, ok := client.Transport.(*nethttp.Transport)
	if !ok || transport.DialContext == nil {
		t.Fatalf("compiled transport = %#v, want proxy dialer", client.Transport)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, _ := transport.DialContext(ctx, "tcp", "example.invalid:80")
	if conn != nil {
		_ = conn.Close()
	}
	select {
	case <-hit:
	case <-time.After(time.Second):
		t.Fatal("compiled template did not dial the configured proxy")
	}
}

func newTestNeutronEngine(t *testing.T, items ...*templates.Template) *sdkneutron.Engine {
	t.Helper()
	engine, err := sdkneutron.NewEngineWithTemplates((sdkneutron.Templates{}).Merge(items))
	if err != nil {
		t.Fatalf("NewEngineWithTemplates() error = %v", err)
	}
	return engine
}

func testTemplate(id, severity, tags string, fingers ...string) *templates.Template {
	return &templates.Template{
		Id:      id,
		Fingers: fingers,
		Info: templates.Info{
			Name:     id,
			Severity: severity,
			Tags:     tags,
		},
		RequestsHTTP: []*neutronhttp.Request{
			{
				Method: "GET",
				Path:   []string{"{{BaseURL}}"},
				Operators: operators.Operators{
					Matchers: []*operators.Matcher{
						{Type: "word", Words: []string{"definitely-not-present"}},
					},
				},
			},
		},
	}
}

func templateIDs(items []*templates.Template) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil {
			out = append(out, item.Id)
		}
	}
	return out
}

func TestNeutronResultFromExecutionCarriesExchange(t *testing.T) {
	op := &operators.Result{
		Request:  "GET /am/version HTTP/1.1\r\nHost: example.test\r\n\r\n",
		Response: "HTTP/1.1 200 OK\r\n\r\nidentifier=3.3M2.0",
	}
	op.Matched = true
	record := (&sdkneutron.ExecuteResult{TypedResult: sdktypes.NewResult(true, nil, op)}).TemplateResult(
		"https://example.test",
	)
	if record.Request != op.Request {
		t.Fatalf("request not carried through: got %q, want %q", record.Request, op.Request)
	}
	if record.Response != op.Response {
		t.Fatalf("response not carried through: got %q, want %q", record.Response, op.Response)
	}

	// Consumers read the JSON, not the struct: a missing tag is the same outage.
	var decoded map[string]any
	if err := json.Unmarshal([]byte(formatNeutronResult(record, true)), &decoded); err != nil {
		t.Fatalf("decode neutron JSON: %v", err)
	}
	if decoded["request"] != op.Request || decoded["response"] != op.Response {
		t.Fatalf("exchange missing from JSON output: %#v", decoded)
	}
}

func TestCommandStatsIncludeErrorSamples(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := "http://" + listener.Addr().String()
	listener.Close()

	cmd := New(newTestNeutronEngine(t, testTemplate("unreachable-check", "info", "probe")), nil)
	var output bytes.Buffer
	_, err = cmd.Run(context.Background(), &coretool.Execution{Args: []string{"-u", target, "--id", "unreachable-check", "--timeout", "2"}, Stdout: &output, Stderr: &output})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	out := output.String()
	if !strings.Contains(out, "errors=1 error_samples=[unreachable-check "+target+": ") {
		t.Fatalf("output = %q, want error sample for unreachable target", out)
	}

	var stdout, stderr bytes.Buffer
	_, err = cmd.Run(context.Background(), &coretool.Execution{Args: []string{"-u", target, "--id", "unreachable-check", "--timeout", "2", "--json"}, Stdout: &stdout, Stderr: &stderr})
	if err != nil {
		t.Fatalf("Run(--json) error = %v", err)
	}
	if strings.Contains(stdout.String(), "[neutron] completed") {
		t.Fatalf("json stdout = %q, want no stats line", stdout.String())
	}
	if !strings.Contains(stderr.String(), "errors=1 error_samples=[unreachable-check "+target+": ") {
		t.Fatalf("json stderr = %q, want stats line with error sample", stderr.String())
	}
}

func TestNeutronTemplateAndOutputFDAllowlistAndStdinTemplate(t *testing.T) {
	tmplYAML := `id: stdin-poc
info:
  name: stdin-poc
  severity: info
http:
  - method: GET
    path:
      - '{{BaseURL}}'
`
	// 1. -t - reads template from execution.Stdin.
	loaded, err := loadNeutronTemplatePaths(t.Context(), []string{"-"}, strings.NewReader(tmplYAML), "")
	if err != nil {
		t.Fatalf("loadNeutronTemplatePaths(-): %v", err)
	}
	if len(loaded) != 1 || loaded[0].Id != "stdin-poc" {
		t.Fatalf("loaded = %#v, want [stdin-poc]", loaded)
	}

	// 2. Unforwarded /dev/fd/N must be rejected on both -t and -o under host-bridge mode.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	guarded := toolargs.WithHostBridge(t.Context())
	engine := newTestNeutronEngine(t, testTemplate("dummy", "info", "test"))
	cmd := New(engine, nil)
	for _, args := range [][]string{
		{"-i", "http://127.0.0.1:1", "-t", fmt.Sprintf("/dev/fd/%d", r.Fd())},
		{"-i", "http://127.0.0.1:1", "-o", fmt.Sprintf("/dev/fd/%d", w.Fd())},
		{"-i", "http://127.0.0.1:1", "-o", "/dev/stdin"},
	} {
		var out bytes.Buffer
		if _, err := cmd.Run(guarded, &coretool.Execution{Args: args, Stdout: &out, Stderr: &out}); err == nil {
			t.Fatalf("neutron %v succeeded under host-bridge guard", args)
		}
	}
}

func TestNeutronInputFlagPositionalArgsCachedStdinAndSymlinkOutput(t *testing.T) {
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = w.Write([]byte("matched-body"))
	}))
	defer srv.Close()

	tmpl := &templates.Template{
		Id: "body-match",
		Info: templates.Info{
			Name:     "Body Match",
			Severity: "low",
		},
		RequestsHTTP: []*neutronhttp.Request{
			{
				Method: "GET",
				Path:   []string{"{{BaseURL}}"},
				Operators: operators.Operators{
					Matchers: []*operators.Matcher{
						{Type: "word", Words: []string{"matched-body"}},
					},
				},
			},
		},
	}
	engine := newTestNeutronEngine(t, tmpl)
	cmd := New(engine, nil)
	dir := t.TempDir()

	// 1. Single-dash `-input <url>` normalizes to `--input` rather than `-i nput`.
	var out bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-input", srv.URL, "-id", "body-match", "-j"},
		Dir:    dir,
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("neutron -input failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "body-match") {
		t.Fatalf("neutron -input did not scan %s: %s", srv.URL, out.String())
	}

	// 2. Unexpected positional arguments must be rejected instead of silently ignored.
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-i", srv.URL, "stray-arg"},
		Dir:    dir,
		Stdout: &out,
		Stderr: &out,
	}); err == nil || !strings.Contains(err.Error(), "unexpected positional") {
		t.Fatalf("neutron stray positional arg err = %v, want unexpected positional error", err)
	}

	// 3. Repeated stdin consumers (`-t - -t -`) share cached stdin instead of draining to empty.
	tmplYAML := "id: stdin-tmpl\ninfo:\n  name: Stdin Tmpl\n  severity: low\nhttp:\n  - method: GET\n    path:\n      - \"{{BaseURL}}\"\n    matchers:\n      - type: word\n        words:\n          - matched-body\n"
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-i", srv.URL, "-t", "-", "-t", "-", "-j"},
		Dir:    dir,
		Stdin:  strings.NewReader(tmplYAML),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("neutron -t - -t - failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "stdin-tmpl") {
		t.Fatalf("neutron -t - -t - missed stdin template match: %s", out.String())
	}

	if runtime.GOOS == "windows" {
		return
	}

	// 4. Symlink `-o` pointing to an unforwarded /dev/fd/N must be rejected under host-bridge mode.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	fdLink := filepath.Join(dir, "out-fd-link")
	if err := os.Symlink(fmt.Sprintf("/dev/fd/%d", w.Fd()), fdLink); err != nil {
		t.Fatal(err)
	}
	guarded := toolargs.WithHostBridge(t.Context())
	out.Reset()
	if _, err := cmd.Run(guarded, &coretool.Execution{
		Args:   []string{"-i", srv.URL, "-id", "body-match", "-o", "out-fd-link"},
		Dir:    dir,
		Stdout: &out,
		Stderr: &out,
	}); err == nil || !strings.Contains(err.Error(), "not forwarded") {
		t.Fatalf("neutron -o <fd-symlink> err = %v, want unforwarded FD error", err)
	}
}

func TestLocalResourceHandlerRoundTripsHexAndAliasTemplates(t *testing.T) {
	// Include both an ASCII-hex-like sequence ("3132" -> "12", which would
	// double-decode to 0x12 if Encoding="hex" survived re-compilation) and
	// raw non-UTF-8 bytes ("fffe0001"), plus tcp/tls request aliases.
	tpls := []*templates.Template{
		{
			Id:   "hex-http",
			Info: templates.Info{Name: "Hex HTTP", Severity: "low"},
			RequestsHTTP: []*neutronhttp.Request{
				{
					Method: "GET",
					Path:   []string{"{{BaseURL}}"},
					Operators: operators.Operators{
						Matchers: []*operators.Matcher{
							{Type: "word", Encoding: "hex", Words: []string{"3132", "fffe0001"}},
						},
					},
				},
			},
		},
		{
			Id:   "tcp-alias",
			Info: templates.Info{Name: "TCP Alias", Severity: "low"},
			RequestsTCP: []*neutronnet.Request{
				{
					Address: []string{"{{Hostname}}"},
					Inputs:  []*neutronnet.Input{{Data: "PING\r\n"}},
					Operators: operators.Operators{
						Matchers: []*operators.Matcher{{Type: "word", Words: []string{"PONG"}}},
					},
				},
			},
		},
		{
			Id:   "tls-alias",
			Info: templates.Info{Name: "TLS Alias", Severity: "low"},
			RequestsTLS: []*neutronssl.Request{
				{
					Address: "{{Host}}:{{Port}}",
					Operators: operators.Operators{
						Matchers: []*operators.Matcher{{Type: "word", Words: []string{"example"}}},
					},
				},
			},
		},
	}

	hostEng, err := sdkneutron.NewEngine(sdkneutron.NewConfig().WithTemplates(tpls))
	if err != nil {
		t.Fatalf("NewEngine(host): %v", err)
	}
	defer hostEng.Close()

	cmd := New(hostEng, nil)
	rt := coretool.NewLocalRuntime("neutron", nil, "", "", nil, cmd.localResourceHandler(), nil, nil)
	selected, err := selectLocalNeutronTemplates(t.Context(), rt, options{IDs: []string{"hex-http", "tcp-alias", "tls-alias"}})
	if err != nil {
		t.Fatalf("selectLocalNeutronTemplates: %v", err)
	}
	localEng, err := sdkneutron.NewEngine(sdkneutron.NewConfig().WithTemplates(selected))
	if err != nil {
		t.Fatalf("NewEngine(local): %v", err)
	}
	defer localEng.Close()

	byID := make(map[string]*templates.Template, len(localEng.Get()))
	for _, tmpl := range localEng.Get() {
		byID[tmpl.Id] = tmpl
	}

	hexTpl := byID["hex-http"]
	if hexTpl == nil || len(hexTpl.RequestsHTTP) != 1 || len(hexTpl.RequestsHTTP[0].Matchers) != 1 {
		t.Fatalf("unexpected hex-http after round-trip: %+v", hexTpl)
	}
	gotWords := hexTpl.RequestsHTTP[0].Matchers[0].Words
	wantWords := []string{"12", "\xff\xfe\x00\x01"}
	if len(gotWords) != len(wantWords) || gotWords[0] != wantWords[0] || gotWords[1] != wantWords[1] {
		t.Fatalf("hex matcher words after round-trip = %x, want %x", gotWords, wantWords)
	}
	// Host template must not have been mutated by localResourceHandler.
	for _, ht := range hostEng.Get() {
		if ht.Id == "hex-http" && ht.RequestsHTTP[0].Matchers[0].Encoding != "hex" {
			t.Fatalf("host template matcher encoding was mutated to %q", ht.RequestsHTTP[0].Matchers[0].Encoding)
		}
	}

	if tcpTpl := byID["tcp-alias"]; tcpTpl == nil || len(tcpTpl.RequestsNetwork) != 1 {
		t.Fatalf("tcp-alias RequestsNetwork count = %v, want 1 (must not duplicate)", tcpTpl)
	}
	if tlsTpl := byID["tls-alias"]; tlsTpl == nil || len(tlsTpl.RequestsSSL) != 1 {
		t.Fatalf("tls-alias RequestsSSL count = %v, want 1 (must not duplicate)", tlsTpl)
	}
}

func TestRunLocalFingerIndexAliasSinglePassAndTemplateFileNoDoubleCompile(t *testing.T) {
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = w.Write([]byte("MATCH_INDEX_12"))
	}))
	defer srv.Close()

	tplIdx := &templates.Template{
		Id:      "idx-only-poc",
		Fingers: []string{"openresty"},
		Info:    templates.Info{Name: "Index Only", Severity: "high"},
		RequestsHTTP: []*neutronhttp.Request{{
			Method: "GET",
			Path:   []string{"{{BaseURL}}"},
			Operators: operators.Operators{
				Matchers: []*operators.Matcher{{Type: "word", Words: []string{"MATCH_INDEX_12"}}},
			},
		}},
	}
	tplGeneric := &templates.Template{
		Id:   "generic-poc",
		Info: templates.Info{Name: "Generic", Severity: "info"},
		RequestsHTTP: []*neutronhttp.Request{{
			Method: "GET",
			Path:   []string{"{{BaseURL}}"},
			Operators: operators.Operators{
				Matchers: []*operators.Matcher{{Type: "word", Words: []string{"MATCH_INDEX_12"}}},
			},
		}},
	}

	hostEng := newTestNeutronEngine(t, tplIdx, tplGeneric)
	defer hostEng.Close()
	al := &alias.Alias{Name: "nginx", Pocs: []string{"idx-only-poc"}}
	al.Compile()
	idx := association.NewIndex()
	idx.Build([]*alias.Alias{al}, hostEng.Get())
	cmd := New(hostEng, idx)

	runLocal := func(args []string, dir string) (string, string, error) {
		rt := coretool.NewLocalRuntime("neutron", args, "", "", nil, cmd.localResourceHandler(), nil, nil)
		var out, errBuf bytes.Buffer
		_, err := runNeutron(t.Context(), args, dir, "", nil, &out, &errBuf, nil, nil, nil, rt, nil)
		return out.String(), errBuf.String(), err
	}

	// 1. --finger resolved via host association.Index alias must not be dropped in shim-local mode.
	stdout, stderr, err := runLocal([]string{"-i", srv.URL, "--finger", "nginx", "-j"}, t.TempDir())
	if err != nil {
		t.Fatalf("local --finger nginx error = %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if !strings.Contains(stdout, `"template_id":"idx-only-poc"`) || !strings.Contains(stderr, "templates=1 executed=1 matched=1") {
		t.Fatalf("local --finger nginx unexpected output: stdout=%q stderr=%q", stdout, stderr)
	}

	// 2. Without --finger, finger-bound templates are filtered on the first pass (summary.Templates == executed == 1)
	// while --template-list still shows both templates.
	stdout, stderr, err = runLocal([]string{"-i", srv.URL}, t.TempDir())
	if err != nil {
		t.Fatalf("local unfiltered error = %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "template=generic-poc") || !strings.Contains(stdout, "templates=1 executed=1 matched=1") {
		t.Fatalf("local unfiltered unexpected output: stdout=%q stderr=%q", stdout, stderr)
	}
	listOut, _, listErr := runLocal([]string{"--template-list"}, t.TempDir())
	if listErr != nil {
		t.Fatalf("local --template-list error = %v", listErr)
	}
	if !strings.Contains(listOut, "generic-poc") || !strings.Contains(listOut, "idx-only-poc") {
		t.Fatalf("local --template-list missing templates: %q", listOut)
	}

	// 3. Local -t file with encoding: hex ("3132" -> "12") must not be double-compiled in shim-local mode.
	dir := t.TempDir()
	hexPath := filepath.Join(dir, "hex.yaml")
	hexYAML := `id: hex-local-file
info:
  name: Hex Local File
  severity: low
http:
  - method: GET
    path:
      - '{{BaseURL}}'
    matchers:
      - type: word
        encoding: hex
        words:
          - '3132'
`
	if err := os.WriteFile(hexPath, []byte(hexYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = runLocal([]string{"-i", srv.URL, "-t", hexPath, "-j"}, dir)
	if err != nil {
		t.Fatalf("local -t hex.yaml error = %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if !strings.Contains(stdout, `"template_id":"hex-local-file"`) || !strings.Contains(stderr, "templates=1 executed=1 matched=1") {
		t.Fatalf("local -t hex.yaml did not match (possible double-compile): stdout=%q stderr=%q", stdout, stderr)
	}
}

func TestNeutronUnmatchedHTTPAndNonHTTPExchangeAndErrorJSON(t *testing.T) {
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("X-Guard-Decision", "deny")
		w.WriteHeader(nethttp.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"forbidden"}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	httpTmplPath := filepath.Join(dir, "http-repro.yaml")
	if err := os.WriteFile(httpTmplPath, []byte(`id: http-repro
info:
  name: HTTP Repro
  severity: high
http:
  - method: GET
    path:
      - '{{BaseURL}}/admin/export'
    matchers-condition: and
    matchers:
      - type: status
        status:
          - 200
      - type: word
        words:
          - secret-export
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := New(newTestNeutronEngine(t, testTemplate("placeholder", "info", "test")), nil)
	var stdout, stderr bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-t", httpTmplPath, "-i", srv.URL, "-j", "--all"},
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		t.Fatalf("neutron unmatched HTTP failed: %v", err)
	}
	var httpRecord struct {
		Matched          bool   `json:"matched"`
		Request          string `json:"request"`
		Response         string `json:"response"`
		Error            string `json:"error"`
		ProtocolComplete bool   `json:"protocol_complete"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &httpRecord); err != nil {
		t.Fatalf("decode unmatched HTTP JSON %q: %v", stdout.String(), err)
	}
	if httpRecord.Matched {
		t.Fatalf("expected matched=false, got %+v", httpRecord)
	}
	if httpRecord.Error != "" {
		t.Fatalf("expected empty error, got %q", httpRecord.Error)
	}
	if !strings.Contains(httpRecord.Request, "GET ") || !strings.Contains(httpRecord.Request, "/admin/export") {
		t.Fatalf("expected backfilled raw request, got %q", httpRecord.Request)
	}
	if !strings.Contains(httpRecord.Response, "403 Forbidden") || !strings.Contains(httpRecord.Response, `{"error":"forbidden"}`) {
		t.Fatalf("expected backfilled 403 raw response, got %q", httpRecord.Response)
	}
	if httpRecord.ProtocolComplete {
		t.Fatalf("expected protocol_complete=false for HTTP template")
	}

	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closedLn.Addr().String()
	_ = closedLn.Close()

	stdout.Reset()
	stderr.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-t", httpTmplPath, "-i", "http://" + closedAddr, "-j", "--all", "--timeout", "2"},
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		t.Fatalf("neutron unreachable HTTP failed: %v", err)
	}
	var errRecord struct {
		Matched bool   `json:"matched"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &errRecord); err != nil {
		t.Fatalf("decode unreachable HTTP JSON %q: %v", stdout.String(), err)
	}
	if errRecord.Matched || strings.TrimSpace(errRecord.Error) == "" {
		t.Fatalf("expected matched=false and non-empty error for unreachable target, got %+v", errRecord)
	}

	tlsSrv := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusOK)
	}))
	defer tlsSrv.Close()

	sslTmplPath := filepath.Join(dir, "ssl-repro.yaml")
	if err := os.WriteFile(sslTmplPath, []byte(`id: ssl-repro
info:
  name: SSL Repro
  severity: medium
ssl:
  - address: '{{Host}}:{{Port}}'
    matchers:
      - type: word
        words:
          - nonexistent-weak-cert-marker
`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-t", sslTmplPath, "-i", tlsSrv.Listener.Addr().String(), "-j", "--all"},
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		t.Fatalf("neutron unmatched SSL failed: %v", err)
	}
	var sslRecord struct {
		Matched          bool   `json:"matched"`
		Response         string `json:"response"`
		Error            string `json:"error"`
		ProtocolComplete bool   `json:"protocol_complete"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &sslRecord); err != nil {
		t.Fatalf("decode unmatched SSL JSON %q: %v", stdout.String(), err)
	}
	if sslRecord.Matched || sslRecord.Error != "" || !sslRecord.ProtocolComplete || strings.TrimSpace(sslRecord.Response) == "" {
		t.Fatalf("expected unmatched complete SSL probe with cert summary, got %+v", sslRecord)
	}

	stdout.Reset()
	stderr.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-t", sslTmplPath, "-i", closedAddr, "-j", "--all"},
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		t.Fatalf("neutron closed SSL failed: %v", err)
	}
	var sslErrRecord struct {
		Matched          bool   `json:"matched"`
		Error            string `json:"error"`
		ProtocolComplete bool   `json:"protocol_complete"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &sslErrRecord); err != nil {
		t.Fatalf("decode closed SSL JSON %q: %v", stdout.String(), err)
	}
	if sslErrRecord.Matched || sslErrRecord.ProtocolComplete || strings.TrimSpace(sslErrRecord.Error) == "" {
		t.Fatalf("expected failed SSL probe to report error and protocol_complete=false, got %+v", sslErrRecord)
	}

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcpLn.Close()
	go func() {
		conn, acceptErr := tcpLn.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 32)
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte("-ERR NOAUTH Authentication required.\r\n"))
	}()

	netTmplPath := filepath.Join(dir, "net-repro.yaml")
	if err := os.WriteFile(netTmplPath, []byte(`id: net-repro
info:
  name: Network Repro
  severity: high
network:
  - inputs:
      - data: "PING\r\n"
    host:
      - "{{Hostname}}"
    read-size: 64
    matchers:
      - type: word
        words:
          - "+PONG"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-t", netTmplPath, "-i", tcpLn.Addr().String(), "-j", "--all"},
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		t.Fatalf("neutron unmatched network failed: %v", err)
	}
	var netRecord struct {
		Matched          bool   `json:"matched"`
		Error            string `json:"error"`
		ProtocolComplete bool   `json:"protocol_complete"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &netRecord); err != nil {
		t.Fatalf("decode unmatched network JSON %q: %v", stdout.String(), err)
	}
	if netRecord.Matched || netRecord.Error != "" || !netRecord.ProtocolComplete {
		t.Fatalf("expected unmatched complete network probe, got %+v", netRecord)
	}
}
