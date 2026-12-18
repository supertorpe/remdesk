package session

import (
	"encoding/json"
	"fmt"
	"net"
	"time"

	"remdesk/server/internal/state"
)

type Request struct {
	Command string   `json:"command"`
	App     []string `json:"app,omitempty"`
}

type Response struct {
	OK       bool           `json:"ok"`
	Failed   bool           `json:"failed,omitempty"`
	HTTPPort int            `json:"http_port,omitempty"`
	Session  *state.Session `json:"session,omitempty"`
	Error    string         `json:"error,omitempty"`
}

func Call(id string, req Request) (*Response, error) {
	conn, err := net.DialTimeout("unix", state.SocketPath(id), 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("connect to session %s: %w", id, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, err
	}
	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return nil, fmt.Errorf("read response from session %s: %w", id, err)
	}
	return &resp, nil
}

func Serve(l net.Listener, handle func(Request) Response) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			var req Request
			if err := json.NewDecoder(c).Decode(&req); err != nil {
				return
			}
			// Contain a panicking handler so one bad request cannot take the
			// server (or the whole process) down. The connection is closed
			// without a response, so the caller observes a transport error.
			defer func() { _ = recover() }()
			_ = json.NewEncoder(c).Encode(handle(req))
		}(conn)
	}
}
