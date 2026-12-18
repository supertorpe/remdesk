package session

import (
	"encoding/json"
	"fmt"
	"os"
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

func Stop(id string) error {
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

func List() error {
	if err := state.PruneStale(); err != nil {
		return err
	}
	sessions, err := state.List()
	if err != nil {
		return err
	}
	for _, s := range sessions {
		stateText := "stale"
		if !state.IsStale(s) {
			stateText = "running"
		}
		fmt.Printf("%s %s :%d http=%d persist=%t workdir=%s\n",
			s.ID, stateText, s.Display, s.HTTPPort, s.Persist, s.Workdir)
	}
	return nil
}

// Status prints one STATUS line: ID, HTTP port, persist flag, and a stale
// field. A live supervisor answers over the control socket, so it is never
// stale; the fallback (socket dead or unanswered) reports the session's real
// staleness via state.IsStale rather than assuming it.
func Status(id string) error {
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

func Logs(id string) error {
	b, err := os.ReadFile(state.LogPath(id))
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(b)
	return err
}

func Persist(id string) error {
	resp, err := Call(id, Request{Command: "persist"})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("persist %s: %s", id, resp.Error)
	}
	return nil
}
