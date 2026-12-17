package neutron

import (
	"bytes"
	"context"
	"encoding/json"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/neutron/operators"
	neutronhttp "github.com/chainreactors/neutron/protocols/http"
	"github.com/chainreactors/neutron/templates"
	sdkneutron "github.com/chainreactors/sdk/neutron"
	"github.com/chainreactors/sdk/pkg/association"
	sdktypes "github.com/chainreactors/sdk/pkg/types"
	"net"
	nethttp "net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNormalizeNucleiStyleArgs(t *testing.T) {
	got := normalizeNucleiStyleArgs([]string{
		"-u", "http://127.0.0.1",
		"-tags", "cve,rce",
		"-severity=high,critical",
		"-rl", "20",
		"-eid", "skip-me",
	})
	want := []string{
		"-u", "http://127.0.0.1",
		"--tags", "cve,rce",
		"--severity=high,critical",
		"--rate-limit", "20",
		"--exclude-id", "skip-me",
	}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("normalizeNucleiStyleArgs() = %#v, want %#v", got, want)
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
	loaded, err := loadNeutronTemplatePaths([]string{path}, proxyURL)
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
}
