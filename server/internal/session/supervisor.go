package session

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"remdesk/server/internal/config"
	"remdesk/server/internal/proc"
	"remdesk/server/internal/runtime"
	"remdesk/server/internal/state"
	"remdesk/server/internal/vncproxy"
	"remdesk/server/internal/webui"
)

var (
	waitReady  = defaultWaitReady
	startProc  = proc.Start
	serveHTTP  = defaultServeHTTP
	xSocketDir = state.X11SocketDir
)

// superviseConfigEnv is the internal IPC channel between the server and its
// detached __supervise child: it carries the whole session JSON. It is not a
// user knob (the server sets and unsets it itself), so its name must not look
// like a config file (F10).
const superviseConfigEnv = "REMDSK_SUPERVISE_SESSION"

// bootReadyBudget bounds how long the supervisor waits for Xvnc to accept
// connections during boot. The client-side start wait (startWaitBudget in
// commands.go) must stay strictly longer than this, so a slow-but-alive boot
// always fails with the supervisor's real cause before the client gives up.
const bootReadyBudget = 15 * time.Second

func Supervise(id string) error {
	raw := os.Getenv(superviseConfigEnv)
	if raw == "" {
		return fmt.Errorf("missing %s", superviseConfigEnv)
	}
	_ = os.Unsetenv(superviseConfigEnv)
	var s state.Session
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return fmt.Errorf("decode supervisor config: %w", err)
	}
	s.SupervisorPID = os.Getpid()
	ident, err := proc.Identity(os.Getpid())
	if err != nil {
		return err
	}
	s.SupervisorStart = ident
	lf, err := os.OpenFile(state.LogPath(s.ID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer lf.Close()
	return runSupervisor(&s, mustRuntime(), lf)
}

func mustRuntime() runtime.Paths {
	p, err := runtime.Ensure()
	if err != nil {
		panic(err) // start validated runtime availability before re-exec
	}
	return p
}

func defaultWaitReady(s *state.Session, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(xSocketDir, fmt.Sprintf("X%d", s.Display))); err == nil {
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", s.VNCPort), 200*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("X display :%d / VNC port %d not ready after %s", s.Display, s.VNCPort, timeout)
}

func defaultServeHTTP(addr string, handler http.Handler) (func() error, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	return func() error { return srv.Close() }, nil
}

type supervisor struct {
	s        *state.Session
	paths    runtime.Paths
	log      io.Writer
	ln       net.Listener
	shutdown func() error
	children []*proc.Managed
	stopReq  chan struct{}
	stopOnce sync.Once
	once     sync.Once
	mu       sync.Mutex
	// booted is set once the full boot sequence (HTTP, Xvnc, JWM, initial
	// app) has succeeded; bootErr records why boot failed. Both are guarded
	// by mu and read by the ready handler so it reports real boot state, not
	// socket reachability.
	booted  bool
	bootErr error
	// bootAck receives a signal the first time the ready handler serves a
	// boot failure to a client, so the post-failure hold can release as soon
	// as the cause has been observed. Buffered (size 1); sends are
	// non-blocking.
	bootAck chan struct{}
}

func runSupervisor(s *state.Session, paths runtime.Paths, log io.Writer) error {
	// Detached mode may fall back to no-setsid in restricted environments;
	// ignore SIGHUP so SSH command teardown does not kill the supervisor.
	signal.Ignore(syscall.SIGHUP)
	if err := os.MkdirAll(filepath.Dir(state.SocketPath(s.ID)), 0700); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}
	ln, err := net.Listen("unix", state.SocketPath(s.ID))
	if err != nil {
		return fmt.Errorf("listen control socket: %w", err)
	}
	defer ln.Close()
	// Tighten the control socket's trust boundary (dir 0700, inode 0600) so a
	// pre-existing loose dir or the default world-connectable socket mode cannot
	// expose the unauthenticated exec/stop/persist socket to other local users.
	if err := state.HardenRuntime(state.SocketPath(s.ID)); err != nil {
		return fmt.Errorf("harden control socket: %w", err)
	}
	r := &supervisor{s: s, paths: paths, log: log, ln: ln, stopReq: make(chan struct{}),
		bootAck: make(chan struct{}, 1)}

	if err := state.Save(s); err != nil {
		return err
	}
	defer r.teardown()

	// Serve the control socket before any boot step: start/status must be
	// able to observe boot progress, and a boot failure must be reportable
	// over the socket instead of only surfacing as a client-side timeout.
	go Serve(ln, r.handle)

	if err := r.boot(); err != nil {
		r.markBootFailed(err)
		r.holdForFailureReport()
		return err
	}
	return r.monitor()
}

// boot brings the session up: HTTP server, Xvnc, JWM, and the initial app.
// On success the session is marked booted so the ready handler can report a
// real desktop; on failure the caller records the cause via markBootFailed.
func (r *supervisor) boot() error {
	s := r.s
	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	// Register every route before starting the server: adding to a ServeMux
	// after Serve has begun is racy. The /websockify route is registered
	// directly on the concrete mux — no external wiring seam, so a dropped
	// hook cannot silently leave the WS bridge unregistered.
	mux.Handle("/websockify", vncproxy.Handler(s.VNCPort))
	shutdownHTTP, err := serveHTTP(fmt.Sprintf("127.0.0.1:%d", s.HTTPPort), mux)
	if err != nil {
		return fmt.Errorf("start HTTP server: %w", err)
	}
	r.mu.Lock()
	r.shutdown = shutdownHTTP
	r.mu.Unlock()

	env := baseEnv(r.paths, s.Display)
	xvncArgs := []string{r.paths.Xvnc, fmt.Sprintf(":%d", s.Display), "-geometry", s.Resolution,
		"-depth", "24", "-localhost", "-rfbport", fmt.Sprintf("%d", s.VNCPort),
		"-SecurityTypes", "None", "-xkbdir", r.paths.XKBDir, "-AlwaysShared", "-AcceptSetDesktopSize"}
	xvnc, err := startProc("Xvnc", xvncArgs, env, s.Workdir, r.log)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.children = append(r.children, xvnc)
	r.mu.Unlock()
	if err := r.recordChild(xvnc); err != nil {
		return err
	}
	if err := waitReady(s, bootReadyBudget); err != nil {
		return err
	}

	wmConfig, err := ensureWMConfig(s, r.paths)
	if err != nil {
		return err
	}
	jwm, err := startProc("JWM", []string{r.paths.JWM, "-f", wmConfig}, env, s.Workdir, r.log)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.children = append(r.children, jwm)
	r.mu.Unlock()
	if err := r.recordChild(jwm); err != nil {
		return err
	}

	if len(s.InitialApp) > 0 {
		app, err := startProc("app", s.InitialApp, env, s.Workdir, r.log)
		if err != nil {
			return err
		}
		r.mu.Lock()
		r.children = append(r.children, app)
		r.mu.Unlock()
		if err := r.recordChild(app); err != nil {
			return err
		}
	}

	r.mu.Lock()
	r.booted = true
	r.mu.Unlock()
	return nil
}

// markBootFailed records a boot failure so the ready handler can report the
// real cause to the client instead of a generic timeout.
func (r *supervisor) markBootFailed(err error) {
	r.mu.Lock()
	r.bootErr = err
	r.mu.Unlock()
}

// bootFailureHold is how long a failed supervisor keeps serving the control
// socket after a boot failure, waiting for the client to observe it. The
// client polls ready every 100ms; the hold guarantees its next poll lands
// inside the serving window even when boot fails in a fraction of a second.
// It only delays cleanup when no client ever comes — an explicit stop also
// releases the hold — so the cost of a generous value is just a late exit
// for supervisors nobody is watching.
const bootFailureHold = 3 * time.Second

// holdForFailureReport keeps the control socket open after a boot failure so
// the client's ready poll can deliver the real cause. Without it, teardown
// (children stopped, metadata removed, socket closed) can finish between two
// client polls: the client then finds no socket and no metadata to fail fast
// on, and a reportable boot failure surfaces as a generic budget timeout —
// exactly how a missing xterm on a real host went unreported. Returns as soon
// as the client has seen the failure (ready served Failed), asks to stop, or
// the hold expires; the deferred teardown then removes the session.
func (r *supervisor) holdForFailureReport() {
	timer := time.NewTimer(bootFailureHold)
	defer timer.Stop()
	select {
	case <-r.bootAck:
	case <-r.stopReq:
	case <-timer.C:
	}
}

// recordChild persists a verified child identity so stale pruning can kill it
// even if the supervisor itself dies without running teardown.
func (r *supervisor) recordChild(m *proc.Managed) error {
	ident, err := proc.Identity(m.PID())
	if err != nil {
		return fmt.Errorf("record child %s: %w", m.Name, err)
	}
	r.mu.Lock()
	r.s.Children = append(r.s.Children, state.Child{PID: m.PID(), Start: ident})
	err = state.Save(r.s)
	r.mu.Unlock()
	return err
}

func baseEnv(paths runtime.Paths, display int) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+3)
	pathKey := "PATH=" + paths.BinPath
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			pathKey = "PATH=" + paths.BinPath + string(os.PathListSeparator) + strings.TrimPrefix(e, "PATH=")
			continue
		}
		if strings.HasPrefix(e, "DISPLAY=") {
			continue
		}
		if strings.HasPrefix(e, "LIBGL_ALWAYS_SOFTWARE=") {
			continue // replaced below: the session env always forces software GL
		}
		out = append(out, e)
	}
	out = append(out, pathKey)
	out = append(out, fmt.Sprintf("DISPLAY=:%d", display))
	// Xvnc has no GPU/DRI3 path: Mesa EGL only probes DRI3, warns, and falls
	// back to software rendering. Forcing the software rasterizer keeps that
	// probe — and the libEGL warnings it prints — out of every GUI app.
	out = append(out, "LIBGL_ALWAYS_SOFTWARE=1")
	return out
}

// shellSpecials are the characters that force single-quoting in a POSIX
// shell command line: whitespace, the quoting characters, and the
// metacharacters sh gives special meaning to.
const shellSpecials = " \t\n\"'\\$&|;<>()[]{}*?#~!^`>"

// shellQuote renders argv as one /bin/sh command line: each argument is
// single-quoted unless it contains only unreserved characters. JWM runs menu
// commands through sh -c, so this is what keeps arguments with spaces (the
// st font pattern) intact.
func shellQuote(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		switch {
		case a == "":
			parts[i] = "''"
		case !strings.ContainsAny(a, shellSpecials):
			parts[i] = a
		default:
			parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(parts, " ")
}

// wmBackground is the calm dark-slate desktop color (#6): the JWM build
// disables every image loader and Xvnc's -background accepts only "none",
// so JWM's own solid <Background> is the only in-bundle wallpaper path.
const wmBackground = "#232830"

func ensureWMConfig(s *state.Session, paths runtime.Paths) (string, error) {
	userConf := filepath.Join(os.Getenv("HOME"), ".jwmrc")
	if _, err := os.Stat(userConf); err == nil {
		return userConf, nil
	}
	// The menu entry renders the same terminal the session boots with (F12).
	// JWM runs menu commands through /bin/sh -c (command.c RunCommand), so
	// arguments are shell-quoted. The embedded st renders as its bare name —
	// JWM resolves it through its own PATH, which includes the runtime
	// BinPath — and its -f font argument carries a space. Explicit apps
	// render their full argv, quoted the same way.
	//
	// The config also carries the #6 desktop chrome: a solid background,
	// an always-visible bottom tray (a "Menu" button popping this root
	// menu, plus a task list), and the root menu on right-click too
	// (onroot="13"). PlaceMaximizedClient subtracts tray bounds, so the
	// maximized terminal yields the tray strip. JWM 2.4.6 parses
	// <Background> only inside <Desktops> (parse.c's top-level switch has
	// no TOK_BACKGROUND case — a root-level tag is warned about and
	// dropped) and reads the task-bar width cap from <TaskList maxwidth>;
	// <TrayStyle>/<TaskListStyle> do not exist in this JWM.
	term := shellQuote(s.InitialApp)
	maximize := ""
	if len(s.InitialApp) > 0 && s.InitialApp[0] == paths.St {
		term = shellQuote(append([]string{"st"}, s.InitialApp[1:]...))
		// JWM matches Group <Name> against the WM_CLASS instance name, which
		// st sets to its termname, so the boot window and any window opened
		// from the menu start maximized instead of at st's default grid.
		maximize = `  <Group>
    <Name>st-256color</Name>
    <Option>maximized</Option>
  </Group>
`
	}
	body := fmt.Sprintf(`<JWM>
  <Desktops>
    <Background type="solid">%s</Background>
  </Desktops>
  <RootMenu onroot="13" height="24">
    <Program label="Terminal">%s</Program>
    <Restart label="Restart JWM"/>
    <Exit label="Exit JWM" confirm="false"/>
  </RootMenu>
%s  <Tray x="0" y="-1" autohide="off" height="24">
    <TrayButton label="Menu">root:1</TrayButton>
    <TaskList maxwidth="200"/>
  </Tray>
</JWM>
`, wmBackground, term, maximize)
	path := state.ConfigPath(s.ID)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		return "", err
	}
	return path, nil
}

func (r *supervisor) handle(req Request) Response {
	switch req.Command {
	case "ready":
		// Report real boot state: OK only once the full boot sequence has
		// succeeded. A boot failure is reported with its cause so the client
		// can fail fast instead of waiting out its deadline.
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.bootErr != nil {
			// Release the post-failure hold: the client has now seen the cause.
			select {
			case r.bootAck <- struct{}{}:
			default:
			}
			return Response{Failed: true, Error: fmt.Sprintf("session boot failed: %v", r.bootErr)}
		}
		if !r.booted {
			return Response{Error: "session is still starting"}
		}
		return Response{OK: true, HTTPPort: r.s.HTTPPort}
	case "status":
		r.mu.Lock()
		defer r.mu.Unlock()
		cp := *r.s
		return Response{OK: true, Session: &cp}
	case "persist":
		r.mu.Lock()
		r.s.Persist = true
		err := state.Save(r.s)
		r.mu.Unlock()
		if err != nil {
			return Response{Error: err.Error()}
		}
		return Response{OK: true}
	case "exec":
		if err := config.RequireApp(req.App); err != nil {
			return Response{Error: err.Error()}
		}
		app, err := startProc("app", req.App, baseEnv(r.paths, r.s.Display), r.s.Workdir, r.log)
		if err != nil {
			return Response{Error: err.Error()}
		}
		// Same two-step as the Xvnc/JWM/app starts: track the child for
		// teardown, then persist its identity via the shared recordChild so
		// the %w error chain and save semantics are single-sourced.
		r.mu.Lock()
		r.children = append(r.children, app)
		r.mu.Unlock()
		if err := r.recordChild(app); err != nil {
			return Response{Error: err.Error()}
		}
		return Response{OK: true}
	case "stop":
		r.stopOnce.Do(func() { close(r.stopReq) })
		return Response{OK: true}
	default:
		return Response{Error: fmt.Sprintf("unknown command %q", req.Command)}
	}
}

func (r *supervisor) monitor() error {
	// Only SIGTERM/SIGINT are intentional stop signals. SIGHUP must NOT be
	// registered here: runSupervisor installs signal.Ignore(SIGHUP) so the
	// supervisor survives the SSH session teardown in the setsid-denied
	// fallback (where it shares the SSH process group). A signal.Notify for
	// SIGHUP would silently cancel that Ignore and tear the session down on
	// disconnect.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sig)
	deaths := make(chan error, len(r.children)+1)
	r.mu.Lock()
	for _, c := range r.children[:min(2, len(r.children))] { // Xvnc and JWM are fatal
		child := c
		go func() { deaths <- fmt.Errorf("%s: %w", child.Name, child.Wait()) }()
	}
	r.mu.Unlock()
	select {
	case <-r.stopReq:
	case <-sig:
	case err := <-deaths:
		// %w, not %v: the cause chain (child name + *exec.ExitError) must
		// stay reachable with errors.As/errors.Is (F14).
		return fmt.Errorf("session process exited: %w", err)
	}
	return nil
}

func (r *supervisor) teardown() {
	r.once.Do(func() {
		r.mu.Lock()
		children := append([]*proc.Managed(nil), r.children...)
		r.mu.Unlock()
		for i := len(children) - 1; i >= 0; i-- {
			_ = children[i].Stop(2 * time.Second)
		}
		if r.shutdown != nil {
			_ = r.shutdown()
		}
		_ = state.Remove(r.s.ID)
	})
}
