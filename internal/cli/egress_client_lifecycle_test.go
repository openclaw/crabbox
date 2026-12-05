package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

func TestEgressClientCancellationClosesIncompleteRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, proxy := net.Pipe()
	defer client.Close()
	defer proxy.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		newTestEgressClientBridge().handleProxyConn(ctx, proxy)
	}()
	// net.Pipe's write completes only after the handler consumes these bytes.
	if _, err := io.WriteString(client, "CONNECT example.com:443 HTTP/1.1\r\n"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("incomplete proxy headers kept the handler alive after cancellation")
	}
}

func TestEgressClientTransportLossClosesIncompleteRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	serverConn := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		serverConn <- ws
		_, _, _ = ws.Read(ctx)
	}))
	defer server.Close()
	ws, _, err := websocket.Dial(ctx, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := newTestEgressClientBridge()
	b.ws = ws
	defer b.close()
	reservation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := reservation.Addr().String()
	_ = reservation.Close()
	done := make(chan error, 1)
	go func() { done <- b.serveClient(ctx, address) }()
	var client net.Conn
	for {
		client, err = (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if err == nil {
			break
		}
		if err := sleepContext(ctx, 10*time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}
	defer client.Close()
	if _, err := io.WriteString(client, "CONNECT example.com:443 HTTP/1.1\r\n"); err != nil {
		t.Fatal(err)
	}
	if err := (<-serverConn).Close(websocket.StatusTryAgainLater, "retry later"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if runDisconnectReason(err, "host") == "" {
			t.Fatalf("expected recoverable transport loss, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("client bridge did not stop")
	}
	if ctx.Err() != nil {
		t.Fatal("transport loss must close sockets while the workload context stays live")
	}
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	_, err = client.Read(make([]byte, 1))
	var timeout net.Error
	if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		t.Fatalf("incomplete request survived bridge loss: %v", err)
	}
}
