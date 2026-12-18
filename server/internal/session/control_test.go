package session

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"

	"remdesk/server/internal/state"
)

func TestCallRoundTrip(t *testing.T) {
	root := t.TempDir()
	t.Setenv("REMDSK_STATE_DIR", root)
	if err := os.MkdirAll(state.RuntimeDir(), 0700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", state.SocketPath("abc"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go Serve(ln, func(req Request) Response {
		if req.Command == "ready" {
			return Response{OK: true, HTTPPort: 6080}
		}
		return Response{OK: false, Error: "unknown command"}
	})
	resp, err := Call("abc", Request{Command: "ready"})
	if err != nil || !resp.OK || resp.HTTPPort != 6080 {
		t.Fatalf("Call = %+v, %v", resp, err)
	}
	bad, err := Call("abc", Request{Command: "nope"})
	if err != nil || bad.OK || bad.Error != "unknown command" {
		t.Fatalf("bad Call = %+v, %v", bad, err)
	}
}

func TestCallFailsWithoutSocket(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	if _, err := Call("missing", Request{Command: "status"}); err == nil {
		t.Fatal("Call unexpectedly succeeded")
	}
	var _ = errors.New
}

// Safety net F1: a panicking request handler must not take the control
// server (or the test binary) down. Run in a subprocess so the pre-fix
// behavior — an unrecovered panic killing the process — fails the test
// instead of crashing the whole suite.
func TestServeRecoversPanickingHandler(t *testing.T) {
	if os.Getenv("REMDESK_SERVE_PANIC_CHILD") == "1" {
		t.Setenv("REMDSK_STATE_DIR", t.TempDir())
		if err := os.MkdirAll(state.RuntimeDir(), 0700); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", state.SocketPath("panic"))
		if err != nil {
			t.Fatal(err)
		}
		go Serve(ln, func(req Request) Response {
			if req.Command == "boom" {
				panic("handler exploded")
			}
			return Response{OK: true}
		})
		if _, err := Call("panic", Request{Command: "boom"}); err == nil {
			t.Fatal("boom call unexpectedly succeeded")
		}
		resp, err := Call("panic", Request{Command: "ping"})
		if err != nil || !resp.OK {
			t.Fatalf("server did not survive the panic: %+v %v", resp, err)
		}
		fmt.Println("PANIC_CHILD_OK")
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestServeRecoversPanickingHandler$")
	cmd.Env = append(os.Environ(), "REMDESK_SERVE_PANIC_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PANIC_CHILD_OK") {
		t.Fatalf("Serve does not survive a panicking handler (child err=%v):\n%s", err, out)
	}
}
