package curl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coretool "github.com/chainreactors/cyber/core/tool"
)

func TestParseRetryOptions(t *testing.T) {
	r, err := Parse([]string{"--retry=2", "--retry-delay", "0.25", "--retry-max-time=12.5", "http://example.test"})
	if err != nil || r.Retry != 2 || r.RetryDelay != 250*time.Millisecond || r.RetryMaxTime != 12500*time.Millisecond {
		t.Fatalf("retry options = %+v, %v", r, err)
	}
	r, err = Parse([]string{"--retry=3", "--retry=0", "--retry-delay=2", "--retry-delay=0", "--retry-max-time=5", "--retry-max-time=0", "http://example.test"})
	if err != nil || r.Retry != 0 || r.RetryDelay != 0 || r.RetryMaxTime != 0 {
		t.Fatalf("last retry options = %+v, %v", r, err)
	}
	for _, flag := range []string{"retry", "retry-delay", "retry-max-time"} {
		t.Run(flag, func(t *testing.T) {
			if _, err := Parse([]string{"http://example.test", "--" + flag}); err == nil {
				t.Fatal("missing value accepted")
			}
			invalid := []string{"", "-1", "invalid", "NaN", "+Inf", "1e100", "9223372036854775808000"}
			if flag == "retry" {
				invalid = append(invalid, "1.5")
			}
			for _, value := range invalid {
				if _, err := Parse([]string{"--" + flag + "=" + value, "http://example.test"}); err == nil {
					t.Errorf("invalid %s value %q accepted", flag, value)
				}
			}
			if !strings.Contains(New().Usage(), "--"+flag) {
				t.Error("option missing from command help")
			}
		})
	}
}

func TestRetryHTTPStatuses(t *testing.T) {
	for _, status := range []int{408, 429, 500, 502, 503, 504, 522, 524, 400, 401, 404, 501} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) <= 2 {
					w.WriteHeader(status)
					io.WriteString(w, "temporary failure")
					return
				}
				io.WriteString(w, "recovered")
			}))
			defer srv.Close()
			out, stderr, err := run(t, []string{"-fsS", "--retry", "2", "--retry-delay=.001", "-w", "|%{http_code}", srv.URL}, "", "")
			switch status {
			case 400, 401, 404, 501:
				if calls.Load() != 1 || err == nil || !strings.Contains(err.Error(), "(22)") || out != "|"+strconv.Itoa(status) {
					t.Fatalf("non-transient response: calls=%d output=%q error=%v", calls.Load(), out, err)
				}
			default:
				if calls.Load() != 3 || err != nil || out != "recovered|200" {
					t.Fatalf("retry response: calls=%d output=%q error=%v", calls.Load(), out, err)
				}
			}
			if stderr != "" {
				t.Fatalf("silent retries wrote diagnostics: %q", stderr)
			}
		})
	}
}

func TestRetryDisabledByDefault(t *testing.T) {
	for _, args := range [][]string{nil, {"--retry=0"}, {"--retry-delay=.001", "--retry-max-time=1"}} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(503)
			io.WriteString(w, "unavailable")
		}))
		out, _, err := run(t, append(args, srv.URL), "", "")
		srv.Close()
		if calls.Load() != 1 || err != nil || out != "unavailable" {
			t.Fatalf("implicit retry: args=%v calls=%d output=%q error=%v", args, calls.Load(), out, err)
		}
	}
}

func TestRetryOutputFilesAndExhaustion(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("fail=", fail), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(503)
				io.WriteString(w, "unavailable")
			}))
			defer srv.Close()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "body"), []byte("keep existing file"), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--retry=2", "--retry-delay=.001", "-o", "body", "-D", "headers", "--trace-ascii", "trace", "-w", "|%{http_code}", srv.URL}
			if fail {
				args = append(args, "--fail")
			}
			out, stderr, err := run(t, args, "", dir)
			if calls.Load() != 3 || out != "|503" || strings.Count(stderr, "Will retry") != 2 {
				t.Fatalf("exhaustion: calls=%d output=%q stderr=%q error=%v", calls.Load(), out, stderr, err)
			}
			wantBody := "unavailable"
			if fail {
				wantBody = "keep existing file"
				if err == nil || !strings.Contains(err.Error(), "(22)") {
					t.Fatalf("--fail did not retain final error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(filepath.Join(dir, "body"))
			if err != nil || string(body) != wantBody {
				t.Fatalf("output body = %q, error=%v", body, err)
			}
			headers, err := os.ReadFile(filepath.Join(dir, "headers"))
			if err != nil || strings.Count(string(headers), "HTTP/1.1 503") != 3 {
				t.Fatalf("retry headers missing or duplicated: %q, %v", headers, err)
			}
			trace, err := os.ReadFile(filepath.Join(dir, "trace"))
			if err != nil || strings.Count(string(trace), "=> Send header") != 3 {
				t.Fatalf("retry trace missing: %q, %v", trace, err)
			}
		})
	}
}

func TestRetryStreamingStdout(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			io.WriteString(w, "failed;")
			return
		}
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	out, _, err := run(t, []string{"--retry=1", "--retry-delay=.001", "-N", "-o", "-", srv.URL}, "", "")
	if err != nil || out != "failed;ok" || calls.Load() != 2 {
		t.Fatalf("streamed output = %q, calls=%d, error=%v", out, calls.Load(), err)
	}
}

func TestRetryReplaysOriginalRequest(t *testing.T) {
	for _, kind := range []string{"data", "multipart", "query"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "payload")
			if err := os.WriteFile(path, []byte("original\x00\nbody"), 0600); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			var requestMu sync.Mutex
			var firstBody, firstType, firstURI, firstMethod string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				requestMu.Lock()
				defer requestMu.Unlock()
				if calls.Add(1) == 1 {
					firstBody, firstType, firstURI, firstMethod = string(body), r.Header.Get("Content-Type"), r.RequestURI, r.Method
					if err := os.WriteFile(path, []byte("changed between attempts"), 0600); err != nil {
						t.Error(err)
					}
					http.SetCookie(w, &http.Cookie{Name: "session", Value: "retry", Path: "/"})
					w.WriteHeader(503)
					return
				}
				if string(body) != firstBody || r.Header.Get("Content-Type") != firstType || r.RequestURI != firstURI || r.Method != firstMethod {
					t.Errorf("retry changed body, type, URL or method: %q %q %q %q", body, r.Header.Get("Content-Type"), r.RequestURI, r.Method)
				}
				if cookie, err := r.Cookie("session"); err != nil || cookie.Value != "retry" {
					t.Errorf("retry lost cookie: %v %v", cookie, err)
				}
				io.WriteString(w, "ok")
			}))
			defer srv.Close()
			args := []string{"-fsS", "--retry=1", "--retry-delay=.001", srv.URL + "/original?existing=1"}
			switch kind {
			case "data":
				args = append(args, "--data-binary", "@payload")
			case "multipart":
				args = append(args, "-F", "upload=@payload")
			case "query":
				args = append(args, "-G", "-d", "new=2")
			}
			out, _, err := run(t, args, "", dir)
			if err != nil || out != "ok" || calls.Load() != 2 {
				t.Fatalf("replay: output=%q calls=%d error=%v", out, calls.Load(), err)
			}
		})
	}
}

func TestRetryOutputToDevice(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
		}
		io.WriteString(w, "body")
	}))
	defer srv.Close()
	out, _, err := run(t, []string{"--retry=1", "--retry-delay=.001", "-o", os.DevNull, "-w", "%{http_code}", srv.URL}, "", "")
	if err != nil || out != "200" || calls.Load() != 2 {
		t.Fatalf("device output: calls=%d output=%q error=%v", calls.Load(), out, err)
	}
}

func TestRetryResetsPerAttemptTimeout(t *testing.T) {
	for _, partialBody := range []bool{false, true} {
		t.Run(fmt.Sprint("partial=", partialBody), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					if partialBody {
						io.WriteString(w, "partial body that must be removed")
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
					return
				}
				time.Sleep(30 * time.Millisecond)
				io.WriteString(w, "ok")
			}))
			defer srv.Close()
			dir := t.TempDir()
			out, _, err := run(t, []string{"--retry=1", "--retry-delay=.001", "--max-time=.2", "-N", "-o", "body", "-w", "%{http_code}", srv.URL}, "", dir)
			if err != nil || calls.Load() != 2 || out != "200" {
				t.Fatalf("per-attempt timeout: output=%q calls=%d error=%v", out, calls.Load(), err)
			}
			body, err := os.ReadFile(filepath.Join(dir, "body"))
			if err != nil || string(body) != "ok" {
				t.Fatalf("partial output survived retry: %q, %v", body, err)
			}
		})
	}
}

type retryCancelWriter struct{ cancel context.CancelFunc }

func (w retryCancelWriter) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

func TestRetryWaitHonorsCancellation(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprint("deadline=", deadline), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(503)
			}))
			defer srv.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var stderr io.Writer = retryCancelWriter{cancel}
			wantErr := context.Canceled
			if deadline {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 100*time.Millisecond)
				defer stop()
				stderr = io.Discard
				wantErr = context.DeadlineExceeded
			}
			r, err := Parse([]string{"--retry=2", "--retry-delay=10", srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			err = New().do(ctx, r, coretool.Egress{}, "", nil, io.Discard, stderr)
			if !errors.Is(err, wantErr) || calls.Load() != 1 || time.Since(started) > 2*time.Second {
				t.Fatalf("retry ignored cancellation: calls=%d elapsed=%s error=%v", calls.Load(), time.Since(started), err)
			}
		})
	}
}

func TestRetryWindow(t *testing.T) {
	for _, tc := range []struct {
		name, delay, window, retryAfter string
		firstDelay, secondDelay         time.Duration
		wantCalls                       int32
	}{
		{name: "zero delay selects backoff", delay: "0", window: ".1", wantCalls: 1},
		{name: "retry after exceeds window", delay: ".001", window: ".1", retryAfter: "10", wantCalls: 1},
		{name: "first attempt uses window", delay: ".001", window: ".01", firstDelay: 30 * time.Millisecond, wantCalls: 1},
		{name: "started retry may finish later", delay: ".001", window: ".2", secondDelay: 250 * time.Millisecond, wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					time.Sleep(tc.firstDelay)
					w.Header().Set("Retry-After", tc.retryAfter)
					w.WriteHeader(503)
					return
				}
				time.Sleep(tc.secondDelay)
				io.WriteString(w, "ok")
			}))
			defer srv.Close()
			_, _, err := run(t, []string{"--retry=2", "--retry-delay=" + tc.delay, "--retry-max-time=" + tc.window, srv.URL}, "", "")
			if err != nil || calls.Load() != tc.wantCalls {
				t.Fatalf("retry window: calls=%d want=%d error=%v", calls.Load(), tc.wantCalls, err)
			}
		})
	}
}

func TestRetryDoesNotRetryTruncatedResponse(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(503)
		io.WriteString(w, "short")
	}))
	defer srv.Close()
	_, _, err := run(t, []string{"--retry=2", "--retry-delay=.001", srv.URL}, "", "")
	if err == nil || !strings.Contains(err.Error(), "(56)") || calls.Load() != 1 {
		t.Fatalf("non-timeout transfer error retried: calls=%d error=%v", calls.Load(), err)
	}
}

func TestRetryBackoffAndRetryAfter(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		attempt int
		fixed   time.Duration
		header  string
		want    time.Duration
	}{
		{0, 0, "", time.Second},
		{1, 0, "", 2 * time.Second},
		{9, 0, "", 512 * time.Second},
		{10, 0, "", 600 * time.Second},
		{math.MaxInt, 0, "", 600 * time.Second},
		{9, 5 * time.Millisecond, "", 5 * time.Millisecond},
		{0, 0, "3", 3 * time.Second},
		{0, 0, now.Add(5 * time.Second).Format(http.TimeFormat), 5 * time.Second},
		{0, 0, now.Add(-time.Hour).Format(http.TimeFormat), time.Second},
		{0, 0, "nonsense", time.Second},
		{0, 0, "-1", time.Second},
		{0, 0, "184467440737095516160", time.Duration(math.MaxInt64)},
	} {
		r := &Request{RetryDelay: tc.fixed}
		resp := &http.Response{Header: http.Header{"Retry-After": {tc.header}}}
		if got := r.retryDelay(resp, tc.attempt, now); got != tc.want {
			t.Errorf("attempt=%d fixed=%s Retry-After=%q: delay=%s want=%s", tc.attempt, tc.fixed, tc.header, got, tc.want)
		}
	}
}
