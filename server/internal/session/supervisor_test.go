package session

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"remdesk/server/internal/proc"
	"remdesk/server/internal/runtime"
	"remdesk/server/internal/state"
)

func writeFake(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorWritesMetadataOnlyAfterListening(t *testing.T) {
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
	defer func() { xSocketDir, waitReady, startProc, serveHTTP = oldX, oldWait, oldStart, oldServe }()
	xSocketDir = xsock
	waitReady = func(*state.Session, time.Duration) error { return nil }
	started := map[string][]string{}
	startProc = func(name string, argv, env []string, dir string, log io.Writer) (*proc.Managed, error) {
		started[name] = env
		return proc.Start(name, argv, env, dir, log)
	}
	serveHTTP = func(string, http.Handler) (func() error, error) {
		return func() error { return nil }, nil
	}

	s := &state.Session{ID: "sup1", Display: 101, VNCPort: 15900, HTTPPort: 16080,
		Workdir: root, Resolution: "800x600", InitialApp: []string{filepath.Join(bin, "xterm")},
		SupervisorPID: os.Getpid()}
	paths := runtime.Paths{Xvnc: filepath.Join(bin, "Xvnc"), JWM: filepath.Join(bin, "jwm"),
		BinPath: bin, XKBDir: filepath.Join(bin, "xkb")}
	go func() { _ = runSupervisor(s, paths, io.Discard) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := Call(s.ID, Request{Command: "ready"})
		if err == nil && resp.OK && resp.HTTPPort == 16080 {
			break
		}
		time.Sleep(20 * time.Millisecond)
		continue
	}
	loaded, err := state.Load(s.ID)
	if err != nil {
		t.Fatalf("metadata not written: %v", err)
	}
	if len(loaded.Children) != 3 {
		t.Fatalf("recorded children = %d, want Xvnc + JWM + app: %+v", len(loaded.Children), loaded.Children)
	}
	xenv := started["Xvnc"]
	if len(xenv) == 0 || !strings.HasPrefix(envValue(xenv, "PATH"), "PATH="+bin) {
		t.Fatalf("Xvnc PATH does not start with runtime bin: %v", xenv)
	}
	if got := envValue(xenv, "DISPLAY"); got != "DISPLAY=:101" {
		t.Fatalf("Xvnc DISPLAY = %q, want DISPLAY=:101 (env=%v)", got, xenv)
	}
	jenv := started["JWM"]
	if got := envValue(jenv, "DISPLAY"); got != "DISPLAY=:101" {
		t.Fatalf("JWM DISPLAY = %q, want DISPLAY=:101", got)
	}
	appEnv := started["app"]
	if got := envValue(appEnv, "DISPLAY"); got != "DISPLAY=:101" {
		t.Fatalf("app DISPLAY = %q, want DISPLAY=:101", got)
	}
	resp, err := Call(s.ID, Request{Command: "persist"})
	if err != nil || !resp.OK {
		t.Fatalf("persist: %+v %v", resp, err)
	}
	loaded, _ = state.Load(s.ID)
	if !loaded.Persist {
		t.Fatal("persist command did not set persist:true")
	}
	if _, err := Call(s.ID, Request{Command: "stop"}); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func xenvIndex(env []string, key string) int {
	for i, e := range env {
		if strings.HasPrefix(e, key+"=") {
			return i
		}
	}
	return -1
}

func envValue(env []string, key string) string {
	i := xenvIndex(env, key)
	if i < 0 {
		return ""
	}
	return env[i]
}

// fakeSups bundles a running in-process supervisor with fake child binaries.
type fakeSups struct {
	s        *state.Session
	bin      string
	handlers chan http.Handler // the HTTP handler handed to the serveHTTP seam
	finished chan struct{}     // closed when runSupervisor returns
	mu       sync.Mutex
	err      error
}

// startFakeSupervisor boots runSupervisor in-process with fake Xvnc/jwm/xterm
// scripts and stubbed seams, waits until the session is recorded as running,
// and stops it at cleanup. xvncBody is the body of the fake Xvnc script.
func startFakeSupervisor(t *testing.T, xvncBody string) *fakeSups {
	t.Helper()
	root := t.TempDir()
	t.Setenv("REMDSK_STATE_DIR", root)
	bin := t.TempDir()
	writeFake(t, filepath.Join(bin, "Xvnc"), xvncBody)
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
	startProc = func(name string, argv, env []string, dir string, log io.Writer) (*proc.Managed, error) {
		return proc.Start(name, argv, env, dir, log)
	}

	f := &fakeSups{
		bin:      bin,
		handlers: make(chan http.Handler, 1),
		finished: make(chan struct{}),
	}
	serveHTTP = func(_ string, h http.Handler) (func() error, error) {
		select {
		case f.handlers <- h:
		default:
		}
		return func() error { return nil }, nil
	}

	s := &state.Session{ID: "fakesup", Display: 101, VNCPort: 15900, HTTPPort: 16080,
		Workdir: root, Resolution: "800x600", InitialApp: []string{filepath.Join(bin, "xterm")},
		SupervisorPID: os.Getpid()}
	f.s = s
	paths := runtime.Paths{Xvnc: filepath.Join(bin, "Xvnc"), JWM: filepath.Join(bin, "jwm"),
		BinPath: bin, XKBDir: filepath.Join(bin, "xkb")}
	go func() {
		err := runSupervisor(s, paths, io.Discard)
		f.mu.Lock()
		f.err = err
		f.mu.Unlock()
		close(f.finished)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := Call(s.ID, Request{Command: "ready"})
		if err == nil && resp.OK {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	t.Cleanup(func() {
		_, _ = Call(s.ID, Request{Command: "stop"})
		select {
		case <-f.finished:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not exit after stop")
		}
	})
	return f
}

func (f *fakeSups) supervisorErr() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// Safety net F1: a second stop must not panic the supervisor (close of an
// already-closed channel) — it has to answer like the first one.
func TestStopIsIdempotent(t *testing.T) {
	r := &supervisor{stopReq: make(chan struct{})}
	callStop := func() (resp Response, panicked bool) {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		return r.handle(Request{Command: "stop"}), false
	}
	resp1, panicked1 := callStop()
	if panicked1 || !resp1.OK {
		t.Fatalf("first stop: panicked=%v resp=%+v", panicked1, resp1)
	}
	resp2, panicked2 := callStop()
	if panicked2 {
		t.Fatal("second stop panicked: close of an already-closed channel")
	}
	if !resp2.OK {
		t.Fatalf("second stop = %+v, want OK", resp2)
	}
}

// Safety net F6: monitor must not let SIGHUP tear the supervisor down. The
// setsid-denied fallback shares the SSH process group, and runSupervisor's
// signal.Ignore(SIGHUP) is the documented survival mechanism; a signal.Notify
// for SIGHUP would silently cancel it.
func TestMonitorIgnoresSIGHUP(t *testing.T) {
	signal.Ignore(syscall.SIGHUP) // runSupervisor's contract, set here directly
	r := &supervisor{stopReq: make(chan struct{})}
	returned := make(chan error, 1)
	go func() { returned <- r.monitor() }()
	time.Sleep(100 * time.Millisecond) // let monitor reach its select
	_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
	time.Sleep(200 * time.Millisecond)
	select {
	case <-returned:
		t.Fatal("monitor reacted to SIGHUP: the supervisor would tear down on SSH disconnect")
	default:
	}
	close(r.stopReq)
	if err := <-returned; err != nil {
		t.Fatalf("monitor returned %v after stop", err)
	}
}

// Safety net F17/F22: the exec handler must spawn the command, record its
// verified identity in the session metadata, and reject empty commands.
func TestExecHandlerSpawnsAndRecordsChild(t *testing.T) {
	f := startFakeSupervisor(t, "echo xvnc; sleep 30")
	marker := filepath.Join(f.bin, "marker")
	fakeApp := filepath.Join(f.bin, "fakeapp")
	writeFake(t, fakeApp, fmt.Sprintf("touch '%s'; sleep 30", marker))

	resp, err := Call(f.s.ID, Request{Command: "exec", App: []string{fakeApp}})
	if err != nil || !resp.OK {
		t.Fatalf("exec = %+v, err = %v; want OK", resp, err)
	}
	loaded, err := state.Load(f.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Children) != 4 {
		t.Fatalf("children = %d, want 4 (Xvnc, JWM, xterm, exec'd app): %+v", len(loaded.Children), loaded.Children)
	}
	last := loaded.Children[len(loaded.Children)-1]
	if last.PID <= 0 || last.Start == "" {
		t.Fatalf("exec'd child identity not recorded: %+v", last)
	}
	if !proc.Alive(last.PID, last.Start) {
		t.Fatal("exec'd child is not alive after a successful exec")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("exec'd command never ran (marker missing): %v", err)
	}

	bad, err := Call(f.s.ID, Request{Command: "exec", App: []string{""}})
	if err != nil || bad.OK || bad.Error != "empty application command" {
		t.Fatalf("empty exec = %+v, err = %v", bad, err)
	}
}

// Safety net F17: a fatal child death must unwind runSupervisor with an error
// and leave no metadata behind (teardown runs).
func TestMonitorChildDeathTearsDown(t *testing.T) {
	f := startFakeSupervisor(t, "sleep 0.5; exit 0")
	select {
	case <-f.finished:
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not react to Xvnc death")
	}
	if err := f.supervisorErr(); err == nil {
		t.Fatal("runSupervisor returned nil after a fatal child death")
	}
	if _, err := state.Load(f.s.ID); !os.IsNotExist(err) {
		t.Fatalf("metadata still present after teardown: %v", err)
	}
}

// Safety net F5: the supervisor must register its own /websockify route
// without depending on external wiring happening first (the AttachWS seam is
// nil in package tests; a dropped wiring silently kills the WS bridge).
func TestWebsockifyRouteRegisteredWithoutWiring(t *testing.T) {
	f := startFakeSupervisor(t, "echo xvnc; sleep 30")
	var h http.Handler
	select {
	case h = <-f.handlers:
	case <-time.After(2 * time.Second):
		t.Fatal("serveHTTP seam was never called")
	}
	if h == nil {
		t.Fatal("serveHTTP received a nil handler")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/websockify", nil))
	if rec.Code == http.StatusNotFound {
		t.Fatal("/websockify is not registered on the supervisor's mux without external wiring")
	}
}

// Safety net F22: the exec'd application must be tracked for teardown, not
// merely recorded in the session metadata. If the exec handler stops appending
// the child to the supervisor's in-memory child list, stopping the session
// would orphan the exec'd app.
func TestExecChildStoppedOnSessionStop(t *testing.T) {
	f := startFakeSupervisor(t, "echo xvnc; sleep 30")
	fakeApp := filepath.Join(f.bin, "fakeapp")
	writeFake(t, fakeApp, "sleep 30")
	resp, err := Call(f.s.ID, Request{Command: "exec", App: []string{fakeApp}})
	if err != nil || !resp.OK {
		t.Fatalf("exec = %+v, err = %v; want OK", resp, err)
	}
	loaded, err := state.Load(f.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Children) != 4 {
		t.Fatalf("children = %d, want 4 (Xvnc, JWM, xterm, exec'd app): %+v", len(loaded.Children), loaded.Children)
	}
	execChild := loaded.Children[len(loaded.Children)-1]
	if execChild.PID <= 0 || execChild.Start == "" {
		t.Fatalf("exec'd child identity not recorded: %+v", execChild)
	}
	if _, err := Call(f.s.ID, Request{Command: "stop"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.finished:
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not exit after stop")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !proc.Alive(execChild.PID, execChild.Start) {
			return // exec'd app was stopped by teardown
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("exec'd app (pid %d) still alive 3s after session stop — not tracked for teardown", execChild.PID)
}

// Safety net F11: Supervise decodes its config from the environment. A
// malformed config must be rejected with a decode error before any filesystem
// or process side effects. (F11 removes the jsonUnmarshal seam; this pins that
// the decode behavior is unchanged.)
func TestSuperviseRejectsMalformedConfig(t *testing.T) {
	t.Setenv(superviseConfigEnv, "{not valid json")
	err := Supervise("anysession")
	if err == nil || !strings.Contains(err.Error(), "decode supervisor config") {
		t.Fatalf("Supervise with malformed config = %v; want a decode error", err)
	}
}

// Safety net F14: the monitor's child-death error must preserve the cause
// chain (%w), not flatten it with %v, so errors.As can still reach the
// child's *exec.ExitError. RED before the fix: monitor rewraps with %v.
func TestMonitorDeathErrorWrapsCause(t *testing.T) {
	f := startFakeSupervisor(t, "sleep 0.3; exit 3")
	select {
	case <-f.finished:
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not react to Xvnc death")
	}
	err := f.supervisorErr()
	if err == nil {
		t.Fatal("runSupervisor returned nil after a fatal child death")
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("death error does not wrap the child's exit cause (%v); the chain was flattened", err)
	}
}

// The JWM menu entry must render the same terminal the session boots with:
// the embedded st as its bare name (JWM resolves it through the runtime
// BinPath on its PATH) with its font argument shell-quoted, explicit apps
// quoted the same way (JWM runs menu commands through sh -c), the maximize
// group only for the embedded st, and a user ~/.jwmrc still wins over the
// generated config.
func TestWMConfigRendersInitialApp(t *testing.T) {
	root := t.TempDir()
	t.Setenv("REMDSK_STATE_DIR", root)
	// Production precondition: runSupervisor saves the session metadata
	// (state.Save → ensureDirs) before boot renders the WM config, so the
	// state dirs already exist when ensureWMConfig runs.
	if err := os.MkdirAll(filepath.Join(root, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	stPath := filepath.Join(root, "cache", "runtime", "digest", "bin", "st")

	t.Run("embedded st renders bare name with quoted font and maximize group", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir()) // no user .jwmrc: force the generated config
		s := &state.Session{ID: "wm-st", InitialApp: []string{stPath, "-f",
			"Liberation Mono:pixelsize=16:antialias=true:autohint=true"}}
		path, err := ensureWMConfig(s, runtime.Paths{St: stPath})
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// The bare name resolves through JWM's PATH (runtime BinPath); the
		// font argument contains a space, so JWM's sh -c must receive it
		// quoted as a single argument.
		want := `<Program label="Terminal">st -f 'Liberation Mono:pixelsize=16:antialias=true:autohint=true'</Program>`
		if !strings.Contains(string(body), want) {
			t.Fatalf("JWM config does not render the quoted st font %q:\n%s", want, body)
		}
		// The boot window and menu-launched windows start maximized: JWM
		// matches Group <Name> against the WM_CLASS instance name, which st
		// sets to its termname.
		for _, want := range []string{
			"<Group>",
			"<Name>st-256color</Name>",
			"<Option>maximized</Option>",
		} {
			if !strings.Contains(string(body), want) {
				t.Fatalf("JWM config does not render the maximize group %q:\n%s", want, body)
			}
		}
	})

	t.Run("explicit app renders verbatim argv", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		s := &state.Session{ID: "wm-app", InitialApp: []string{"alacritty", "--flag"}}
		path, err := ensureWMConfig(s, runtime.Paths{St: stPath})
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := `<Program label="Terminal">alacritty --flag</Program>`
		if !strings.Contains(string(body), want) {
			t.Fatalf("JWM config does not render the explicit argv %q:\n%s", want, body)
		}
		if strings.Contains(string(body), "maximized") {
			t.Fatalf("explicit app must not get the st maximize group:\n%s", body)
		}
	})

	t.Run("explicit app args with spaces are shell-quoted", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		s := &state.Session{ID: "wm-quote", InitialApp: []string{"myterm", "--title", "hello world"}}
		path, err := ensureWMConfig(s, runtime.Paths{St: stPath})
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// JWM runs menu commands through sh -c: an unquoted space would
		// split the argument into two words.
		want := `<Program label="Terminal">myterm --title 'hello world'</Program>`
		if !strings.Contains(string(body), want) {
			t.Fatalf("JWM config does not shell-quote the argv %q:\n%s", want, body)
		}
	})

	t.Run("user jwmrc wins", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		userConf := filepath.Join(home, ".jwmrc")
		if err := os.WriteFile(userConf, []byte("<JWM/>\n"), 0600); err != nil {
			t.Fatal(err)
		}
		path, err := ensureWMConfig(&state.Session{ID: "wm-user"}, runtime.Paths{St: stPath})
		if err != nil {
			t.Fatal(err)
		}
		if path != userConf {
			t.Fatalf("ensureWMConfig = %q, want user config %q", path, userConf)
		}
	})

	// #6: minute one is self-explanatory — a calm solid background, an
	// always-visible bottom tray whose "Menu" button pops the root menu,
	// and the root menu also on right-click (onroot="13"). Structure only;
	// styling values are tunable. JWM 2.4.6 parses <Background> only under
	// <Desktops> (parse.c's top-level switch has no TOK_BACKGROUND case —
	// a root-level tag is an invalid tag that is warned about and dropped),
	// and the task-bar width cap lives on <TaskList>, not on the style tags.
	t.Run("desktop chrome renders background tray and right-click root menu", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		s := &state.Session{ID: "wm-chrome", InitialApp: []string{stPath, "-f", "fixed"}}
		path, err := ensureWMConfig(s, runtime.Paths{St: stPath})
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			`<Desktops>`,
			`<Background type="solid">`,
			`onroot="13"`,
			`<Tray`,
			`autohide="off"`,
			`<TrayButton label="Menu">root:1</TrayButton>`,
			`<TaskList maxwidth="200"/>`,
		} {
			if !strings.Contains(string(body), want) {
				t.Fatalf("JWM config does not render desktop chrome %q:\n%s", want, body)
			}
		}
		// The solid background must carry a hex color, inside the Desktops
		// wrapper JWM 2.4.6 actually parses.
		if !regexp.MustCompile(`<Desktops>\s*<Background type="solid">#[0-9a-fA-F]{6}</Background>\s*</Desktops>`).MatchString(string(body)) {
			t.Fatalf("JWM background is not a solid hex color inside <Desktops>:\n%s", body)
		}
		// Tags/attributes JWM 2.4.6 never reads must not be emitted.
		for _, unwanted := range []string{`<TrayStyle`, `<TaskListStyle`, `parent=`, `justify=`} {
			if strings.Contains(string(body), unwanted) {
				t.Fatalf("JWM config carries inert tag/attribute %q:\n%s", unwanted, body)
			}
		}
	})
}

// Safety net F10: the supervisor IPC channel carries the whole session JSON
// between the server and its detached child; it must not be named like a
// user config file. RED before the fix: the value is
// "REMDSK_SUPERVISE_CONFIG".
func TestSuperviseEnvNameNotConfigStyle(t *testing.T) {
	if strings.Contains(superviseConfigEnv, "CONFIG") {
		t.Fatalf("superviseConfigEnv = %q; the session-JSON IPC channel must not be named like a config file", superviseConfigEnv)
	}
}

// Safety net F16: session's X11 socket seam must default from the single
// source in state, so the path literal exists in exactly one package.
// RED before the fix: state.X11SocketDir does not exist (compile error).
func TestXSocketDirDefaultsFromState(t *testing.T) {
	if xSocketDir != state.X11SocketDir {
		t.Fatalf("xSocketDir = %q, want the state.X11SocketDir value %q", xSocketDir, state.X11SocketDir)
	}
}

// Xvnc has no GPU/DRI3 path: Mesa EGL only probes DRI3, warns, and falls
// back to software rendering. The session env must force the software
// rasterizer so every GUI app skips the probe and its libEGL warnings; a
// stray inherited LIBGL_ALWAYS_SOFTWARE must be replaced, not duplicated.
// RED before the fix: baseEnv emits no LIBGL_ALWAYS_SOFTWARE entry.
func TestBaseEnvForcesSoftwareGL(t *testing.T) {
	t.Setenv("LIBGL_ALWAYS_SOFTWARE", "0")
	env := baseEnv(runtime.Paths{BinPath: "/fake/bin"}, 101)
	count := 0
	for _, e := range env {
		if !strings.HasPrefix(e, "LIBGL_ALWAYS_SOFTWARE=") {
			continue
		}
		count++
		if e != "LIBGL_ALWAYS_SOFTWARE=1" {
			t.Fatalf("LIBGL_ALWAYS_SOFTWARE entry %q: an inherited value must not survive", e)
		}
	}
	if count != 1 {
		t.Fatalf("LIBGL_ALWAYS_SOFTWARE appears %d times, want exactly 1: %v", count, env)
	}
}
