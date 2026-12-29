package search

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// stubUpstreams answers by host and returns the hosts in call order.
func stubUpstreams(c *Client, answer func(*http.Request) (int, string)) *[]string {
	hosts := &[]string{}
	c.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		*hosts = append(*hosts, r.URL.Host)
		status, body := answer(r)
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	return hosts
}

func TestKeenableIsUsedBeforeTavily(t *testing.T) {
	client := New(Config{KeenableKey: "kn-key", Keys: "tv-key"})
	hosts := stubUpstreams(client, func(r *http.Request) (int, string) {
		if r.Header.Get("X-API-Key") != "kn-key" {
			t.Errorf("missing Keenable key header: %v", r.Header)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["query"] != "nginx cve" || body["max_results"] != float64(2) || body["mode"] != "realtime" {
			t.Errorf("unexpected request: %v", body)
		}
		return http.StatusOK, `{"results":[{"title":"One","url":"https://one.test","snippet":"first"},{"title":"Two","url":"https://two.test"}]}`
	})
	out, err := client.Execute(t.Context(), []string{"nginx cve", "--num", "2"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[1] One", "https://one.test", "first", "[2] Two", "https://two.test"} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
	if !slices.Equal(*hosts, []string{"api.keenable.ai"}) {
		t.Fatalf("unexpected upstream calls: %v", *hosts)
	}
}

func TestKeenableFailureFallsBackToTavily(t *testing.T) {
	for name, reply := range map[string]struct {
		status int
		body   string
	}{
		"error status":     {http.StatusPaymentRequired, `{"code":"insufficient_credits"}`},
		"no results array": {http.StatusOK, `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			client := New(Config{KeenableKey: "kn-key", Keys: "tv-key"})
			hosts := stubUpstreams(client, func(r *http.Request) (int, string) {
				if r.URL.Host == "api.keenable.ai" {
					return reply.status, reply.body
				}
				return http.StatusOK, `{"results":[{"title":"Tavily","url":"https://tavily-result.test"}]}`
			})
			out, err := client.Execute(t.Context(), []string{"query"})
			if err != nil || !strings.Contains(out, "https://tavily-result.test") {
				t.Fatalf("fallback failed: out=%q err=%v", out, err)
			}
			if !slices.Equal(*hosts, []string{"api.keenable.ai", "api.tavily.com"}) {
				t.Fatalf("unexpected upstream calls: %v", *hosts)
			}
		})
	}
}

func TestKeenableErrorIsReportedWhenEveryUpstreamFails(t *testing.T) {
	client := New(Config{KeenableKey: "kn-key", Keys: "tv-key", DisableDDG: true})
	stubUpstreams(client, func(*http.Request) (int, string) { return http.StatusUnauthorized, "denied" })
	_, err := client.Execute(t.Context(), []string{"query"})
	if err == nil || !strings.Contains(err.Error(), "keenable returned HTTP 401") || !strings.Contains(err.Error(), "tavily returned HTTP 401") {
		t.Fatalf("missing upstream failure: %v", err)
	}
}

func TestKeenableIsSkippedWithoutKeyOrWithTavilyGateway(t *testing.T) {
	for name, config := range map[string]Config{
		"no key":         {Keys: "tv-key"},
		"tavily gateway": {KeenableKey: "kn-key", Keys: "tv-key", BaseURL: "https://gateway.test/tavily"},
	} {
		t.Run(name, func(t *testing.T) {
			client := New(config)
			hosts := stubUpstreams(client, func(*http.Request) (int, string) { return http.StatusOK, `{"results":[]}` })
			if _, err := client.Execute(t.Context(), []string{"query"}); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(*hosts, "api.keenable.ai") || len(*hosts) != 1 {
				t.Fatalf("unexpected upstream calls: %v", *hosts)
			}
		})
	}
}

func TestKeenableTransportErrorIsWrapped(t *testing.T) {
	refused := errors.New("refused")
	client := New(Config{KeenableKey: "kn-key"})
	client.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, refused })
	if _, err := client.searchKeenable(t.Context(), "query", 1); !errors.Is(err, refused) {
		t.Fatalf("transport error was not wrapped: %v", err)
	}
}
