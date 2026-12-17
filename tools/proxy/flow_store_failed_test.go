package proxy

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	operationpb "github.com/chainreactors/cyber/aop/operation"
	traffic "github.com/chainreactors/cyber/aop/traffic"
	"github.com/chainreactors/cyber/core/operation"
	cfg "github.com/chainreactors/cyber/pkg/config"
)

func ownedRef(call string) *operationpb.Ref {
	if call == "" {
		return nil
	}
	return &operationpb.Ref{CallId: call, OperationId: call + "-op", Correlation: operationpb.Correlation_CORRELATION_EXPLICIT}
}

func addFailed(store *FlowStore, call, method string) int {
	stored := store.Add(Flow{Operation: ownedRef(call), Flow: &traffic.Flow{
		Request: &traffic.HttpRequest{Method: method}, Error: "connection refused",
	}})
	return flowSequence(stored.Id)
}

func addSucceeded(store *FlowStore, call string) int {
	stored := store.Add(Flow{Operation: ownedRef(call), Flow: &traffic.Flow{
		Request: &traffic.HttpRequest{Method: http.MethodGet}, Response: &traffic.HttpResponse{StatusCode: 200},
	}})
	return flowSequence(stored.Id)
}

func retainedSequences(store *FlowStore, call string, failed bool) []int {
	var sequences []int
	for _, flow := range store.Query(Filter{}) {
		if flow.Operation.GetCallId() == call && upstreamFailed(flow) == failed {
			sequences = append(sequences, flowSequence(flow.Id))
		}
	}
	return sequences
}

func TestFailedFlowsKeepNewestPerOwner(t *testing.T) {
	store := NewFlowStore(40)
	limit := store.failedLimit
	var flooder, unattributed, succeeded, otherFailed []int
	for i := range 100 {
		method := http.MethodConnect
		if i%2 == 1 {
			method = http.MethodGet
		}
		flooder = append(flooder, addFailed(store, "flooder", method))
		unattributed = append(unattributed, addFailed(store, "", method))
		if i%10 == 0 {
			succeeded = append(succeeded, addSucceeded(store, "fetcher"))
		}
		if i == 50 {
			otherFailed = append(otherFailed, addFailed(store, "fetcher", http.MethodConnect))
		}
	}

	if got := retainedSequences(store, "fetcher", false); !slices.Equal(got, succeeded) {
		t.Fatalf("fetcher exchanges = %v, want %v", got, succeeded)
	}
	if got := retainedSequences(store, "fetcher", true); !slices.Equal(got, otherFailed) {
		t.Fatalf("fetcher failures = %v, want %v", got, otherFailed)
	}
	if got, want := retainedSequences(store, "flooder", true), flooder[len(flooder)-limit:]; !slices.Equal(got, want) {
		t.Fatalf("flooder failures = %v, want newest %v", got, want)
	}
	if got, want := retainedSequences(store, "", true), unattributed[len(unattributed)-limit:]; !slices.Equal(got, want) {
		t.Fatalf("unattributed failures = %v, want newest %v", got, want)
	}
	if got, want := store.Count(), len(succeeded)+len(otherFailed)+2*limit; got != want {
		t.Fatalf("retained %d flows, want %d", got, want)
	}
}

func TestFailedFlowsEvictedByRingFreeOwnerAllowance(t *testing.T) {
	store := NewFlowStore(20)
	limit := store.failedLimit
	for range limit {
		addFailed(store, "flooder", http.MethodConnect)
	}
	for range store.cap {
		addSucceeded(store, "fetcher")
	}
	if got := retainedSequences(store, "flooder", true); len(got) != 0 {
		t.Fatalf("ring kept failures %v", got)
	}
	var fresh []int
	for range 2 * limit {
		fresh = append(fresh, addFailed(store, "flooder", http.MethodGet))
	}
	if got, want := retainedSequences(store, "flooder", true), fresh[limit:]; !slices.Equal(got, want) {
		t.Fatalf("flooder failures = %v, want newest %v", got, want)
	}
	if got := len(retainedSequences(store, "fetcher", false)); got != store.cap-limit {
		t.Fatalf("fetcher exchanges = %d, want %d", got, store.cap-limit)
	}
}

func TestIncrementalReadsSeeEverySuccessOnceDuringFailedFlood(t *testing.T) {
	store := NewFlowStore(50)
	var added, read []int
	seen := make(map[int]bool)
	cursor := 0
	for i := range 500 {
		addFailed(store, "flooder", http.MethodConnect)
		if i%3 == 0 {
			added = append(added, addSucceeded(store, "fetcher"))
		}
		if i%7 == 0 || i == 499 {
			for _, flow := range store.After(cursor) {
				sequence := flowSequence(flow.Id)
				if seen[sequence] {
					t.Fatalf("flow %d read twice", sequence)
				}
				seen[sequence] = true
				cursor = max(cursor, sequence)
				if !upstreamFailed(flow) {
					read = append(read, sequence)
				}
			}
		}
	}
	if !slices.Equal(read, added) {
		t.Fatalf("read %d successful flows, added %d", len(read), len(added))
	}
}

func leaseClient(t *testing.T, hub *Hub, callID string) *http.Client {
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
	}
}

func closedAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	return addr
}

func requestUnreachable(client *http.Client, target string, n int) {
	for range n {
		if resp, err := client.Get(target); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}
}

func failedMethods(store *FlowStore, call string) map[string]int {
	methods := make(map[string]int)
	for _, flow := range store.Query(Filter{}) {
		if flow.Operation.GetCallId() == call && upstreamFailed(flow) {
			methods[flow.Request.GetMethod()]++
		}
	}
	return methods
}

func waitFailed(t *testing.T, store *FlowStore, call, method string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for failedMethods(store, call)[method] != want {
		if time.Now().After(deadline) {
			t.Fatalf("%s failed %s flows = %d, want %d", call, method, failedMethods(store, call)[method], want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHubFailedConnectAndDialShareOwnerLimit(t *testing.T) {
	target := startTestTarget(64)
	defer target.Close()
	closed := closedAddr(t)
	store := NewFlowStore(100)
	limit := store.failedLimit
	resource := newHub(NewState(""), store, t.TempDir(), true, nil)
	resource.Hub.storage = cfg.TrafficOptions{BodyStorage: "disk"}
	if err := resource.Start(t.Context()); err != nil {
		t.Fatalf("start hub: %v", err)
	}
	t.Cleanup(func() { resource.Close(context.Background()) })
	scanner := leaseClient(t, resource.Hub, "scanner")
	fetcher := leaseClient(t, resource.Hub, "fetcher")

	for range 5 {
		resp, err := fetcher.Get(target.URL)
		if err != nil {
			t.Fatalf("fetch through hub: %v", err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	requestUnreachable(fetcher, "http://"+closed+"/", 1)
	requestUnreachable(fetcher, "https://"+closed+"/", 1)
	waitFailed(t, store, "fetcher", http.MethodGet, 1)

	requestUnreachable(scanner, "http://"+closed+"/", 2*limit)
	waitFailed(t, store, "scanner", http.MethodGet, limit)
	requestUnreachable(scanner, "https://"+closed+"/", 2*limit)
	waitFailed(t, store, "scanner", http.MethodConnect, limit)
	waitFailed(t, store, "scanner", http.MethodGet, 0)

	if got := len(retainedSequences(store, "fetcher", false)); got != 5 {
		t.Fatalf("fetcher exchanges = %d, want 5", got)
	}
	if got := failedMethods(store, "fetcher"); got[http.MethodGet] != 1 || got[http.MethodConnect] != 1 {
		t.Fatalf("fetcher failures = %v, want one GET and one CONNECT", got)
	}
}
