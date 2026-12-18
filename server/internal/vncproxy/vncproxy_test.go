package vncproxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestBridgeCopiesBinaryFrames(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 16)
		n, err := c.Read(buf)
		if err != nil {
			return
		}
		_, _ = c.Write(buf[:n]) // echo RFB bytes back
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	srv := httptest.NewServer(Handler(port))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/websockify",
		&websocket.DialOptions{Subprotocols: []string{"binary"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
	if got := ws.Subprotocol(); got != "binary" {
		t.Fatalf("subprotocol = %q", got)
	}
	payload := []byte("RFB\x003.8")
	if err := ws.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatal(err)
	}
	typ, got, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if typ != websocket.MessageBinary || string(got) != string(payload) {
		t.Fatalf("bridge returned type=%d data=%q", typ, got)
	}
}

func TestBridgeClosesWhenVNCDialFails(t *testing.T) {
	// Bind a port, then close it so the dial is guaranteed to fail.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	srv := httptest.NewServer(Handler(port))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/websockify",
		&websocket.DialOptions{Subprotocols: []string{"binary"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
	_, _, err = ws.Read(ctx)
	if err == nil {
		t.Fatal("bridge kept the WebSocket open after VNC dial failure")
	}
	_ = io.Discard
}

// Handshake origin behavior of the WS bridge. The Origin check is the
// websocket library's default verification: a handshake whose Origin header
// differs from the request Host is rejected, and a handshake carrying no
// Origin header is not subject to the check.
// TestBridgeRejectsHandshakeWithMismatchedOrigin is RED before the fix: the
// handshake was accepted without an Origin comparison.

func TestBridgeRejectsHandshakeWithMismatchedOrigin(t *testing.T) {
	// The VNC port is irrelevant here: the origin comparison happens before
	// the bridge dials VNC. A closed port keeps the test hermetic.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	srv := httptest.NewServer(Handler(port))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, err = websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/websockify",
		&websocket.DialOptions{
			Subprotocols: []string{"binary"},
			HTTPHeader:   http.Header{"Origin": []string{"http://mismatch.example"}},
		})
	if err == nil {
		t.Fatalf("handshake with Origin http://mismatch.example was accepted; expected rejection against Host %s", srv.URL)
	}
}

func TestBridgeAcceptsHandshakeWithMatchingOrigin(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	srv := httptest.NewServer(Handler(port))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// The noVNC page is served by the same HTTP server, so its handshakes
	// carry an Origin equal to the request Host.
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/websockify",
		&websocket.DialOptions{
			Subprotocols: []string{"binary"},
			HTTPHeader:   http.Header{"Origin": []string{srv.URL}},
		})
	if err != nil {
		t.Fatalf("handshake with Origin %s matching Host %s was rejected: %v", srv.URL, srv.URL, err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
}

func TestBridgeAcceptsHandshakeWithoutOrigin(t *testing.T) {
	// Clients that do not send an Origin header (non-browser) are not
	// subject to the origin comparison.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	srv := httptest.NewServer(Handler(port))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/websockify",
		&websocket.DialOptions{Subprotocols: []string{"binary"}})
	if err != nil {
		t.Fatalf("handshake without an Origin header was rejected: %v", err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
}
