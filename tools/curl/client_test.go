package curl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	coreevents "github.com/chainreactors/cyber/core/events"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
)

// run is a small harness: parse args, execute against a real server, capture
// stdout/stderr. It never routes through a proxy (env is empty), so it exercises
// the client and naturalization logic directly.
func run(t *testing.T, args []string, env, workDir string) (stdout, stderr string, err error) {
	t.Helper()
	req, perr := Parse(args)
	if perr != nil {
		return "", "", perr
	}
	var out, errb strings.Builder
	c := New()
	var egress coretool.Egress
	if env != "" {
		egress = coretool.ResolveEgress([]string{env}, c.Proxy)
	}
	err = c.do(context.Background(), req, egress, workDir, nil, &out, &errb)
	return out.String(), errb.String(), err
}

func TestGetWritesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("hello"))
	}))
	defer srv.Close()

	out, _, err := run(t, []string{srv.URL}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if out != "hello" {
		t.Fatalf("body = %q", out)
	}
}

func TestResponseEmitsSprayArtifact(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hello"))
	}))
	defer srv.Close()

	bus := coreevents.New()
	var artifact *toolpb.Artifact
	bus.Observe(func(event *aop.Event) {
		decoded := new(toolpb.Artifact)
		if extension := event.GetExtension(); extension != nil && extension.UnmarshalTo(decoded) == nil {
			artifact = decoded
		}
	})
	req, err := Parse([]string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	if err := New().WithEvents(bus).do(context.Background(), req, coretool.Egress{}, "", nil, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if artifact == nil {
		t.Fatal("response did not emit an artifact")
	}
	expectedURL := srv.URL + "/"
	if artifact.Tool != "spray" || artifact.Kind != toolpb.ArtifactKindWeb || artifact.Target != expectedURL {
		t.Fatalf("artifact metadata = %+v", artifact)
	}
	var summary struct {
		URL         string `json:"url"`
		Status      int    `json:"status"`
		ContentType string `json:"content_type"`
		BodyLength  int64  `json:"body_length"`
	}
	if err := json.Unmarshal(artifact.Data, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.URL != expectedURL || summary.Status != http.StatusOK || summary.ContentType != "text/plain" || summary.BodyLength != 5 {
		t.Fatalf("artifact data = %+v", summary)
	}
}

func TestRunLocalEmitsSprayArtifact(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("local-ok"))
	}))
	defer srv.Close()

	var emitted []coretool.LocalArtifact
	rt := coretool.NewLocalRuntime("curl", []string{"-o", os.DevNull, srv.URL}, "", "", nil, nil, func(art coretool.LocalArtifact) error {
		emitted = append(emitted, art)
		return nil
	}, nil)
	if err := RunLocal(t.Context(), rt); err != nil {
		t.Fatalf("RunLocal error = %v", err)
	}
	if len(emitted) != 1 {
		t.Fatalf("emitted artifacts = %d, want 1", len(emitted))
	}
	expectedURL := srv.URL + "/"
	if emitted[0].Tool != "spray" || emitted[0].Kind != toolpb.ArtifactKindWeb || emitted[0].Target != expectedURL {
		t.Fatalf("artifact metadata = %+v", emitted[0])
	}
	var summary struct {
		URL        string `json:"url"`
		Status     int    `json:"status"`
		BodyLength int64  `json:"body_length"`
	}
	if err := json.Unmarshal(emitted[0].Data, &summary); err != nil {
		t.Fatalf("unmarshal artifact: %v", err)
	}
	if summary.URL != expectedURL || summary.Status != http.StatusOK || summary.BodyLength != int64(len("local-ok")) {
		t.Fatalf("artifact summary = %+v", summary)
	}
}

func TestDefaultBrowserHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	defer srv.Close()

	if _, _, err := run(t, []string{srv.URL}, "", ""); err != nil {
		t.Fatal(err)
	}
	if ua := got.Get("User-Agent"); !strings.Contains(ua, "Chrome/") {
		t.Fatalf("default UA not a browser: %q", ua)
	}
	for _, h := range []string{"Accept", "Accept-Language", "Sec-Fetch-Mode", "Upgrade-Insecure-Requests"} {
		if got.Get(h) == "" {
			t.Fatalf("missing default header %s", h)
		}
	}
}

func TestUserAgentOverride(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer srv.Close()

	if _, _, err := run(t, []string{"-A", "mybot/1.0", srv.URL}, "", ""); err != nil {
		t.Fatal(err)
	}
	if got.Get("User-Agent") != "mybot/1.0" {
		t.Fatalf("UA override ignored: %q", got.Get("User-Agent"))
	}
}

func TestHeaderOverrideAndRemove(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer srv.Close()

	if _, _, err := run(t, []string{"-H", "Accept: application/json", "-H", "Sec-Fetch-Mode:", srv.URL}, "", ""); err != nil {
		t.Fatal(err)
	}
	if got.Get("Accept") != "application/json" {
		t.Fatalf("Accept override ignored: %q", got.Get("Accept"))
	}
	if got.Get("Sec-Fetch-Mode") != "" {
		t.Fatalf("Sec-Fetch-Mode should have been removed: %q", got.Get("Sec-Fetch-Mode"))
	}
}

func TestPostFormBody(t *testing.T) {
	var method, body, ctype string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		ctype = r.Header.Get("Content-Type")
		buf := make([]byte, r.ContentLength)
		r.Body.Read(buf)
		body = string(buf)
	}))
	defer srv.Close()

	if _, _, err := run(t, []string{"-d", "a=1&b=2", srv.URL}, "", ""); err != nil {
		t.Fatal(err)
	}
	if method != "POST" || body != "a=1&b=2" || ctype != "application/x-www-form-urlencoded" {
		t.Fatalf("post wrong: %s %q %q", method, body, ctype)
	}
}

func TestGetFoldsDataIntoQuery(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { query = r.URL.RawQuery }))
	defer srv.Close()

	if _, _, err := run(t, []string{"-G", "-d", "a=1&b=2", srv.URL}, "", ""); err != nil {
		t.Fatal(err)
	}
	if query != "a=1&b=2" {
		t.Fatalf("query = %q", query)
	}
}

func TestIncludeHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test", "yes")
		w.Write([]byte("body"))
	}))
	defer srv.Close()

	out, _, err := run(t, []string{"-i", srv.URL}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "X-Test: yes") || !strings.HasSuffix(out, "body") {
		t.Fatalf("-i output wrong:\n%s", out)
	}
}

func TestNoFollowByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" {
			http.Redirect(w, r, "/b", http.StatusFound)
			return
		}
		w.Write([]byte("final"))
	}))
	defer srv.Close()

	out, _, err := run(t, []string{"-w", "%{http_code}", srv.URL + "/a"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out, "302") {
		t.Fatalf("expected 302 without -L, got %q", out)
	}
}

func TestFollowRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" {
			http.Redirect(w, r, "/b", http.StatusFound)
			return
		}
		w.Write([]byte("final"))
	}))
	defer srv.Close()

	out, _, err := run(t, []string{"-L", "-w", " %{http_code} %{num_redirects} %{url_effective}", srv.URL + "/a"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if out != "final 200 1 "+srv.URL+"/b" {
		t.Fatalf("expected followed body, got %q", out)
	}
}

func TestOutputToFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("saved")) }))
	defer srv.Close()

	dir := t.TempDir()
	if _, _, err := run(t, []string{"-o", "resp.txt", srv.URL}, "", dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "resp.txt"))
	if err != nil || string(data) != "saved" {
		t.Fatalf("file content = %q err %v", data, err)
	}
}

func TestCookieRoundTrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("sid"); err == nil {
			w.Write([]byte("sid=" + c.Value))
		}
		http.SetCookie(w, &http.Cookie{Name: "srv", Value: "1"})
	}))
	defer srv.Close()

	dir := t.TempDir()
	out, _, err := run(t, []string{"-b", "sid=abc", "-c", "jar.txt", srv.URL}, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if out != "sid=abc" {
		t.Fatalf("cookie not sent: %q", out)
	}
	jar, err := os.ReadFile(filepath.Join(dir, "jar.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(jar), "# Netscape HTTP Cookie File") {
		t.Fatalf("jar not written in netscape format:\n%s", jar)
	}
}

func TestBasicAuth(t *testing.T) {
	var user, pass string
	var ok bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok = r.BasicAuth()
	}))
	defer srv.Close()

	if _, _, err := run(t, []string{"-u", "alice:secret", srv.URL}, "", ""); err != nil {
		t.Fatal(err)
	}
	if !ok || user != "alice" || pass != "secret" {
		t.Fatalf("basic auth wrong: %v %q %q", ok, user, pass)
	}
}

func TestDataURLEncode(t *testing.T) {
	var body, ctype string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body, ctype = string(b), r.Header.Get("Content-Type")
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "q.txt"), []byte("x y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := run(t, []string{
		"--data-urlencode", "q=a b&c=d",
		"--data-urlencode", "file@q.txt",
		"--data-urlencode", "plain",
		srv.URL,
	}, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	want := "q=a%20b%26c%3Dd&file=x%20y%0A&plain"
	if body != want {
		t.Fatalf("body = %q, want %q", body, want)
	}
	if ctype != "application/x-www-form-urlencoded" {
		t.Fatalf("content-type = %q", ctype)
	}
}

func TestMultipartForm(t *testing.T) {
	var field, fileName, fileContent, fileType, ctype string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctype = r.Header.Get("Content-Type")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			return
		}
		field = r.FormValue("field")
		f, fh, err := r.FormFile("up")
		if err != nil {
			t.Errorf("form file: %v", err)
			return
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		fileName, fileContent, fileType = fh.Filename, string(b), fh.Header.Get("Content-Type")
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("file-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := run(t, []string{"-F", "field=value", "-F", "up=@a.txt;type=text/plain", srv.URL}, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ctype, "multipart/form-data; boundary=") {
		t.Fatalf("content-type = %q", ctype)
	}
	if field != "value" || fileName != "a.txt" || fileContent != "file-bytes" || fileType != "text/plain" {
		t.Fatalf("multipart wrong: field=%q file=%q %q %q", field, fileName, fileContent, fileType)
	}
}

func TestProxyOverride(t *testing.T) {
	// A stand-in proxy answers directly, so a response proves -x steered the
	// request away from the target.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.RequestURI, "http://") {
			t.Errorf("proxy got non-absolute URI %q", r.RequestURI)
		}
		w.Write([]byte("via-proxy"))
	}))
	defer proxy.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("direct"))
	}))
	defer target.Close()

	out, _, err := run(t, []string{"-x", proxy.URL, target.URL}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if out != "via-proxy" {
		t.Fatalf("body = %q, want via-proxy", out)
	}
}

func TestRunnerEgressProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.RequestURI, "http://") {
			t.Errorf("proxy got non-absolute URI %q", r.RequestURI)
		}
		_, _ = w.Write([]byte("via-runner-egress"))
	}))
	defer proxy.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("direct"))
	}))
	defer target.Close()

	out, _, err := run(t, []string{target.URL}, "ALL_PROXY="+proxy.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if out != "via-runner-egress" {
		t.Fatalf("body = %q, want via-runner-egress", out)
	}
}

func TestDumpHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Dump-Test", "yes")
		_, _ = w.Write([]byte("body"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	out, _, err := run(t, []string{"-D", "headers.txt", srv.URL}, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if out != "body" {
		t.Fatalf("body = %q, want body", out)
	}
	headerData, err := os.ReadFile(filepath.Join(dir, "headers.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(headerData), "X-Dump-Test: yes") || !strings.Contains(string(headerData), "200 OK") {
		t.Fatalf("dumped headers missing status/header:\n%s", headerData)
	}
}

func TestDumpHeadersIncludesRedirectResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			w.Header().Set("X-First", "yes")
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		w.Header().Set("X-Second", "yes")
		_, _ = w.Write([]byte("final"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	out, _, err := run(t, []string{"-L", "-D", "headers.txt", srv.URL + "/start"}, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if out != "final" {
		t.Fatalf("body = %q", out)
	}
	data, err := os.ReadFile(filepath.Join(dir, "headers.txt"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "X-First: yes") || !strings.Contains(text, "X-Second: yes") || !strings.Contains(text, "302 Found") || !strings.Contains(text, "200 OK") {
		t.Fatalf("redirect headers = %q", text)
	}
}

func TestTraceASCIIFileContainsWireMarkersAndSanitizedData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Trace", "yes")
		_, _ = w.Write([]byte("hello\x00world\xff"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	out, _, err := run(t, []string{"--trace-ascii", "trace.log", "-d", "secret=body", srv.URL}, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if out != "hello\x00world\xff" {
		t.Fatalf("response body = %q", out)
	}
	trace, err := os.ReadFile(filepath.Join(dir, "trace.log"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(trace)
	for _, marker := range []string{"=> Send header", "=> Send data", "<= Recv header", "<= Recv data", "0000:"} {
		if !strings.Contains(text, marker) {
			t.Fatalf("trace missing %q:\n%s", marker, text)
		}
	}
	if !strings.Contains(text, "secret=body") || !strings.Contains(text, "hello.world.") {
		t.Fatalf("trace did not contain expected ASCII/body representation:\n%s", text)
	}
}

func TestTraceASCIIDashAndPercentDestinations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("body"))
	}))
	defer srv.Close()

	out, errOut, err := run(t, []string{"--trace-ascii", "-", srv.URL}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "=> Send header") || !strings.Contains(out, "body") {
		t.Fatalf("trace '-' should share stdout with body: %q", out)
	}
	if errOut != "" {
		t.Fatalf("trace '-' wrote stderr: %q", errOut)
	}

	out, errOut, err = run(t, []string{"--trace-ascii", "%", srv.URL}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if out != "body" || !strings.Contains(errOut, "=> Send header") {
		t.Fatalf("trace '%%' should use stderr: stdout=%q stderr=%q", out, errOut)
	}
}

func TestTraceASCIIFormatterHandlesCRLFAndRawOffsets(t *testing.T) {
	var output bytes.Buffer
	trace := &asciiTrace{w: &output}
	data := append(bytes.Repeat([]byte{'A'}, 64), '\r', '\n', 'B')
	trace.block("<=", "Recv data", data)
	text := output.String()
	if !strings.Contains(text, "0000: "+strings.Repeat("A", 64)+"\n") {
		t.Fatalf("first trace row = %q", text)
	}
	if strings.Contains(text, "0040:") {
		t.Fatalf("trace emitted an empty CRLF row = %q", text)
	}
	if !strings.Contains(text, "0042: B\n") {
		t.Fatalf("CRLF did not advance the raw offset: %q", text)
	}
}

func TestTraceASCIIResponseHeadersUseCurlCallbackBlocks(t *testing.T) {
	resp := &http.Response{
		Proto:  "HTTP/1.1",
		Status: "200 OK",
		Header: http.Header{"X-First": {"one"}, "X-Second": {"two"}},
	}
	blocks := traceResponseHeaderBlocks(resp)
	if len(blocks) != 4 { // status, two fields, terminating CRLF
		t.Fatalf("header blocks = %d, want 4: %#v", len(blocks), blocks)
	}
	if string(blocks[0]) != "HTTP/1.1 200 OK\r\n" || string(blocks[len(blocks)-1]) != "\r\n" {
		t.Fatalf("header block boundaries are not curl-shaped: %#v", blocks)
	}
}

func TestTraceASCIIIncludesRedirectTransfers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("final"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	if _, _, err := run(t, []string{"-L", "--trace-ascii", "trace.log", srv.URL + "/start"}, "", dir); err != nil {
		t.Fatal(err)
	}
	trace, err := os.ReadFile(filepath.Join(dir, "trace.log"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(trace)
	if strings.Count(text, "=> Send header") < 2 || strings.Count(text, "<= Recv header") < 2 {
		t.Fatalf("redirect trace did not include both transfers:\n%s", text)
	}
}

func TestHeadRequest(t *testing.T) {
	var method string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		w.Header().Set("X-Head-Test", "yes")
		_, _ = w.Write([]byte("must-not-be-returned"))
	}))
	defer srv.Close()

	out, _, err := run(t, []string{"-I", srv.URL}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodHead {
		t.Fatalf("method = %q, want HEAD", method)
	}
	if !strings.Contains(out, "X-Head-Test: yes") || strings.Contains(out, "must-not-be-returned") {
		t.Fatalf("head output = %q", out)
	}
}

func TestHeadFlagKeepsExplicitMethodButSuppressesBody(t *testing.T) {
	var method string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		w.Header().Set("X-Head-Test", "yes")
		_, _ = w.Write([]byte("must-not-be-returned"))
	}))
	defer srv.Close()

	out, _, err := run(t, []string{"-I", "-X", "GET", srv.URL}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet {
		t.Fatalf("method = %q, want GET", method)
	}
	if !strings.Contains(out, "X-Head-Test: yes") || strings.Contains(out, "must-not-be-returned") {
		t.Fatalf("header-only explicit-method output = %q", out)
	}
}

func TestDefaultPathNormalizationAndPathAsIs(t *testing.T) {
	paths := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.EscapedPath()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if _, _, err := run(t, []string{srv.URL + "/a/../b/./c"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run(t, []string{"--path-as-is", srv.URL + "/a/../b/./c"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := <-paths; got != "/b/c" {
		t.Fatalf("default path = %q, want /b", got)
	}
	if got := <-paths; got != "/a/../b/./c" {
		t.Fatalf("--path-as-is path = %q, want /a/../b", got)
	}
}

func TestPathNormalizationHandlesEncodedDots(t *testing.T) {
	paths := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.EscapedPath()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if _, _, err := run(t, []string{srv.URL + "/%2e%2e/x"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run(t, []string{"--path-as-is", srv.URL + "/%2e%2e/x"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := <-paths; got != "/x" {
		t.Fatalf("default encoded dot path = %q, want /x", got)
	}
	if got := <-paths; got != "/%2e%2e/x" {
		t.Fatalf("--path-as-is encoded dot path = %q", got)
	}
}

func TestHeadGetDataUsesQuery(t *testing.T) {
	var method, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.RequestURI()
		w.Header().Set("X-Head-Get", "yes")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	out, _, err := run(t, []string{"-I", "-G", "-d", "a=1", srv.URL}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodHead || path != "/?a=1" {
		t.Fatalf("request = %s %s, want HEAD /?a=1", method, path)
	}
	if !strings.Contains(out, "X-Head-Get: yes") {
		t.Fatalf("head output = %q", out)
	}
}

func TestFailSuppressesHTTPErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not-found-body"))
	}))
	defer srv.Close()

	out, _, err := run(t, []string{"-f", srv.URL}, "", "")
	if err == nil || !strings.Contains(err.Error(), "(22)") {
		t.Fatalf("error = %v, want curl status 22", err)
	}
	if out != "" {
		t.Fatalf("--fail emitted response body %q", out)
	}
}

func TestFailLeavesOutputFileUntouchedWithoutInclude(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not-found-body"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "existing.txt")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := run(t, []string{"-f", "-o", "existing.txt", srv.URL}, "", dir)
	if err == nil || !strings.Contains(err.Error(), "(22)") {
		t.Fatalf("error = %v, want curl status 22", err)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil || string(data) != "old" {
		t.Fatalf("--fail changed output file: %q err=%v", data, readErr)
	}
}

func TestShortMaxTimeAliasBoundsTransfer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte("late"))
	}))
	defer srv.Close()

	started := time.Now()
	_, _, err := run(t, []string{"-m", "0.01", srv.URL}, "", "")
	if err == nil || !strings.Contains(err.Error(), "(28)") {
		t.Fatalf("-m timeout error = %v, want curl status 28", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("-m timeout took %s", elapsed)
	}
}

func TestResolveMapsDialWithoutChangingHost(t *testing.T) {
	var gotHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		_, _ = w.Write([]byte("resolved"))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port := u.Port()
	out, _, err := run(t, []string{
		"--resolve", "example.test:" + port + ":127.0.0.1",
		"http://example.test:" + port + "/path",
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if out != "resolved" {
		t.Fatalf("body = %q", out)
	}
	if gotHost != "example.test:"+port {
		t.Fatalf("Host = %q, want example.test:%s", gotHost, port)
	}
}

func TestResolvePreservesTLSServerNameAndHost(t *testing.T) {
	var gotHost string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		_, _ = w.Write([]byte("secure-resolved"))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := run(t, []string{
		"-k", "--resolve", "example.test:" + u.Port() + ":127.0.0.1",
		"https://example.test:" + u.Port() + "/",
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if out != "secure-resolved" {
		t.Fatalf("body = %q", out)
	}
	if gotHost != "example.test:"+u.Port() {
		t.Fatalf("Host = %q, want example.test:%s", gotHost, u.Port())
	}
}

func TestResolveReportsProxyConnectDenial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "127.0.0.1:80" {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
		}
		http.Error(w, "private-proxy-detail", http.StatusProxyAuthRequired)
	}))
	defer srv.Close()
	if _, _, err := run(t, []string{
		"--resolve", "example.test:80:127.0.0.1", "-x", srv.URL,
		"http://example.test/",
	}, "", ""); err == nil || !strings.Contains(err.Error(), "HTTP 407") || strings.Contains(err.Error(), "private-proxy-detail") {
		t.Fatalf("resolve with proxy error = %v", err)
	}
}

func TestResolveWildcardMapsDial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("wildcard"))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := run(t, []string{
		"--resolve", "*:" + u.Port() + ":127.0.0.1",
		"http://any-host.invalid:" + u.Port() + "/",
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if out != "wildcard" {
		t.Fatalf("wildcard resolve body = %q", out)
	}
}

func TestHTTP11DisablesHTTP2Negotiation(t *testing.T) {
	var proto string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto = r.Proto
		_, _ = w.Write([]byte("ok"))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	if _, _, err := run(t, []string{"--http1.1", "-k", srv.URL}, "", ""); err != nil {
		t.Fatal(err)
	}
	if proto != "HTTP/1.1" {
		t.Fatalf("protocol = %q, want HTTP/1.1", proto)
	}
}

func TestHTTP2Negotiation(t *testing.T) {
	var proto string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto = r.Proto
		_, _ = w.Write([]byte("ok"))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	if _, _, err := run(t, []string{"--http2", "-k", srv.URL}, "", ""); err != nil {
		t.Fatal(err)
	}
	if proto != "HTTP/2.0" {
		t.Fatalf("protocol = %q, want HTTP/2.0", proto)
	}
}

func TestCurlReadsStdinAndCancelableFDPipes(t *testing.T) {
	var gotBody, gotCookie, gotForm string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			if err := r.ParseMultipartForm(1 << 20); err == nil {
				if f, _, err := r.FormFile("up"); err == nil {
					b, _ := io.ReadAll(f)
					gotForm = string(b)
					_ = f.Close()
				}
			}
		} else {
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	for _, src := range []string{"@-", "@/dev/stdin"} {
		gotBody = ""
		var out, errb bytes.Buffer
		_, err := New().Run(t.Context(), &coretool.Execution{
			Args:   []string{"-X", "POST", "-d", src, srv.URL},
			Dir:    t.TempDir(),
			Stdin:  strings.NewReader("{\"hello\":\"world\"}\n"),
			Stdout: &out,
			Stderr: &errb,
		})
		if err != nil {
			t.Fatalf("curl -d %s: %v (stderr=%s)", src, err, errb.String())
		}
		if gotBody != `{"hello":"world"}` {
			t.Fatalf("curl -d %s body = %q", src, gotBody)
		}
	}

	// Multipart upload from stdin (-F up=@-)
	gotForm = ""
	if _, err := New().Run(t.Context(), &coretool.Execution{
		Args:   []string{"-F", "up=@-", srv.URL},
		Dir:    t.TempDir(),
		Stdin:  strings.NewReader("multipart-bytes"),
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("curl -F up=@-: %v", err)
	}
	if gotForm != "multipart-bytes" {
		t.Fatalf("multipart form body = %q", gotForm)
	}

	// Cookie file from stdin (-b -)
	gotCookie = ""
	if _, err := New().Run(t.Context(), &coretool.Execution{
		Args:   []string{"-b", "-", srv.URL},
		Dir:    t.TempDir(),
		Stdin:  strings.NewReader("sid=fromstdin\n"),
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("curl -b -: %v", err)
	}
	if gotCookie != "sid=fromstdin" {
		t.Fatalf("cookie from stdin = %q", gotCookie)
	}

	// --data-urlencode name@- from stdin
	gotBody = ""
	if _, err := New().Run(t.Context(), &coretool.Execution{
		Args:   []string{"--data-urlencode", "payload@-", srv.URL},
		Dir:    t.TempDir(),
		Stdin:  strings.NewReader("a b=c"),
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("curl --data-urlencode payload@-: %v", err)
	}
	if gotBody != "payload=a%20b%3Dc" {
		t.Fatalf("--data-urlencode payload@- body = %q", gotBody)
	}

	// /dev/stdout, /dev/stderr, and -c - route through execution streams without touching host FDs.
	var outBuf, errBuf bytes.Buffer
	if _, err := New().Run(t.Context(), &coretool.Execution{
		Args:   []string{"-o", "/dev/stdout", "-D", "/dev/stderr", "--trace-ascii", "/dev/stderr", srv.URL},
		Dir:    t.TempDir(),
		Stdout: &outBuf,
		Stderr: &errBuf,
	}); err != nil {
		t.Fatalf("curl /dev/stdout & /dev/stderr: %v", err)
	}
	if outBuf.String() != "ok" || !strings.Contains(errBuf.String(), "200 OK") {
		t.Fatalf("curl std output routing: out=%q err=%q", outBuf.String(), errBuf.String())
	}

	// Retry with -o /dev/stdout must not panic on rewind.
	attempts := 0
	retrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("busy"))
			return
		}
		_, _ = w.Write([]byte("recovered"))
	}))
	defer retrySrv.Close()
	outBuf.Reset()
	if _, err := New().Run(t.Context(), &coretool.Execution{
		Args:   []string{"--retry", "1", "--retry-delay", "0.01", "-o", "/dev/stdout", retrySrv.URL},
		Dir:    t.TempDir(),
		Stdout: &outBuf,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("curl --retry -o /dev/stdout: %v", err)
	}
	if !strings.Contains(outBuf.String(), "recovered") {
		t.Fatalf("curl retry -o /dev/stdout out=%q", outBuf.String())
	}

	if runtime.GOOS == "windows" {
		return
	}
	// Write-only /dev/fd/N pipe output (-o >(cmd)) must succeed without macOS O_RDWR EACCES.
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer outR.Close()
	gotOutPipe := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(outR)
		gotOutPipe <- string(b)
	}()
	if _, err := New().Run(t.Context(), &coretool.Execution{
		Args:   []string{"-o", fmt.Sprintf("/dev/fd/%d", outW.Fd()), srv.URL},
		Dir:    t.TempDir(),
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err != nil {
		_ = outW.Close()
		t.Fatalf("curl -o /dev/fd/<write-pipe>: %v", err)
	}
	_ = outW.Close()
	if got := <-gotOutPipe; got != "ok" {
		t.Fatalf("curl -o /dev/fd/<write-pipe> got %q, want ok", got)
	}

	// Cancelable /dev/fd/N process-substitution input on Unix.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = New().Run(ctx, &coretool.Execution{
		Args:   []string{"-X", "POST", "-d", fmt.Sprintf("@/dev/fd/%d", r.Fd()), srv.URL},
		Dir:    t.TempDir(),
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("curl -d @/dev/fd cancel err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("curl -d @/dev/fd cancel stalled for %s", elapsed)
	}
}

type stalledContextReader struct{}

func (stalledContextReader) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (stalledContextReader) ReadContext(ctx context.Context, _ []byte) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

func TestCurlMaxTimeBoundsStalledStdinAndDashOutputRouting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "abc123", Path: "/"})
		_, _ = w.Write([]byte("body-dash"))
	}))
	defer srv.Close()

	// 1. -m must bound reading stalled context-aware stdin (-d @-) and return curl (28) timeout.
	started := time.Now()
	_, err := New().Run(t.Context(), &coretool.Execution{
		Args:   []string{"-m", "0.05", "-X", "POST", "-d", "@-", srv.URL},
		Dir:    t.TempDir(),
		Stdin:  stalledContextReader{},
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "curl: (28)") {
		t.Fatalf("curl -m 0.05 -d @- (ctx reader) err = %v, want curl (28) timeout", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("curl -m 0.05 -d @- (ctx reader) stalled for %s", elapsed)
	}

	// 1b. On Unix, -m must also bound reading a stalled OS pipe stdin via SetReadDeadline.
	if runtime.GOOS != "windows" {
		pr, pw, pipeErr := os.Pipe()
		if pipeErr != nil {
			t.Fatal(pipeErr)
		}
		defer pr.Close()
		defer pw.Close()

		started = time.Now()
		_, err = New().Run(t.Context(), &coretool.Execution{
			Args:   []string{"-m", "0.05", "-X", "POST", "-d", "@-", srv.URL},
			Dir:    t.TempDir(),
			Stdin:  pr,
			Stdout: io.Discard,
			Stderr: io.Discard,
		})
		if err == nil || !strings.Contains(err.Error(), "curl: (28)") {
			t.Fatalf("curl -m 0.05 -d @- (os.Pipe) err = %v, want curl (28) timeout", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("curl -m 0.05 -d @- (os.Pipe) stalled for %s", elapsed)
		}
	}

	// 2. -o -, -D -, -c -, and --trace-ascii - route to execution.Stdout without creating a literal "-" file.
	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	if _, err := New().Run(t.Context(), &coretool.Execution{
		Args:   []string{"-o", "-", "-D", "-", "-c", "-", "--trace-ascii", "-", srv.URL},
		Dir:    workDir,
		Stdout: &outBuf,
		Stderr: &errBuf,
	}); err != nil {
		t.Fatalf("curl dash outputs failed: %v", err)
	}
	out := outBuf.String()
	for _, want := range []string{"body-dash", "200 OK", "sid", "== Info:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("curl dash output missing %q: %q", want, out)
		}
	}
	if _, statErr := os.Stat(filepath.Join(workDir, "-")); !os.IsNotExist(statErr) {
		t.Fatalf("curl dash output created literal '-' file: statErr=%v", statErr)
	}

	// 3. -s -c /dev/fd/99 under bridge allowlist must fail instead of silently succeeding.
	if runtime.GOOS != "windows" {
		guarded := toolargs.WithHostBridge(t.Context())
		_, err := New().Run(guarded, &coretool.Execution{
			Args:   []string{"-s", "-c", "/dev/fd/99", srv.URL},
			Dir:    workDir,
			Stdout: io.Discard,
			Stderr: io.Discard,
		})
		if err == nil || !strings.Contains(err.Error(), "curl: (23)") {
			t.Fatalf("curl -s -c /dev/fd/99 err = %v, want curl (23)", err)
		}

		// 4. CURL_CA_BUNDLE pointing to an unforwarded host FD must be blocked in host-bridge mode.
		caR, caW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer caR.Close()
		defer caW.Close()
		_, err = New().Run(guarded, &coretool.Execution{
			Args:   []string{srv.URL},
			Dir:    workDir,
			Env:    []string{fmt.Sprintf("CURL_CA_BUNDLE=/dev/fd/%d", caR.Fd())},
			Stdout: io.Discard,
			Stderr: io.Discard,
		})
		if err == nil || !strings.Contains(err.Error(), "not forwarded") {
			t.Fatalf("curl CURL_CA_BUNDLE unforwarded FD err = %v, want not forwarded", err)
		}

		// 5. -m bounds stalled output pipe (-o and --trace-ascii) and returns curl (28).
		bigBody := strings.Repeat("Z", 512<<10)
		bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, bigBody)
		}))
		defer bigSrv.Close()

		for _, flag := range []string{"-o", "--trace-ascii"} {
			t.Run("max_time_stalled_pipe_"+flag, func(t *testing.T) {
				pr, pw, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer pr.Close()
				defer pw.Close()
				allowed := t.Context()
				started := time.Now()
				_, err = New().Run(allowed, &coretool.Execution{
					Args:   []string{"-m", "0.08", flag, fmt.Sprintf("/dev/fd/%d", pw.Fd()), bigSrv.URL},
					Dir:    workDir,
					Stdout: io.Discard,
					Stderr: io.Discard,
				})
				if err == nil || !strings.Contains(err.Error(), "curl: (28)") {
					t.Fatalf("curl -m 0.08 %s stalled pipe err = %v, want curl (28)", flag, err)
				}
				if elapsed := time.Since(started); elapsed > 2*time.Second {
					t.Fatalf("curl -m 0.08 %s stalled for %s", flag, elapsed)
				}
			})
		}
	}
}
