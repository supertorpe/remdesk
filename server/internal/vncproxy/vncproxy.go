package vncproxy

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

func Handler(vncPort int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Accept with the library's default origin verification: a handshake
		// whose Origin header differs from the request Host is rejected, and
		// a handshake carrying no Origin header is not subject to the
		// comparison. The loopback bind does not restrict which origin a
		// browser page connects from.
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{"binary"},
		})
		if err != nil {
			log.Printf("websockify accept: %v (origin=%q host=%q proto=%q)", err, r.Header.Get("Origin"), r.Host, r.Header.Get("Sec-WebSocket-Protocol"))
			return
		}
		defer ws.Close(websocket.StatusNormalClosure, "")
		if got := ws.Subprotocol(); got != "binary" {
			// Some clients don't negotiate; the bridge only uses binary frames.
			log.Printf("websockify: client did not negotiate binary subprotocol (got %q, requested %q)", got, r.Header.Get("Sec-WebSocket-Protocol"))
		}
		tcp, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", vncPort), 3*time.Second)
		if err != nil {
			_ = ws.Close(websocket.StatusInternalError, "vnc unavailable")
			return
		}
		defer tcp.Close()

		ctx := r.Context()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for {
				typ, data, err := ws.Read(ctx)
				if err != nil {
					return
				}
				if typ != websocket.MessageBinary {
					continue
				}
				if _, err := tcp.Write(data); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			buf := make([]byte, 32*1024)
			for {
				n, err := tcp.Read(buf)
				if n > 0 {
					if werr := ws.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					if err != io.EOF {
						_ = ws.Close(websocket.StatusInternalError, "vnc read failed")
					}
					return
				}
			}
		}()
		wg.Wait()
	}
}
