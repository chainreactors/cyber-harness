package proxy

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/chainreactors/cyber/core/operation"
	cfg "github.com/chainreactors/cyber/pkg/config"
)

func startHubWithStore(t *testing.T, store *FlowStore) *Hub {
	t.Helper()
	resource := newHub(NewState(""), store, t.TempDir(), true, nil)
	resource.Hub.storage = cfg.TrafficOptions{BodyStorage: "disk"}
	if err := resource.Start(t.Context()); err != nil {
		t.Fatalf("start hub: %v", err)
	}
	t.Cleanup(func() { resource.Close(context.Background()) })
	return resource.Hub
}

func leaseClient(t *testing.T, hub *Hub, callID string) (*http.Client, func()) {
	t.Helper()
	ctx := operation.ContextWithInvocation(t.Context(), operation.Invocation{CallID: callID})
	ctx, cancel := operation.Begin(ctx, "test", "http")
	proxyURL, _, release := hub.Egress(ctx)
	t.Cleanup(func() { release(); cancel(nil) })
	u, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatalf("parse hub url: %v", err)
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(u), DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		Timeout: 5 * time.Second,
	}, release
}

func closedHTTPSURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	return "https://" + addr + "/"
}

func failConnects(t *testing.T, client *http.Client, target string, n int) {
	t.Helper()
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if resp, err := client.Get(target); err == nil {
				resp.Body.Close()
				t.Error("request to a closed port succeeded")
			}
		}()
	}
	wg.Wait()
}

func countByCall(store *FlowStore, callID, method string) int {
	n := 0
	for _, flow := range store.Query(Filter{}) {
		if flow.Operation.GetCallId() == callID && flow.Request.GetMethod() == method {
			n++
		}
	}
	return n
}

func waitForCount(t *testing.T, store *FlowStore, callID, method string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if countByCall(store, callID, method) >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("call %s recorded %d %s flows, want %d", callID, countByCall(store, callID, method), method, want)
}

func TestFailedConnectFloodKeepsConcurrentCallFlows(t *testing.T) {
	target := startTestTarget(64)
	defer target.Close()
	closed := closedHTTPSURL(t)
	store := NewFlowStore(256)
	hub := startHubWithStore(t, store)

	scanner, releaseScanner := leaseClient(t, hub, "scanner")
	fetcher, _ := leaseClient(t, hub, "fetcher")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		failConnects(t, scanner, closed, 300)
	}()
	go func() {
		defer wg.Done()
		for range 5 {
			resp, err := fetcher.Get(target.URL)
			if err != nil {
				t.Errorf("fetch through hub: %v", err)
				continue
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		failConnects(t, fetcher, closed, 2)
	}()
	wg.Wait()

	waitForCount(t, store, "fetcher", http.MethodGet, 5)
	if got := countByCall(store, "fetcher", http.MethodConnect); got != 2 {
		t.Fatalf("fetcher failed CONNECTs = %d, want 2", got)
	}
	if got := countByCall(store, "scanner", http.MethodConnect); got != maxConnectErrorsPerOwner {
		t.Fatalf("scanner failed CONNECTs = %d, want %d", got, maxConnectErrorsPerOwner)
	}

	releaseScanner()
	rescanner, _ := leaseClient(t, hub, "rescanner")
	failConnects(t, rescanner, closed, maxConnectErrorsPerOwner+10)
	if got := countByCall(store, "rescanner", http.MethodConnect); got != maxConnectErrorsPerOwner {
		t.Fatalf("new lease failed CONNECTs = %d, want %d", got, maxConnectErrorsPerOwner)
	}
	if got := countByCall(store, "fetcher", http.MethodGet); got != 5 {
		t.Fatalf("fetcher HTTP flows = %d after second flood, want 5", got)
	}
}

func TestConcurrentFailedConnectsOnOneLeaseCountExactly(t *testing.T) {
	closed := closedHTTPSURL(t)
	store := NewFlowStore(1000)
	hub := startHubWithStore(t, store)
	client, release := leaseClient(t, hub, "scan")

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			failConnects(t, client, closed, 20)
		}()
	}
	wg.Wait()

	if got := countByCall(store, "scan", http.MethodConnect); got != maxConnectErrorsPerOwner {
		t.Fatalf("failed CONNECTs = %d, want %d", got, maxConnectErrorsPerOwner)
	}
	released := make(chan struct{})
	go func() {
		release()
		close(released)
	}()
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("release blocked after capped failed CONNECTs")
	}
	if store.Count() != maxConnectErrorsPerOwner {
		t.Fatalf("store holds %d flows, want %d", store.Count(), maxConnectErrorsPerOwner)
	}
}
