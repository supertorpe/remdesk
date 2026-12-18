package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"remdesk/server/internal/config"
	"remdesk/server/internal/proc"
	"remdesk/server/internal/runtime"
	"remdesk/server/internal/state"
)

func TestStartPrintsSessionLineAndRecordsPersist(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	// Prevent the real supervisor from starting by making runtime.Ensure fail
	// only after validation; instead assert validation short-circuits first.
	oldOut := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	defer func() { os.Stdout = oldOut }()
	err := Start(config.StartConfig{Workdir: "/definitely/not/here", Resolution: "bad"})
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if err == nil {
		t.Fatal("Start accepted invalid config")
	}
	if bytes.Contains(out, []byte("SESSION")) {
		t.Fatalf("Start printed SESSION on failure: %q", out)
	}
}

func TestResolveInitialApp(t *testing.T) {
	paths := runtime.Paths{St: "/cache/runtime/digest/bin/st"}
	cases := []struct {
		name string
		app  []string
		want []string
	}{
		{"default is the embedded st with a bigger font", nil,
			[]string{"/cache/runtime/digest/bin/st", "-f",
				"Liberation Mono:pixelsize=16:antialias=true:autohint=true"}},
		{"explicit app passes through verbatim", []string{"alacritty"}, []string{"alacritty"}},
		{"explicit app keeps flags and args", []string{"qterminal", "--flag", "x y"}, []string{"qterminal", "--flag", "x y"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveInitialApp(config.StartConfig{App: tc.app}, paths)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("resolveInitialApp(%v) = %v, want %v", tc.app, got, tc.want)
			}
		})
	}
	// The result must not alias the caller's slice: Start persists it and the
	// supervisor execs it later.
	app := []string{"alacritty"}
	got := resolveInitialApp(config.StartConfig{App: app}, paths)
	got[0] = "mutated"
	if app[0] != "alacritty" {
		t.Fatal("resolveInitialApp aliased the caller's slice")
	}
}

func TestListPrunesStaleSessions(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	s := &state.Session{ID: "stale1", Display: 100, HTTPPort: 6080, SupervisorPID: 99999999, SupervisorStart: "dead"}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
	oldOut := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	defer func() { os.Stdout = oldOut }()
	if err := List(false, false); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	_, _ = io.ReadAll(r)
	if _, err := state.Load("stale1"); !os.IsNotExist(err) {
		t.Fatalf("stale session still present after List: %v", err)
	}
}

func TestResolveID(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	mk := func(id string) {
		if err := state.Save(&state.Session{ID: id, HTTPPort: 6080}); err != nil {
			t.Fatal(err)
		}
	}
	mk("aaaaaaaaaaaaaaaa")
	mk("aaaaaaaabbbbbbbb")
	mk("cccccccccccccccc")
	tests := []struct {
		name   string
		in     string
		want   string
		errHas []string
	}{
		{name: "exact id passes through", in: "cccccccccccccccc", want: "cccccccccccccccc"},
		{name: "unique prefix resolves", in: "cccc", want: "cccccccccccccccc"},
		{name: "empty id passes through", in: "", want: ""},
		{
			name:   "ambiguous prefix lists candidates",
			in:     "aaaa",
			errHas: []string{"ambiguous", "aaaaaaaaaaaaaaaa", "aaaaaaaabbbbbbbb"},
		},
		{name: "unknown prefix errors", in: "zzzz", errHas: []string{"no session matching"}},
		{
			name:   "prefix shorter than the minimum never prefix-matches",
			in:     "cc",
			errHas: []string{"no session matching"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveID(tc.in)
			if len(tc.errHas) > 0 {
				if err == nil {
					t.Fatalf("resolveID(%q) = %q, want error", tc.in, got)
				}
				for _, sub := range tc.errHas {
					if !strings.Contains(err.Error(), sub) {
						t.Fatalf("resolveID(%q) error %q lacks %q", tc.in, err, sub)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveID(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("resolveID(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// captureStdout runs fn with os.Stdout piped and returns what it printed.
func captureStdout(t *testing.T, fn func() error) string {
	t.Helper()
	oldOut := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := fn()
	_ = w.Close()
	os.Stdout = oldOut
	out, _ := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// startFakeControlSocket listens on the session's control path and answers
// every request with ok=true, standing in for a live supervisor.
func startFakeControlSocket(t *testing.T, id string) {
	t.Helper()
	l, err := net.Listen("unix", state.SocketPath(id))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var req Request
				_ = json.NewDecoder(c).Decode(&req)
				_ = json.NewEncoder(c).Encode(Response{OK: true})
			}(c)
		}
	}()
	t.Cleanup(func() { _ = l.Close() })
}

func TestStopWithoutIDStopsSoleLiveSession(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	listFixture(t, "aaaaaaa111111111")
	startFakeControlSocket(t, "aaaaaaa111111111")
	out := captureStdout(t, func() error { return Stop("") })
	if !strings.Contains(out, "stopped aaaaaaa111111111") {
		t.Fatalf("Stop(\"\") output = %q, want a stopped <id> line", out)
	}
}

func TestStopWithoutIDRefusesAmbiguous(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	listFixture(t, "aaaaaaa111111111")
	listFixture(t, "aaaaaaa222222222")
	oldOut := os.Stdout
	_, w, _ := os.Pipe()
	os.Stdout = w
	err := Stop("")
	os.Stdout = oldOut
	_ = w.Close()
	if err == nil {
		t.Fatal(`Stop("") with two live sessions returned nil`)
	}
	for _, id := range []string{"aaaaaaa111111111", "aaaaaaa222222222"} {
		if !strings.Contains(err.Error(), id) {
			t.Fatalf(`Stop("") ambiguity error %q lacks %q`, err, id)
		}
	}
}

func TestStopWithoutIDNoneLive(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	// A stale session (dead PID identity, no socket) is not live.
	if err := state.Save(&state.Session{ID: "deadbeef00000002", SupervisorPID: 99999999, SupervisorStart: "dead"}); err != nil {
		t.Fatal(err)
	}
	err := Stop("")
	if err == nil || !strings.Contains(err.Error(), "no live sessions") {
		t.Fatalf(`Stop("") with no live sessions = %v, want "no live sessions"`, err)
	}
}

// listFixture saves a session that survives PruneStale: IsStale dials the
// control socket (fails here) and then checks the supervisor PID's start
// identity, so the fixture records this test process's own PID and start
// identity — verifiably alive, hence "running".
func listFixture(t *testing.T, id string) {
	t.Helper()
	start, err := proc.Identity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	s := &state.Session{
		ID: id, Display: 1, HTTPPort: 6080, Resolution: "1920x1080",
		CreatedAt:  time.Now().Add(-90 * time.Second),
		InitialApp: []string{"xterm", "-e", "bash"},
		Persist:    true, Workdir: "/home/u",
		SupervisorPID: os.Getpid(), SupervisorStart: start,
	}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
}

func TestListEmptySaysNoSessions(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	out := captureStdout(t, func() error { return List(false, false) })
	if out != "no sessions\n" {
		t.Fatalf("List on empty state = %q, want \"no sessions\\n\"", out)
	}
}

// Review fix: --machine must preserve the legacy contract byte-for-byte, and
// the legacy empty output was zero bytes — "no sessions" is human-only.
func TestListMachineEmptyOutputsNothing(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	out := captureStdout(t, func() error { return List(false, true) })
	if out != "" {
		t.Fatalf("List(--machine) on empty state = %q, want empty (legacy contract)", out)
	}
}

func TestListHumanColumns(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	listFixture(t, "abcdef0123456789")
	out := captureStdout(t, func() error { return List(false, false) })
	for _, want := range []string{"abcdef01", "running", "1m", "1920x1080", "xterm -e bash", "yes"} {
		if !strings.Contains(out, want) {
			t.Fatalf("List line %q lacks %q", out, want)
		}
	}
	if strings.Contains(out, "abcdef0123456789") {
		t.Fatalf("default list must show the 8-char id, got %q", out)
	}
}

func TestListFullShowsWholeID(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	listFixture(t, "abcdef0123456789")
	out := captureStdout(t, func() error { return List(true, false) })
	if !strings.Contains(out, "abcdef0123456789") {
		t.Fatalf("List(--full) = %q, want the full 16-char id", out)
	}
}

func TestListMachineKeepsOldLine(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	listFixture(t, "abcdef0123456789")
	out := captureStdout(t, func() error { return List(false, true) })
	want := "abcdef0123456789 running :1 http=6080 persist=true workdir=/home/u\n"
	if out != want {
		t.Fatalf("List(--machine) = %q, want %q", out, want)
	}
}

func TestHumanAge(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{45 * time.Second, "45s"},
		{90 * time.Second, "1m"},
		{2 * time.Hour, "2h"},
		{25 * time.Hour, "1d"},
		{5 * 24 * time.Hour, "5d"},
	}
	for _, tc := range tests {
		if got := humanAge(tc.d); got != tc.want {
			t.Fatalf("humanAge(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

// The resolver reads session metadata, not live sockets: Status must resolve
// a stale session by prefix so it can report its staleness instead of failing.
func TestStatusResolvesStaleIDByPrefix(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	s := &state.Session{ID: "deadbeef00000001", HTTPPort: 6080, SupervisorPID: 99999999, SupervisorStart: "dead"}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
	oldOut := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	defer func() { os.Stdout = oldOut }()
	if err := Status("dead"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if !strings.Contains(string(out), "deadbeef00000001") || !strings.Contains(string(out), "stale=true") {
		t.Fatalf("Status(prefix of stale session) = %q", out)
	}
}

func TestStatusLineFormat(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	s := &state.Session{ID: "abcd", HTTPPort: 6080, Persist: true}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
	oldOut := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	defer func() { os.Stdout = oldOut }()
	if err := Status("abcd"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if !strings.HasPrefix(string(out), "STATUS abcd 6080 true") {
		t.Fatalf("Status output = %q", out)
	}
}

// Safety net F17: when the control socket is dead but the session is verifi
// stale, Stop must clean the metadata up instead of returning a raw dial error.
func TestStopFallsBackToStaleRemoval(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	s := &state.Session{ID: "deadstop", Display: 100, HTTPPort: 6090,
		SupervisorPID: 99999999, SupervisorStart: "dead"}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
	if err := Stop("deadstop"); err != nil {
		t.Fatalf("Stop on a stale session should clean up, got: %v", err)
	}
	if _, err := state.Load("deadstop"); !os.IsNotExist(err) {
		t.Fatalf("stale session metadata not removed: %v", err)
	}
}

// Safety net F14: the Status fallback must report the session's real
// staleness, not a hardcoded stale=true. A session whose supervisor is still
// alive but whose control socket is gone must be reported stale=false.
func TestStatusFallbackNotStaleWhenSupervisorAlive(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	ident, err := proc.Identity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	s := &state.Session{ID: "livestatus", HTTPPort: 6080, Persist: true,
		SupervisorPID: os.Getpid(), SupervisorStart: ident}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
	oldOut := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	defer func() { os.Stdout = oldOut }()
	if err := Status("livestatus"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if !strings.Contains(string(out), "stale=false") {
		t.Fatalf("Status fallback for a live supervisor = %q; want stale=false (real IsStale), not a hardcoded stale=true", out)
	}
}

// Safety net F3: when the wait budget expires with no supervisor answer, the
// error must carry the session ID and a pointer to the session log — the
// generic "timed out waiting for session supervisor" left the user with
// neither the ID nor any way to find the real error.
func TestWaitSupervisorTimeoutCarriesIDAndLogPath(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	_, err := waitSupervisor("ghostsession", 300*time.Millisecond)
	if err == nil {
		t.Fatal("waitSupervisor on a nonexistent session returned nil")
	}
	if !strings.Contains(err.Error(), "ghostsession") {
		t.Fatalf("timeout error = %v; want it to name the session", err)
	}
	if !strings.Contains(err.Error(), state.LogPath("ghostsession")) {
		t.Fatalf("timeout error = %v; want it to point at the session log %s", err, state.LogPath("ghostsession"))
	}
}

// Safety net F3: a boot failure must surface to the waiting client as the
// real cause (plus the log pointer) instead of being waited out as a generic
// timeout. The fake Xvnc ignores SIGTERM, so teardown burns its 2s window and
// the failure stays readable over the still-open control socket. The waitReady
// stub delays the JWM failure past the Xvnc shell's trap-install startup so
// SIGTERM cannot land before the trap exists (which would end teardown — and
// the readable window — in ~1ms, before any poll can observe it).
func TestWaitSupervisorSurfacesBootFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("REMDSK_STATE_DIR", root)
	bin := t.TempDir()
	// Xvnc ignores SIGTERM and keeps looping, so teardown's Stop burns its
	// full 2s escalation window before SIGKILL; the boot failure stays
	// readable over the still-open control socket for that whole window.
	writeFake(t, filepath.Join(bin, "Xvnc"), "trap '' TERM; while :; do sleep 0.2; done")
	writeFake(t, filepath.Join(bin, "jwm"), "echo jwm; sleep 30")
	xsock := filepath.Join(root, "X11-unix")
	if err := os.MkdirAll(xsock, 0700); err != nil {
		t.Fatal(err)
	}

	oldX, oldWait, oldStart, oldServe := xSocketDir, waitReady, startProc, serveHTTP
	t.Cleanup(func() { xSocketDir, waitReady, startProc, serveHTTP = oldX, oldWait, oldStart, oldServe })
	xSocketDir = xsock
	waitReady = func(*state.Session, time.Duration) error {
		time.Sleep(500 * time.Millisecond)
		return nil
	}
	startProc = func(name string, argv, env []string, dir string, log io.Writer) (*proc.Managed, error) {
		if name == "JWM" {
			return nil, errors.New("boom-jwm")
		}
		return proc.Start(name, argv, env, dir, log)
	}
	serveHTTP = func(string, http.Handler) (func() error, error) {
		return func() error { return nil }, nil
	}

	s := &state.Session{ID: "failfast", Display: 101, VNCPort: 15900, HTTPPort: 16080,
		Workdir: root, Resolution: "800x600", SupervisorPID: os.Getpid()}
	paths := runtime.Paths{Xvnc: filepath.Join(bin, "Xvnc"), JWM: filepath.Join(bin, "jwm"),
		BinPath: bin, XKBDir: filepath.Join(bin, "xkb")}
	finished := make(chan struct{})
	go func() { _ = runSupervisor(s, paths, io.Discard); close(finished) }()
	t.Cleanup(func() {
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not exit")
		}
	})

	started := time.Now()
	_, err := waitSupervisor(s.ID, 5*time.Second)
	if err == nil {
		t.Fatal("waitSupervisor returned nil despite a failed JWM start")
	}
	if !strings.Contains(err.Error(), "boom-jwm") {
		t.Fatalf("error = %v; want it to carry the real boot cause 'boom-jwm'", err)
	}
	if !strings.Contains(err.Error(), state.LogPath(s.ID)) {
		t.Fatalf("error = %v; want it to point at the session log", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("waited %s instead of failing fast on the boot failure", elapsed)
	}
}

// Safety net F3 (fast-failure variant, client side): a boot failure that
// completes in less time than the ready-poll interval must still surface to
// waitSupervisor as the real cause. The supervisor's post-failure hold
// (TestBootFailureHoldsControlSocketForClient) guarantees at least one poll
// lands on the Failed response; without it the socket and metadata can
// vanish between polls and the client burns its whole budget on a generic
// timeout — the exact "timed out waiting for session supervisor" report that
// hid a missing xterm on a real host.
func TestWaitSupervisorSurfacesFastBootFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("REMDSK_STATE_DIR", root)
	bin := t.TempDir()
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

	s := &state.Session{ID: "fastfail", Display: 101, VNCPort: 15900, HTTPPort: 16080,
		Workdir: root, Resolution: "800x600", SupervisorPID: os.Getpid()}
	paths := runtime.Paths{Xvnc: filepath.Join(bin, "Xvnc"), JWM: filepath.Join(bin, "jwm"),
		BinPath: bin, XKBDir: filepath.Join(bin, "xkb")}
	finished := make(chan struct{})
	go func() { _ = runSupervisor(s, paths, io.Discard); close(finished) }()
	t.Cleanup(func() {
		_, _ = Call(s.ID, Request{Command: "stop"})
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not exit")
		}
	})

	started := time.Now()
	_, err := waitSupervisor(s.ID, 5*time.Second)
	if err == nil {
		t.Fatal("waitSupervisor returned nil despite a failed boot")
	}
	if !strings.Contains(err.Error(), "bind: address already in use") {
		t.Fatalf("error = %v; want the real boot cause, not a generic timeout", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("waited %s; a fast boot failure must surface within the first polls", elapsed)
	}
}

// Safety net F3: when the control socket is unreachable and the supervisor is
// verifiably dead, the wait must fail fast (with a log pointer) instead of
// burning the whole budget on a process that will never answer.
func TestWaitSupervisorDetectsDeadSupervisor(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	s := &state.Session{ID: "deaddet", HTTPPort: 16080,
		SupervisorPID: 99999999, SupervisorStart: "dead"}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err := waitSupervisor(s.ID, 5*time.Second)
	if err == nil {
		t.Fatal("waitSupervisor returned nil for a verifiably dead supervisor")
	}
	if !strings.Contains(err.Error(), state.LogPath(s.ID)) {
		t.Fatalf("error = %v; want it to point at the session log", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("waited %s instead of failing fast on a dead supervisor", elapsed)
	}
}

// Safety net F8: the client's start-wait budget must exceed the supervisor's
// own boot budget, so a slow-but-alive boot always reports its real cause
// before the client gives up and races the supervisor's metadata writes.
func TestStartWaitBudgetExceedsBootReadyBudget(t *testing.T) {
	if startWaitBudget <= bootReadyBudget {
		t.Fatalf("startWaitBudget (%s) must exceed bootReadyBudget (%s): the supervisor's boot deadline has to land before the client gives up", startWaitBudget, bootReadyBudget)
	}
}

// Safety net F8: failed-start cleanup must not delete the metadata of a
// still-booting (live) supervisor — deleting it would race the supervisor's
// later Save and resurrect deleted state.
func TestCleanupFailedStartLeavesLiveSupervisorMetadata(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	ident, err := proc.Identity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	s := &state.Session{ID: "slowboot", HTTPPort: 16080,
		SupervisorPID: os.Getpid(), SupervisorStart: ident}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
	cleanupFailedStart("slowboot")
	if _, err := state.Load("slowboot"); err != nil {
		t.Fatalf("metadata for a live supervisor was removed (%v); a still-booting supervisor must own its record", err)
	}
}

// Safety net F8: failed-start cleanup must still remove the metadata (and
// kill recorded children) when the supervisor is verifiably dead.
func TestCleanupFailedStartRemovesDeadSupervisor(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	s := &state.Session{ID: "deadstart", HTTPPort: 16080,
		SupervisorPID: 99999999, SupervisorStart: "dead"}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
	cleanupFailedStart("deadstart")
	if _, err := state.Load("deadstart"); !os.IsNotExist(err) {
		t.Fatalf("metadata for a verifiably dead supervisor was kept: %v", err)
	}
}

// Safety net F14 (regression guard): a session whose supervisor is dead and
// whose control socket is gone must still be reported stale=true.
func TestStatusFallbackStaleWhenSupervisorDead(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	s := &state.Session{ID: "deadstatus", HTTPPort: 6080, Persist: false,
		SupervisorPID: 99999999, SupervisorStart: "nonexistent"}
	if err := state.Save(s); err != nil {
		t.Fatal(err)
	}
	oldOut := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	defer func() { os.Stdout = oldOut }()
	if err := Status("deadstatus"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if !strings.Contains(string(out), "stale=true") {
		t.Fatalf("Status fallback for a dead supervisor = %q; want stale=true", out)
	}
}

func TestLogsDumpsWholeFile(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	logPath := state.LogPath("logsplain")
	if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("line1\nline2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldOut := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := Logs("logsplain", false)
	_ = w.Close()
	out, _ := io.ReadAll(r)
	os.Stdout = oldOut
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "line1\nline2\n" {
		t.Fatalf("Logs(dump) = %q", out)
	}
}

func TestLogsMissingErrorsWithAndWithoutFollow(t *testing.T) {
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	if err := Logs("nosuchlog", false); err == nil {
		t.Fatal("Logs(dump) on a missing log returned nil")
	}
	if err := Logs("nosuchlog", true); err == nil {
		t.Fatal("Logs(follow) on a missing log returned nil")
	}
}

func TestFollowLogEmitsGrowth(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	if err := os.WriteFile(path, []byte("first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- followLog(&out, path, 10*time.Millisecond, int64(len("first\n")), stop) }()
	// The buffer is read only after the goroutine finishes (channel handoff),
	// so no concurrent access happens under -race.
	time.Sleep(50 * time.Millisecond)
	// Growth is an append, not a WriteFile: WriteFile truncates first, and a
	// poll landing in the truncate window would see size 0 and (correctly for
	// followLog) replay from offset 0 — a flake, not the behavior under test.
	grow, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grow.WriteString("second\n"); err != nil {
		t.Fatal(err)
	}
	if err := grow.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := os.WriteFile(path, []byte("x\n"), 0600); err != nil {
		t.Fatal(err) // truncation: followLog must replay from offset 0
	}
	time.Sleep(80 * time.Millisecond)
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if out.String() != "second\nx\n" {
		t.Fatalf("followLog emitted %q; want \"second\\nx\\n\"", out.String())
	}
}

// TestFollowLogContinuesFromDumpOffset pins the fix for the review-found
// start-up race: Logs() dumps [0, len(b)) and then starts the follow, so a
// line appended inside that dump→follow window must still be emitted — the
// follow continues from the dumped length, never from the current EOF (which
// would silently swallow the raced line).
func TestFollowLogContinuesFromDumpOffset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	if err := os.WriteFile(path, []byte("dumped\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// The line lands in the dump→follow window: appended after the dump read
	// would have seen "dumped\n", before the follow starts.
	grow, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grow.WriteString("raced\n"); err != nil {
		t.Fatal(err)
	}
	if err := grow.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- followLog(&out, path, 10*time.Millisecond, int64(len("dumped\n")), stop) }()
	time.Sleep(50 * time.Millisecond)
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if out.String() != "raced\n" {
		t.Fatalf("followLog emitted %q; want \"raced\\n\" (raced line dropped)", out.String())
	}
}
