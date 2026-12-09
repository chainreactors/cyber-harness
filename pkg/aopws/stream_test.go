package aopws

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/gorilla/websocket"
)

var testUpgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func dialTestWebSocket(t *testing.T, serverURL string) *websocket.Conn {
	t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial(strings.Replace(serverURL, "http", "ws", 1), nil)
	if response != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestStreamRoundTripsBothEncodings(t *testing.T) {
	for _, test := range []struct {
		name     string
		encoding Encoding
		frame    int
	}{
		{name: "binary", encoding: Binary, frame: websocket.BinaryMessage},
		{name: "protojson", encoding: ProtoJSON, frame: websocket.TextMessage},
	} {
		t.Run(test.name, func(t *testing.T) {
			frames := make(chan int, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := testUpgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				frame, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				frames <- frame
				_ = conn.WriteMessage(frame, data)
			}))
			defer server.Close()

			conn := dialTestWebSocket(t, server.URL)
			stream, err := New(t.Context(), conn, Options{Encoding: test.encoding, WriteTimeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			if err := stream.Send(&aop.Envelope{Id: "round-trip"}); err != nil {
				t.Fatal(err)
			}
			received, err := stream.Recv()
			if err != nil {
				t.Fatal(err)
			}
			if received.GetId() != "round-trip" {
				t.Fatalf("received id = %q", received.GetId())
			}
			if frame := <-frames; frame != test.frame {
				t.Fatalf("frame = %d, want %d", frame, test.frame)
			}
		})
	}
}

func TestStreamSerializesConcurrentWrites(t *testing.T) {
	const writes = 32
	serverResult := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			serverResult <- err
			return
		}
		defer conn.Close()
		for range writes {
			if _, _, err := conn.ReadMessage(); err != nil {
				serverResult <- err
				return
			}
		}
		serverResult <- nil
	}))
	defer server.Close()

	conn := dialTestWebSocket(t, server.URL)
	stream, err := New(context.Background(), conn, Options{WriteTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	var wg sync.WaitGroup
	errs := make(chan error, writes)
	for i := range writes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- stream.Send(&aop.Envelope{Id: fmt.Sprintf("write-%d", i)})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := <-serverResult; err != nil {
		t.Fatal(err)
	}
}

func TestStreamReportsConsistentDecodeErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte{0xff})
	}))
	defer server.Close()

	conn := dialTestWebSocket(t, server.URL)
	stream, err := New(t.Context(), conn, Options{Encoding: Binary})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := stream.Recv(); err == nil || !strings.Contains(err.Error(), "decode AOP envelope") {
		t.Fatalf("Recv() error = %v", err)
	}
}

func TestStreamReadDeadlineRenewsOnEveryMessage(t *testing.T) {
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := conn.WriteMessage(websocket.BinaryMessage, nil); err != nil {
					return
				}
			}
		}
	}))
	defer server.Close()
	defer close(stop)

	stream, err := New(t.Context(), dialTestWebSocket(t, server.URL), Options{PongTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	until := time.Now().Add(time.Second)
	for time.Now().Before(until) {
		if _, err := stream.Recv(); err != nil {
			t.Fatalf("a peer streaming messages without answering pings was declared dead: %v", err)
		}
	}
}

type slowLinkConn struct {
	net.Conn
}

func (c slowLinkConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	time.Sleep(10 * time.Millisecond)
	return n, err
}

func dialSlowLinkWebSocket(t *testing.T, serverURL string) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{
		WriteBufferSize: 4 << 10,
		NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := new(net.Dialer).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return slowLinkConn{Conn: conn}, nil
		},
	}
	conn, response, err := dialer.Dial(strings.Replace(serverURL, "http", "ws", 1), nil)
	if response != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

type largeMessageReceipt struct {
	pingedMidMessage bool
	err              error
}

func newLargeMessageServer(receipts chan<- largeMessageReceipt) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		pinged := false
		conn.SetPingHandler(func(string) error {
			pinged = true
			return nil
		})
		_, _, err = conn.ReadMessage()
		receipts <- largeMessageReceipt{pingedMidMessage: pinged, err: err}
	}))
}

func awaitLargeMessage(t *testing.T, receipts <-chan largeMessageReceipt) largeMessageReceipt {
	t.Helper()
	select {
	case receipt := <-receipts:
		if receipt.err != nil {
			t.Fatalf("the large message was not delivered: %v", receipt.err)
		}
		return receipt
	case <-time.After(30 * time.Second):
		t.Fatal("the large message was never delivered")
		return largeMessageReceipt{}
	}
}

const slowLinkMessageBytes = 256 << 10

func TestStreamWriteDeadlineRenewsWithProgress(t *testing.T) {
	receipts := make(chan largeMessageReceipt, 1)
	server := newLargeMessageServer(receipts)
	defer server.Close()

	stream, err := New(t.Context(), dialSlowLinkWebSocket(t, server.URL), Options{WriteTimeout: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := stream.Send(&aop.Envelope{Id: strings.Repeat("x", slowLinkMessageBytes)}); err != nil {
		t.Fatalf("a send that keeps making progress hit its write deadline: %v", err)
	}
	awaitLargeMessage(t, receipts)
}

func TestStreamPingIsNotQueuedBehindALargeSend(t *testing.T) {
	receipts := make(chan largeMessageReceipt, 1)
	server := newLargeMessageServer(receipts)
	defer server.Close()

	stream, err := New(t.Context(), dialSlowLinkWebSocket(t, server.URL), Options{WriteTimeout: 10 * time.Second, PingInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := stream.Send(&aop.Envelope{Id: strings.Repeat("x", slowLinkMessageBytes)}); err != nil {
		t.Fatal(err)
	}
	if !awaitLargeMessage(t, receipts).pingedMidMessage {
		t.Fatal("the ping waited for the large message to finish")
	}
}
