package state

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"remdesk/server/internal/config"
	"remdesk/server/internal/proc"
)

// Child identifies a process started by the supervisor. Both fields are
// required: a bare PID is never sufficient to decide what to kill.
type Child struct {
	PID   int    `json:"pid"`
	Start string `json:"start"`
}

// Session is the on-disk metadata schema for one session. It carries no
// lifecycle state field: production code computes staleness via IsStale
// rather than reading a recorded state (F21 residual). Metadata written by
// older builds carries a "state" key; Load ignores unknown keys, so old
// files keep working.
type Session struct {
	ID              string    `json:"id"`
	Display         int       `json:"display"`
	VNCPort         int       `json:"vnc_port"`
	HTTPPort        int       `json:"http_port"`
	Workdir         string    `json:"workdir"`
	Resolution      string    `json:"resolution"`
	CreatedAt       time.Time `json:"created_at"`
	InitialApp      []string  `json:"initial_app"`
	Persist         bool      `json:"persist"`
	SupervisorPID   int       `json:"supervisor_pid"`
	SupervisorStart string    `json:"supervisor_start"`
	Children        []Child   `json:"children"`
}

func Root() string {
	if d := os.Getenv("REMDSK_STATE_DIR"); d != "" {
		return d
	}
	return config.StateDir()
}

// X11SocketDir is the single source of truth for the X11 socket directory
// that display allocation probes and the supervisor's readiness check both
// consult. It is a var (not a const) so tests can swap it instead of
// depending on the host's real directory (F16).
var X11SocketDir = "/tmp/.X11-unix"

func SessionsDir() string { return filepath.Join(Root(), "sessions") }
func LogsDir() string     { return filepath.Join(Root(), "logs") }
func RuntimeDir() string  { return filepath.Join(Root(), "runtime") }
func SessionPath(id string) string {
	return filepath.Join(SessionsDir(), id+".json")
}
func SocketPath(id string) string { return filepath.Join(RuntimeDir(), id+".sock") }
func LogPath(id string) string    { return filepath.Join(LogsDir(), id+".log") }
func ConfigPath(id string) string { return filepath.Join(SessionsDir(), id+".jwmrc") }

// HardenRuntime tightens the trust boundary around a session's control socket.
// os.MkdirAll only applies mode to dirs it creates, so a pre-existing loose
// runtime dir (and the world-connectable socket inode net.Listen leaves behind,
// 0777 & ~umask) would let any local user reach the unauthenticated control
// socket. This forces the dir to 0700 and the socket inode to 0600 so only the
// session owner can connect. Call after the socket listener is created.
func HardenRuntime(socketPath string) error {
	dir := filepath.Dir(socketPath)
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	return os.Chmod(socketPath, 0600)
}

func ensureDirs() error {
	for _, d := range []string{SessionsDir(), LogsDir(), RuntimeDir()} {
		if err := os.MkdirAll(d, 0700); err != nil {
			return err
		}
	}
	return nil
}

func Save(s *Session) error {
	if err := ensureDirs(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(SessionsDir(), ".meta-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), SessionPath(s.ID))
}

func Load(id string) (*Session, error) {
	b, err := os.ReadFile(SessionPath(id))
	if err != nil {
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("decode session %s: %w", id, err)
	}
	return &s, nil
}

func List() ([]*Session, error) {
	entries, err := os.ReadDir(SessionsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Session
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		s, err := Load(e.Name()[:len(e.Name())-5])
		if err != nil {
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// KillOrphans signals only children whose PID and start-time still match what
// the supervisor recorded. It runs on every removal path, including stale
// pruning, so an abnormally killed supervisor cannot leave Xvnc/JWM/apps alive.
func KillOrphans(s *Session) {
	var live []Child
	for _, c := range s.Children {
		if proc.Alive(c.PID, c.Start) {
			live = append(live, c)
			_ = syscall.Kill(-c.PID, syscall.SIGTERM)
		}
	}
	if len(live) == 0 {
		return
	}
	time.Sleep(500 * time.Millisecond)
	for _, c := range live {
		if proc.Alive(c.PID, c.Start) {
			_ = syscall.Kill(-c.PID, syscall.SIGKILL)
		}
	}
}

func Remove(id string) error {
	if s, err := Load(id); err == nil {
		KillOrphans(s)
	}
	_ = os.Remove(SocketPath(id))
	_ = os.Remove(ConfigPath(id))
	err := os.Remove(SessionPath(id))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Lock serialises resource allocation and supervisor readiness. The caller
// must Close the returned file, which releases the flock.
func Lock() (*os.File, error) {
	if err := ensureDirs(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(Root(), "alloc.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func NewID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func usedDisplays() map[int]bool {
	used := map[int]bool{}
	entries, _ := os.ReadDir(X11SocketDir)
	for _, e := range entries {
		n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "X"))
		if err == nil {
			used[n] = true
		}
	}
	sessions, _ := List()
	for _, s := range sessions {
		used[s.Display] = true
	}
	return used
}

// freePort asks the kernel for an unused loopback port and returns it. The
// probe listener is closed before the port is handed out, so the allocation
// is a probe-then-use (TOCTOU): an external port grabber can take the port
// between here and the supervisor's much later bind, and the flock in Lock
// only serializes cooperating remdesk-server instances, not external
// grabbers. The race is inherent to allocating a port in one process and
// binding it in another; what matters is that a collision now surfaces as
// the supervisor's real bind error over the control socket (F2/F3) instead
// of a misleading client-side timeout.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// Allocate must be called while holding Lock.
func Allocate() (int, int, int, error) {
	used := usedDisplays()
	display := 0
	for n := 100; n <= 999; n++ {
		if !used[n] {
			display = n
			break
		}
	}
	if display == 0 {
		return 0, 0, 0, errors.New("no free X display in range 100-999")
	}
	vnc, err := freePort()
	if err != nil {
		return 0, 0, 0, err
	}
	http, err := freePort()
	if err != nil {
		return 0, 0, 0, err
	}
	for attempts := 0; vnc == http && attempts < 20; attempts++ {
		http, err = freePort()
		if err != nil {
			return 0, 0, 0, err
		}
	}
	if vnc == http {
		return 0, 0, 0, errors.New("could not allocate distinct ports")
	}
	return display, vnc, http, nil
}

// IsStale requires both a dead control socket and a supervisor PID whose
// recorded start-time no longer matches a live process.
func IsStale(s *Session) bool {
	conn, err := net.DialTimeout("unix", SocketPath(s.ID), 300*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return false
	}
	return !proc.Alive(s.SupervisorPID, s.SupervisorStart)
}

// logRetention is how long a session log survives after its metadata is gone.
// Remove deliberately does not delete logs: the client's failure messages
// point at the log path, so post-mortem diagnostics must stay discoverable.
// Retention pruning then bounds accumulation — orphan logs older than the
// window are removed on every PruneStale pass (F7).
const logRetention = 7 * 24 * time.Hour

func PruneStale() error {
	sessions, err := List()
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if IsStale(s) {
			if err := Remove(s.ID); err != nil {
				return err
			}
		}
	}
	return pruneOrphanLogs()
}

// pruneOrphanLogs deletes session logs whose metadata no longer exists and
// whose last write is older than logRetention. Logs of recorded sessions are
// never touched, and recent orphans stay readable for diagnosis.
func pruneOrphanLogs() error {
	entries, err := os.ReadDir(LogsDir())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-logRetention)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".log")
		if _, err := os.Stat(SessionPath(id)); err == nil {
			continue // recorded session still owns its log
		}
		path := filepath.Join(LogsDir(), e.Name())
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		if fi.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
	}
	return nil
}
