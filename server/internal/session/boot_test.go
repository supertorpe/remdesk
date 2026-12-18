package session

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"remdesk/server/internal/proc"
	"remdesk/server/internal/runtime"
	"remdesk/server/internal/state"
)

// newBootHarness swaps the supervisor's test seams for a boot that blocks on
// the Xvnc start until release() is called. It returns the session, a release
// func (safe to call multiple times), the runSupervisor finished channel, and
// an error getter.
func newBootHarness(t *testing.T, id string, xvncStart func(name string) error) (*state.Session, func(), <-chan struct{}, func() error) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("REMDSK_STATE_DIR", root)
	bin := t.TempDir()
	writeFake(t, filepath.Join(bin, "Xvnc"), "echo xvnc; sleep 30")
	writeFake(t, filepath.Join(bin, "jwm"), "echo jwm; sleep 30")
	writeFake(t, filepath.Join(bin, "xterm"), "echo app; sleep 30")
	xsock := filepath.Join(root, "X11-unix")
	if err := os.MkdirAll(xsock, 0700); err != nil {
		t.Fatal(err)
	}

	oldX, oldWait, oldStart, oldServe := xSocketDir, waitReady, startProc, serveHTTP
	t.Cleanup(func() { xSocketDir, waitReady, startProc, serveHTTP = oldX, oldWait, oldStart, oldServe })
	xSocketDir = xsock
	waitReady = func(*state.Session, time.Duration) error { return nil }

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	startProc = func(name string, argv, env []string, dir string, log io.Writer) (*proc.Managed, error) {
		if name == "Xvnc" {
			<-release
			if xvncStart != nil {
				return nil, xvncStart(name)
			}
		}
		return proc.Start(name, argv, env, dir, log)
	}
	serveHTTP = func(string, http.Handler) (func() error, error) {
		return func() error { return nil }, nil
	}

	s := &state.Session{ID: id, Display: 101, VNCPort: 15900, HTTPPort: 16080,
		Workdir: root, Resolution: "800x600", InitialApp: []string{filepath.Join(bin, "xterm")},
		SupervisorPID: os.Getpid()}
	paths := runtime.Paths{Xvnc: filepath.Join(bin, "Xvnc"), JWM: filepath.Join(bin, "jwm"),
		BinPath: bin, XKBDir: filepath.Join(bin, "xkb")}

	finished := make(chan struct{})
	var mu sync.Mutex
	var runErr error
	go func() {
		err := runSupervisor(s, paths, io.Discard)
		mu.Lock()
		runErr = err
		mu.Unlock()
		close(finished)
	}()

	t.Cleanup(func() {
		releaseFn() // never leave the boot goroutine blocked
		_, _ = Call(s.ID, Request{Command: "stop"})
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not exit after stop")
		}
	})
	return s, releaseFn, finished, func() error {
		mu.Lock()
		defer mu.Unlock()
		return runErr
	}
}

// Safety net F2: "ready" must not claim OK before the desktop exists. The
// control socket is served before Xvnc is launched, so ready can answer
// OK:true while boot is still in progress — the client then prints "session
// ready" against a desktop that does not exist. Desired contract: while a
// boot step is in flight, ready must not report OK; once boot completes, it
// must report OK with the allocated HTTP port.
func TestReadyNotOKWhileBooting(t *testing.T) {
	s, releaseFn, _, _ := newBootHarness(t, "bootgate", nil)

	// Wait until the control socket is reachable, then inspect the response.
	deadline := time.Now().Add(5 * time.Second)
	var first *Response
	for time.Now().Before(deadline) {
		resp, err := Call(s.ID, Request{Command: "ready"})
		if err == nil {
			first = resp
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if first == nil {
		t.Fatal("control socket never became reachable")
	}
	if first.OK {
		releaseFn()
		t.Fatal("ready reported OK while the Xvnc boot step was still in progress — the desktop does not exist yet")
	}

	// Let boot finish; ready must then report OK with the allocated port.
	releaseFn()
	finishDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(finishDeadline) {
		resp, err := Call(s.ID, Request{Command: "ready"})
		if err == nil && resp.OK {
			if resp.HTTPPort != 16080 {
				t.Fatalf("ready HTTP port = %d, want 16080", resp.HTTPPort)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("ready never reported OK after boot completed")
}

// Safety net F2/F3/F13 guard: when a boot step fails, runSupervisor must
// return the real cause (not swallow it into a generic failure) and teardown
// must leave no metadata behind. The batch-3 fixes build on this contract:
// boot failures must stay visible end to end.
func TestBootFailureReturnsRealErrorAndTearsDown(t *testing.T) {
	_, releaseFn, finished, supervisorErr := newBootHarness(t, "bootfail", func(string) error {
		return errors.New("boom-xvnc")
	})
	releaseFn() // let the boot step fail immediately
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("runSupervisor did not return after the Xvnc start failed")
	}
	err := supervisorErr()
	if err == nil {
		t.Fatal("runSupervisor returned nil after a failed boot step")
	}
	if !strings.Contains(err.Error(), "boom-xvnc") {
		t.Fatalf("runSupervisor error = %v; want it to carry the real cause 'boom-xvnc'", err)
	}
	if _, err := state.Load("bootfail"); !os.IsNotExist(err) {
		t.Fatalf("metadata still present after failed boot: %v", err)
	}
}

// Safety net F13 guard: an HTTP bind failure (e.g. the allocated port was
// grabbed between allocation and bind) must surface as the real error from
// runSupervisor, not be swallowed; a collision that only shows up as a
// generic client timeout is exactly the misleading failure this guards.
func TestHTTPBindFailureReturnsRealError(t *testing.T) {
	root := t.TempDir()
	t.Setenv("REMDSK_STATE_DIR", root)
	bin := t.TempDir()
	writeFake(t, filepath.Join(bin, "Xvnc"), "echo xvnc; sleep 30")
	xsock := filepath.Join(root, "X11-unix")
	if err := os.MkdirAll(xsock, 0700); err != nil {
		t.Fatal(err)
	}

	oldX, oldWait, oldStart, oldServe := xSocketDir, waitReady, startProc, serveHTTP
	t.Cleanup(func() { xSocketDir, waitReady, startProc, serveHTTP = oldX, oldWait, oldStart, oldServe })
	xSocketDir = xsock
	waitReady = func(*state.Session, time.Duration) error { return nil }
	startProc = proc.Start
	serveHTTP = func(string, http.Handler) (func() error, error) {
		return nil, errors.New("bind: address already in use")
	}

	s := &state.Session{ID: "bindfail", Display: 101, VNCPort: 15900, HTTPPort: 16080,
		Workdir: root, Resolution: "800x600", SupervisorPID: os.Getpid()}
	paths := runtime.Paths{Xvnc: filepath.Join(bin, "Xvnc"), JWM: filepath.Join(bin, "jwm"),
		BinPath: bin, XKBDir: filepath.Join(bin, "xkb")}

	finished := make(chan struct{})
	var mu sync.Mutex
	var runErr error
	go func() {
		err := runSupervisor(s, paths, io.Discard)
		mu.Lock()
		runErr = err
		mu.Unlock()
		close(finished)
	}()
	t.Cleanup(func() {
		_, _ = Call(s.ID, Request{Command: "stop"})
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not exit")
		}
	})

	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("runSupervisor did not return after the HTTP bind failed")
	}
	mu.Lock()
	err := runErr
	mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "bind: address already in use") {
		t.Fatalf("runSupervisor error = %v; want it to carry the real bind error", err)
	}
	if _, err := state.Load("bindfail"); !os.IsNotExist(err) {
		t.Fatalf("metadata still present after failed bind: %v", err)
	}
}
