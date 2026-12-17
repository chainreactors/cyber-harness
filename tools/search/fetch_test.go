package search

import (
	"bytes"
	"context"
	coretool "github.com/chainreactors/cyber/core/tool"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func execFetch(t *testing.T, cmd *FetchCommand, args []string) string {
	t.Helper()
	var output bytes.Buffer
	if _, err := cmd.Run(context.Background(), &coretool.Execution{Args: args, Stdout: &output, Stderr: &output}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	return output.String()
}

func TestFetchExecutePreservesExplicitHTTPURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body><h1>HTTP target</h1><p>plain service</p></body></html>"))
	}))
	defer server.Close()

	cmd := NewFetchCommand()
	out := execFetch(t, cmd, []string{server.URL})
	if !strings.Contains(out, "Fetched: "+server.URL) {
		t.Fatalf("output = %q, want explicit http URL", out)
	}
	if !strings.Contains(out, "HTTP target") {
		t.Fatalf("output = %q, want page content", out)
	}
}

func TestFetchUsesCallScopedRunnerProxy(t *testing.T) {
	var proxyHits int
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		if r.URL.Path != "/through-proxy" {
			t.Errorf("proxy request path = %q, want /through-proxy", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("proxied"))
	}))
	defer proxy.Close()

	cmd := NewFetchCommand()
	var output bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{proxy.URL + "/through-proxy"},
		Env:    []string{"ALL_PROXY=" + proxy.URL},
		Stdout: &output,
		Stderr: &output,
	})
	if err != nil {
		t.Fatalf("fetch through call-scoped proxy: %v", err)
	}
	if proxyHits != 1 || !strings.Contains(output.String(), "proxied") {
		t.Fatalf("proxy hits=%d output=%q, want one proxied response", proxyHits, output.String())
	}
}

func TestFetchCacheHitReturnsCachedContent(t *testing.T) {
	callCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hello world"))
	}))
	defer server.Close()

	cmd := NewFetchCommand()

	out1 := execFetch(t, cmd, []string{server.URL})
	out2 := execFetch(t, cmd, []string{server.URL})

	if callCount != 1 {
		t.Fatalf("expected 1 HTTP call, got %d (cache miss)", callCount)
	}
	if out1 != out2 {
		t.Fatal("cached response differs from original")
	}
}

func TestFetchClearCacheInvalidatesEntries(t *testing.T) {
	callCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("data"))
	}))
	defer server.Close()

	cmd := NewFetchCommand()
	execFetch(t, cmd, []string{server.URL})
	cmd.ClearCache()
	execFetch(t, cmd, []string{server.URL})
	if callCount != 2 {
		t.Fatalf("expected 2 HTTP calls after cache clear, got %d", callCount)
	}
}

func TestFetchCacheMarksRecentGetsAsMostRecent(t *testing.T) {
	cache := newURLCache()
	cache.Set("a", &cacheEntry{content: "a", size: 1, fetchedAt: time.Now()})
	cache.Set("b", &cacheEntry{content: "b", size: 1, fetchedAt: time.Now()})

	if _, ok := cache.Get("a"); !ok {
		t.Fatal("expected cache hit for a")
	}
	cache.Set("a", &cacheEntry{content: "new-a", size: 2, fetchedAt: time.Now()})

	if got, want := strings.Join(cache.order, ","), "b,a"; got != want {
		t.Fatalf("cache order = %q, want %q", got, want)
	}
	if cache.totalSize != 3 {
		t.Fatalf("totalSize = %d, want 3", cache.totalSize)
	}
}

func TestFetchSameHostRedirectIsFollowed(t *testing.T) {
	mux := http.NewServeMux()
	var serverURL string
	mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, serverURL+"/new", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/new", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("landed"))
	})
	server := httptest.NewServer(mux)
	serverURL = server.URL
	defer server.Close()

	cmd := NewFetchCommand()
	out := execFetch(t, cmd, []string{server.URL + "/old"})
	if !strings.Contains(out, "landed") {
		t.Fatalf("output = %q, expected content from /new", out)
	}
}

func TestFetchSeeOtherRedirectIsFollowed(t *testing.T) {
	mux := http.NewServeMux()
	var serverURL string
	mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, serverURL+"/new", http.StatusSeeOther)
	})
	mux.HandleFunc("/new", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("see other landed"))
	})
	server := httptest.NewServer(mux)
	serverURL = server.URL
	defer server.Close()

	cmd := NewFetchCommand()
	out := execFetch(t, cmd, []string{server.URL + "/old"})
	if !strings.Contains(out, "see other landed") {
		t.Fatalf("output = %q, expected content from /new", out)
	}
}

func TestFetchCrossHostRedirectReportsToAgent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://other.example.com/page", http.StatusFound)
	}))
	defer server.Close()

	cmd := NewFetchCommand()
	out := execFetch(t, cmd, []string{server.URL})
	if !strings.Contains(out, "REDIRECT DETECTED") {
		t.Fatalf("output = %q, want redirect message", out)
	}
	if !strings.Contains(out, "other.example.com") {
		t.Fatalf("output = %q, want redirect URL", out)
	}
}

func TestFetchValidateURLRejectsLongURL(t *testing.T) {
	long := "https://example.com/" + strings.Repeat("a", maxURLLength)
	err := validateURL(long)
	if err == nil {
		t.Fatal("expected error for long URL")
	}
	if !strings.Contains(err.Error(), "too long") {
		t.Fatalf("error = %q, want 'too long'", err)
	}
}

func TestFetchValidateURLRejectsUserInfo(t *testing.T) {
	err := validateURL("https://user:pass@example.com/")
	if err == nil {
		t.Fatal("expected error for URL with userinfo")
	}
	if !strings.Contains(err.Error(), "username") {
		t.Fatalf("error = %q, want 'username'", err)
	}
}

func TestFetchValidateURLRejectsSinglePartHostname(t *testing.T) {
	err := validateURL("https://localhost/path")
	if err == nil {
		t.Fatal("expected error for single-part hostname")
	}
}

func TestFetchBinaryContentDetection(t *testing.T) {
	for _, ct := range []string{
		"application/pdf",
		"image/png",
		"image/jpeg",
		"audio/mpeg",
		"video/mp4",
		"application/zip",
		"application/octet-stream",
	} {
		if !isBinaryContentType(ct) {
			t.Errorf("isBinaryContentType(%q) = false, want true", ct)
		}
	}
	for _, ct := range []string{
		"text/html",
		"text/plain",
		"application/json",
		"text/xml",
	} {
		if isBinaryContentType(ct) {
			t.Errorf("isBinaryContentType(%q) = true, want false", ct)
		}
	}
}

func TestFetchBinaryContentReturnsDescription(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.4 fake pdf content"))
	}))
	defer server.Close()

	cmd := NewFetchCommand()
	out := execFetch(t, cmd, []string{server.URL})
	if !strings.Contains(out, "Binary content") {
		t.Fatalf("output = %q, want binary content notice", out)
	}
	if !strings.Contains(out, "application/pdf") {
		t.Fatalf("output = %q, want content-type", out)
	}
}

func TestFetchBinaryContentIsCached(t *testing.T) {
	callCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.4 fake pdf content"))
	}))
	defer server.Close()

	cmd := NewFetchCommand()
	out1 := execFetch(t, cmd, []string{server.URL})
	out2 := execFetch(t, cmd, []string{server.URL})
	if callCount != 1 {
		t.Fatalf("expected 1 HTTP call, got %d", callCount)
	}
	if out1 != out2 {
		t.Fatal("cached binary response differs from original")
	}
}

func TestFetchIsPermittedRedirect(t *testing.T) {
	tests := []struct {
		original string
		redirect string
		want     bool
	}{
		{"https://example.com/a", "https://example.com/b", true},
		{"https://example.com/a", "https://www.example.com/b", true},
		{"https://www.example.com/a", "https://example.com/b", true},
		{"https://example.com/a", "https://other.example/b", false},
		{"https://example.com/a", "http://example.com/b", false},
		{"https://example.com:443/a", "https://example.com:8080/b", false},
	}
	for _, tt := range tests {
		got := isPermittedRedirect(tt.original, tt.redirect)
		if got != tt.want {
			t.Errorf("isPermittedRedirect(%q, %q) = %v, want %v", tt.original, tt.redirect, got, tt.want)
		}
	}
}

func TestFetchOutputIncludesContentType(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"key":"value"}`))
	}))
	defer server.Close()

	cmd := NewFetchCommand()
	out := execFetch(t, cmd, []string{server.URL})
	if !strings.Contains(out, "Content-Type: application/json") {
		t.Fatalf("output = %q, want Content-Type header", out)
	}
}

func TestFetchExtractHintFiltersContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("Section A: irrelevant\n\nSection B: CVSS 9.8 critical\n\nSection C: also irrelevant"))
	}))
	defer server.Close()

	cmd := NewFetchCommand()
	out := execFetch(t, cmd, []string{server.URL, "--extract", "CVSS"})
	if !strings.Contains(out, "CVSS 9.8") {
		t.Fatalf("output = %q, want CVSS section", out)
	}
}

func TestFetchHelpFlagPrintsUsage(t *testing.T) {
	cmd := NewFetchCommand()
	for _, args := range [][]string{{"--help"}, {"-h"}, {"https://example.com", "--help"}} {
		if out := execFetch(t, cmd, args); out != cmd.Usage()+"\n" {
			t.Fatalf("fetch %v output = %q, want usage", args, out)
		}
	}
}

func TestFetchNonSuccessStatusReportsBodyPreview(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<html><body><script>var x=1;</script><h1>Access denied</h1><p>" + strings.Repeat("blocked ", 200) + "</p></body></html>"))
	}))
	defer server.Close()

	var output bytes.Buffer
	_, err := NewFetchCommand().Run(context.Background(), &coretool.Execution{Args: []string{server.URL}, Stdout: &output, Stderr: &output})
	if err == nil {
		t.Fatal("expected error for HTTP 403")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "HTTP 403 Forbidden\nBody preview: ") || !strings.Contains(msg, "Access denied") {
		t.Fatalf("error = %q, want status and body preview", msg)
	}
	if strings.Contains(msg, "<h1>") || strings.Contains(msg, "var x=1") {
		t.Fatalf("error = %q, want HTML converted to text", msg)
	}
	if preview := strings.TrimPrefix(msg, "HTTP 403 Forbidden\nBody preview: "); len(preview) > errPreviewLen {
		t.Fatalf("preview length = %d, want at most %d", len(preview), errPreviewLen)
	}
}

func TestFetchClosesIdleConnectionsAfterRun(t *testing.T) {
	closed := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	defer server.Close()

	execFetch(t, NewFetchCommand(), []string{server.URL})
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("fetch left its keep-alive connection open after Run returned")
	}
}
