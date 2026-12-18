package session

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"remdesk/server/internal/config"
	"remdesk/server/internal/proc"
	"remdesk/server/internal/runtime"
	"remdesk/server/internal/state"
)

// stFont is the font pattern for the embedded terminal: st's upstream
// default family and rendering hints at a larger pixel size. It rides along
// as a -f argument so the vendored st stays byte-identical (no config
// patches).
const stFont = "Liberation Mono:pixelsize=16:antialias=true:autohint=true"

// resolveInitialApp returns the argv for the session's initial app. Explicit
// user apps pass through verbatim; otherwise the default is the embedded st,
// referenced by absolute path because exec.Command resolves bare names
// against the supervisor's own PATH, which lacks the runtime BinPath. The
// (deferred) popular-terminal fallback chain would slot in between these two
// branches.
func resolveInitialApp(c config.StartConfig, paths runtime.Paths) []string {
	if len(c.App) > 0 {
		return append([]string(nil), c.App...)
	}
	return []string{paths.St, "-f", stFont}
}

func Start(c config.StartConfig) error {
	if err := config.ValidateStart(c); err != nil {
		return err
	}
	paths, err := runtime.Ensure()
	if err != nil {
		return err
	}
	if err := state.PruneStale(); err != nil {
		return err
	}
	lock, err := state.Lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	display, vnc, httpPort, err := state.Allocate()
	if err != nil {
		return err
	}
	id, err := state.NewID()
	if err != nil {
		return err
	}
	app := resolveInitialApp(c, paths)
	s := &state.Session{
		ID: id, Display: display, VNCPort: vnc, HTTPPort: httpPort,
		Workdir: c.Workdir, Resolution: c.Resolution, CreatedAt: time.Now(),
		InitialApp: app, Persist: c.Persist,
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	env := append(os.Environ(), superviseConfigEnv+"="+string(b))
	if err := proc.Detached([]string{"__supervise", id}, env, state.LogPath(id)); err != nil {
		return err
	}
	gotPort, err := waitSupervisor(id, startWaitBudget)
	if err != nil {
		cleanupFailedStart(id)
		return fmt.Errorf("failed to start session %s: %w", id, err)
	}
	if gotPort != httpPort {
		return fmt.Errorf("supervisor reported unexpected HTTP port %d (want %d)", gotPort, httpPort)
	}
	fmt.Printf("SESSION %s %d\n", id, gotPort)
	return nil
}

// startWaitBudget is the client-side budget for observing a boot. It must
// exceed the supervisor's own bootReadyBudget by enough to cover the spawn
// latency and the post-waitReady boot steps, so the supervisor's deadline (and
// its failure report over the control socket) always lands before the client
// gives up — otherwise the client's cleanup would race a still-booting
// supervisor's metadata writes (F8).
const startWaitBudget = bootReadyBudget + 5*time.Second

// cleanupFailedStart best-effort removes a session the client gave up on. It
// asks the supervisor to stop first — the supervisor removes its own metadata
// during teardown — and only falls back to state.Remove when the supervisor is
// verifiably dead. A still-booting supervisor keeps its metadata: removing it
// now would race the supervisor's later Save and resurrect deleted state.
func cleanupFailedStart(id string) {
	_, _ = Call(id, Request{Command: "stop"})
	if s, err := state.Load(id); err == nil && !state.IsStale(s) {
		return
	}
	_ = state.Remove(id)
}

// waitSupervisor polls the ready command until the supervisor reports the
// desktop up, boot fails, or the budget expires. Every error names the
// session log so the real cause is discoverable, and a verifiably dead
// supervisor fails fast instead of burning the whole budget.
func waitSupervisor(id string, budget time.Duration) (int, error) {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		resp, err := Call(id, Request{Command: "ready"})
		if err == nil {
			if resp.Failed {
				return 0, fmt.Errorf("%s (log: %s)", resp.Error, state.LogPath(id))
			}
			if resp.OK {
				return resp.HTTPPort, nil
			}
			// Still starting: keep polling.
		} else if s, loadErr := state.Load(id); loadErr == nil && state.IsStale(s) {
			// Socket unreachable and the supervisor is verifiably dead: boot
			// failed or the supervisor was killed. Fail fast with the log.
			return 0, fmt.Errorf("supervisor exited during boot (log: %s)", state.LogPath(id))
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0, fmt.Errorf("timed out waiting for session supervisor after %s (log: %s)", budget, state.LogPath(id))
}

// minPrefixLen is the shortest session-id prefix that prefix-matches. Below
// it, an input is treated as an exact id (never a wildcard), so short names
// cannot accidentally sweep multiple sessions.
const minPrefixLen = 3

// resolveID maps a user-supplied session identifier to a full session id. An
// exact match against session metadata always wins; otherwise a prefix of at
// least minPrefixLen characters must match exactly one session — ambiguity
// lists the candidates. The empty id passes through for the caller to handle
// (stop with no id picks the only live session). Metadata, not live sockets,
// is the matching source: a stale session must still resolve so commands can
// report its state.
func resolveID(id string) (string, error) {
	if id == "" {
		return "", nil
	}
	sessions, err := state.List()
	if err != nil {
		return "", err
	}
	for _, s := range sessions {
		if s.ID == id {
			return id, nil
		}
	}
	if len(id) < minPrefixLen {
		return "", fmt.Errorf("no session matching %q", id)
	}
	var matches []string
	for _, s := range sessions {
		if strings.HasPrefix(s.ID, id) {
			matches = append(matches, s.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no session matching %q", id)
	case 1:
		return matches[0], nil
	}
	return "", fmt.Errorf("ambiguous session prefix %q: matches %s", id, strings.Join(matches, ", "))
}

func Stop(id string) error {
	if id == "" {
		return stopSoleLive()
	}
	id, err := resolveID(id)
	if err != nil {
		return err
	}
	resp, err := Call(id, Request{Command: "stop"})
	if err == nil {
		if !resp.OK {
			return fmt.Errorf("stop %s: %s", id, resp.Error)
		}
		return nil
	}
	s, loadErr := state.Load(id)
	if loadErr == nil && state.IsStale(s) {
		return state.Remove(id)
	}
	return err
}

// stopSoleLive implements `stop` with no id: exactly one live session is
// stopped and named; several are listed (full ids) and refused; none is an
// error. Staleness is judged by the same IsStale rule as list.
func stopSoleLive() error {
	sessions, err := state.List()
	if err != nil {
		return err
	}
	var live []*state.Session
	for _, s := range sessions {
		if !state.IsStale(s) {
			live = append(live, s)
		}
	}
	switch len(live) {
	case 0:
		return fmt.Errorf("no live sessions")
	case 1:
		if err := Stop(live[0].ID); err != nil {
			return err
		}
		fmt.Printf("stopped %s\n", live[0].ID)
		return nil
	}
	ids := make([]string, 0, len(live))
	for _, s := range live {
		fmt.Printf("%s %s\n", s.ID, strings.Join(s.InitialApp, " "))
		ids = append(ids, s.ID)
	}
	return fmt.Errorf("multiple live sessions (%s): stop one with --session ID", strings.Join(ids, ", "))
}

// humanAge formats an elapsed duration the way a person reads it: 45s, 3m,
// 2h, 4d.
func humanAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// List prints the session inventory. The default is human-readable: an
// 8-char id, state, age, resolution, app, and persist flag. full widens the
// id column to the whole id; machine restores the legacy parseable line for
// scripts (the launcher's stdout contract).
func List(full, machine bool) error {
	if err := state.PruneStale(); err != nil {
		return err
	}
	sessions, err := state.List()
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		if !machine {
			fmt.Println("no sessions")
		}
		return nil
	}
	for _, s := range sessions {
		stateText := "stale"
		if !state.IsStale(s) {
			stateText = "running"
		}
		if machine {
			fmt.Printf("%s %s :%d http=%d persist=%t workdir=%s\n",
				s.ID, stateText, s.Display, s.HTTPPort, s.Persist, s.Workdir)
			continue
		}
		id := s.ID
		if !full && len(id) > 8 {
			id = id[:8]
		}
		app := strings.Join(s.InitialApp, " ")
		persist := "no"
		if s.Persist {
			persist = "yes"
		}
		fmt.Printf("%-8s %-7s %-5s %-11s %-20s %s\n",
			id, stateText, humanAge(time.Since(s.CreatedAt)), s.Resolution, app, persist)
	}
	return nil
}

// Status prints one STATUS line: ID, HTTP port, persist flag, and a stale
// field. A live supervisor answers over the control socket, so it is never
// stale; the fallback (socket dead or unanswered) reports the session's real
// staleness via state.IsStale rather than assuming it.
func Status(id string) error {
	id, err := resolveID(id)
	if err != nil {
		return err
	}
	resp, err := Call(id, Request{Command: "status"})
	if err == nil && resp.OK && resp.Session != nil {
		s := resp.Session
		fmt.Printf("STATUS %s %d %t stale=false\n", s.ID, s.HTTPPort, s.Persist)
		return nil
	}
	s, err := state.Load(id)
	if err != nil {
		return err
	}
	fmt.Printf("STATUS %s %d %t stale=%t\n", s.ID, s.HTTPPort, s.Persist, state.IsStale(s))
	return nil
}

func Exec(id string, argv []string) error {
	id, err := resolveID(id)
	if err != nil {
		return err
	}
	if err := config.RequireApp(argv); err != nil {
		return err
	}
	resp, err := Call(id, Request{Command: "exec", App: argv})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("exec %s: %s", id, resp.Error)
	}
	return nil
}

// Logs prints the session log. With follow=true it keeps polling for growth
// until SIGINT (remdesk-server logs -f ID).
func Logs(id string, follow bool) error {
	resolved, err := resolveID(id)
	if err != nil {
		// Logs outlive their metadata: pruning removes session files but
		// keeps logs for diagnosis, so an id unknown to the metadata still
		// resolves when its log file exists. Anything else (ambiguous
		// prefix, unknown id with no log) keeps the resolver's error.
		if _, statErr := os.Stat(state.LogPath(id)); statErr != nil {
			return err
		}
		resolved = id
	}
	id = resolved
	path := state.LogPath(id)
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if _, err := os.Stdout.Write(b); err != nil {
		return err
	}
	if !follow {
		return nil
	}
	stop := make(chan struct{})
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	go func() { <-sig; close(stop) }()
	// Continue from the dumped length, not from the current EOF: bytes
	// appended between the ReadFile above and the follow's start would
	// otherwise be silently skipped forever.
	return followLog(os.Stdout, path, 500*time.Millisecond, int64(len(b)), stop)
}

// followLog polls path for growth and copies new bytes to w until stop is
// closed. It starts reading at startOffset — the length the caller already
// dumped — so lines appended during the dump→follow window are not lost.
// A truncation (size < offset) restarts the read from 0.
func followLog(w io.Writer, path string, poll time.Duration, startOffset int64, stop <-chan struct{}) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	offset := startOffset
	buf := make([]byte, 32*1024)
	for {
		select {
		case <-stop:
			return nil
		case <-time.After(poll):
		}
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		if fi.Size() < offset {
			offset = 0 // truncated and rewritten: replay from the start
		}
		if fi.Size() == offset {
			continue
		}
		n, rerr := f.ReadAt(buf, offset)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr != nil && rerr != io.EOF {
			return rerr
		}
		offset += int64(n)
	}
}

func Persist(id string) error {
	id, err := resolveID(id)
	if err != nil {
		return err
	}
	resp, err := Call(id, Request{Command: "persist"})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("persist %s: %s", id, resp.Error)
	}
	return nil
}
