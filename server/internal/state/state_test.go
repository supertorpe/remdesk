package state

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"remdesk/server/internal/config"
	"remdesk/server/internal/proc"
)

func withState(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("REMDSK_STATE_DIR", root)
	return root
}

func TestSaveLoadListRemove(t *testing.T) {
	withState(t)
	s := &Session{ID: "abc123", Display: 100, VNCPort: 5900, HTTPPort: 6080,
		Workdir: "/home/u", Resolution: config.DefaultResolution,
		CreatedAt: time.Now(), InitialApp: []string{"xterm"},
		Persist: true, SupervisorPID: os.Getpid(),
		Children: []Child{{PID: 99999999, Start: "dead"}}}
	id, err := proc.Identity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	s.SupervisorStart = id
	if err := Save(s); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(SessionPath(s.ID))
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("metadata mode = %v, err = %v", fi.Mode(), err)
	}
	got, err := Load(s.ID)
	if err != nil || !got.Persist || got.HTTPPort != 6080 || got.SupervisorPID != os.Getpid() || len(got.Children) != 1 {
		t.Fatalf("Load = %+v, %v", got, err)
	}
	list, err := List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %d entries, %v", len(list), err)
	}
	if err := Remove(s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(s.ID); !os.IsNotExist(err) {
		t.Fatalf("Load after Remove = %v", err)
	}
}

// Safety net F21 residual: session metadata on disk must not carry a
// lifecycle "state" key — nothing reads it (List and Status compute staleness
// via IsStale), so persisting it is write-only weight in the disk schema.
// RED before the fix: Session.State exists and marshals a "state" key.
func TestSessionJSONHasNoStateKey(t *testing.T) {
	s := &Session{ID: "nokey", Display: 100, VNCPort: 5900, HTTPPort: 6080}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"state"`) {
		t.Fatalf("session JSON carries a lifecycle state key: %s", b)
	}
}

// Safety net F21 residual: backward compatibility — metadata written by older
// builds carries a "state" key; after the field is removed from Session, Load
// must ignore it rather than fail, so existing sessions/*.json keep working.
func TestLoadAcceptsLegacyStateField(t *testing.T) {
	withState(t)
	legacy := `{"id":"legacy1","display":100,"vnc_port":5900,"http_port":6080,` +
		`"workdir":"/home/u","resolution":"800x600","created_at":"2026-12-17T10:00:00Z",` +
		`"initial_app":["xterm"],"persist":true,"state":"running",` +
		`"supervisor_pid":99999999,"supervisor_start":"dead","children":[]}`
	if err := os.MkdirAll(SessionsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(SessionPath("legacy1"), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := Load("legacy1")
	if err != nil {
		t.Fatalf("Load of legacy metadata with a state key: %v", err)
	}
	if got.ID != "legacy1" || got.HTTPPort != 6080 || !got.Persist {
		t.Fatalf("Load decoded wrong fields: %+v", got)
	}
}

func TestRemoveKillsVerifiedOrphans(t *testing.T) {
	withState(t)
	child, err := proc.Start("child", []string{"/bin/sh", "-c", "sleep 30"}, nil, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ident, err := proc.Identity(child.PID())
	if err != nil {
		t.Fatal(err)
	}
	other, err := proc.Start("other", []string{"/bin/sh", "-c", "sleep 30"}, nil, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	otherIdent, err := proc.Identity(other.PID())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Stop(2 * time.Second) }()

	s := &Session{ID: "orphans", Children: []Child{
		{PID: child.PID(), Start: ident},
		{PID: other.PID(), Start: ident + "-wrong"}, // must NOT be killed
	}}
	if err := Save(s); err != nil {
		t.Fatal(err)
	}
	if err := Remove(s.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && proc.Alive(child.PID(), ident) {
		time.Sleep(20 * time.Millisecond)
	}
	if proc.Alive(child.PID(), ident) {
		t.Fatal("verified orphan was not killed by Remove")
	}
	if !proc.Alive(other.PID(), otherIdent) {
		t.Fatal("child with a mismatched identity was killed")
	}
}

func TestIsStaleRequiresDeadPID(t *testing.T) {
	root := withState(t)
	if err := os.MkdirAll(RuntimeDir(), 0700); err != nil {
		t.Fatal(err)
	}
	id, err := proc.Identity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	dead := &Session{ID: "nolisten", SupervisorPID: os.Getpid(), SupervisorStart: id}
	if IsStale(dead) {
		t.Fatal("live supervisor with no socket was marked stale while booting")
	}
	wrong := &Session{ID: "nolisten2", SupervisorPID: os.Getpid(), SupervisorStart: id + "-wrong"}
	if !IsStale(wrong) {
		t.Fatal("dead socket + wrong PID identity was not marked stale")
	}
	// A live control socket keeps the session fresh regardless of PID.
	ln, err := net.Listen("unix", SocketPath("listening"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	live := &Session{ID: "listening", SupervisorPID: 1, SupervisorStart: "x"}
	if IsStale(live) {
		t.Fatal("session with a live control socket was marked stale")
	}
	if _, err := os.Stat(filepath.Join(root, "runtime")); err != nil {
		t.Fatal(err)
	}
}

func TestAllocateDistinctPorts(t *testing.T) {
	withState(t)
	l, err := Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	d1, v1, h1, err := Allocate()
	if err != nil {
		t.Fatal(err)
	}
	// Real usage saves the session before releasing the allocation lock, which
	// makes the display visible to the next Allocate() call.
	if err := Save(&Session{ID: "first", Display: d1, VNCPort: v1, HTTPPort: h1}); err != nil {
		t.Fatal(err)
	}
	d2, v2, h2, err := Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if d1 == d2 || v1 == v2 || h1 == h2 {
		t.Fatalf("duplicate allocation: (%d,%d,%d) vs (%d,%d,%d)", d1, v1, h1, d2, v2, h2)
	}
	if d1 < 100 || d1 > 999 {
		t.Fatalf("display out of range: %d", d1)
	}
}

func TestNewID(t *testing.T) {
	a, err := NewID()
	if err != nil || len(a) != 16 {
		t.Fatalf("NewID = %q, %v", a, err)
	}
	b, _ := NewID()
	if a == b {
		t.Fatal("NewID repeated")
	}
	_ = rand.Reader
	_ = hex.EncodeToString
	_ = strconv.Itoa
}

// Safety net F7: Remove deletes socket, config, and metadata but must NOT
// delete the session log — logs stay readable for diagnosis after a session
// ends (the client's error messages point at them); their lifecycle is owned
// by retention pruning, not by Remove.
func TestRemoveLeavesSessionLog(t *testing.T) {
	withState(t)
	s := &Session{ID: "logkeep", Display: 100, VNCPort: 5900, HTTPPort: 6080,
		Workdir: "/home/u", Resolution: config.DefaultResolution}
	if err := Save(s); err != nil {
		t.Fatal(err)
	}
	logPath := LogPath(s.ID)
	if err := os.WriteFile(logPath, []byte("session output\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Remove(s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("Remove deleted the session log: %v; logs must survive Remove for diagnosis", err)
	}
}

// Safety net F7: a session log whose metadata is already gone and whose last
// write is older than the retention window must be pruned, so failed-start
// and stopped-session logs cannot accumulate without bound on long-lived
// hosts. RED before the fix: PruneStale never touches logs.
func TestPruneStaleRemovesOldOrphanLogs(t *testing.T) {
	withState(t)
	if err := os.MkdirAll(LogsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	orphan := LogPath("longgone")
	if err := os.WriteFile(orphan, []byte("old output\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	if err := PruneStale(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan log older than the retention window survived PruneStale (stat err = %v)", err)
	}
}

// Safety net F7: a recent orphan log (no metadata, fresh mtime) must be kept
// — the retention window exists so failure diagnostics stay discoverable.
func TestPruneStaleKeepsRecentOrphanLogs(t *testing.T) {
	withState(t)
	if err := os.MkdirAll(LogsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	young := LogPath("freshfail")
	if err := os.WriteFile(young, []byte("recent output\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PruneStale(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(young); err != nil {
		t.Fatalf("recent orphan log was pruned: %v; it is still within the retention window", err)
	}
}

// Safety net F7: the log of a recorded (non-stale) session must survive
// pruning regardless of its age — the session still owns it.
func TestPruneStaleKeepsLogsOfRecordedSessions(t *testing.T) {
	withState(t)
	ident, err := proc.Identity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{ID: "recorded", Display: 100, VNCPort: 5900, HTTPPort: 6080,
		SupervisorPID: os.Getpid(), SupervisorStart: ident}
	if err := Save(s); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(LogsDir(), 0700); err != nil {
		t.Fatal(err)
	}
	logPath := LogPath(s.ID)
	if err := os.WriteFile(logPath, []byte("live output\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(logPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := PruneStale(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("log of a recorded session was pruned: %v", err)
	}
	if _, err := Load(s.ID); err != nil {
		t.Fatalf("recorded session was pruned: %v", err)
	}
}

// Safety net F16: the X11 socket directory must live in exactly one place.
// RED before the fix: state has no X11SocketDir; session hardcodes the same
// literal behind its own seam.
func TestX11SocketDirSingleSource(t *testing.T) {
	if X11SocketDir != "/tmp/.X11-unix" {
		t.Fatalf("X11SocketDir = %q, want %q", X11SocketDir, "/tmp/.X11-unix")
	}
}

// Safety net F16: display allocation must consult the single X11 socket
// directory source, so the value is swappable for tests instead of being a
// hardcoded literal that can silently diverge from session's seam.
// RED before the fix: X11SocketDir does not exist (compile error).
func TestUsedDisplaysHonorsX11SocketDir(t *testing.T) {
	withState(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "X101"), []byte{}, 0600); err != nil {
		t.Fatal(err)
	}
	old := X11SocketDir
	X11SocketDir = dir
	defer func() { X11SocketDir = old }()
	used := usedDisplays()
	if !used[101] {
		t.Fatal("usedDisplays did not see the socket in the swapped X11SocketDir")
	}
}

// Safety net S:F4: the control socket's trust boundary must be enforced even
// when the runtime directory pre-exists with a loose mode (MkdirAll does not
// tighten it) and the socket inode is left world-connectable by net.Listen.
func TestHardenRuntimeTightensPreExistingLooseModes(t *testing.T) {
	withState(t)
	rt := RuntimeDir()
	// Pre-create the runtime dir with a loose, world-accessible mode — the
	// exact case MkdirAll(0700) fails to correct.
	if err := os.MkdirAll(rt, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rt, 0777); err != nil {
		t.Fatal(err)
	}
	// Create a real unix socket so we can assert on its inode mode.
	sock := SocketPath("hardentest")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// Sanity: before hardening the socket is not 0600 (default is 0777 & ~umask).
	if fi, err := os.Stat(sock); err == nil && fi.Mode().Perm() == 0600 {
		t.Skip("socket already 0600 under this umask; hardening is a no-op here")
	}

	if err := HardenRuntime(sock); err != nil {
		t.Fatalf("HardenRuntime: %v", err)
	}
	dirFI, err := os.Stat(rt)
	if err != nil || dirFI.Mode().Perm() != 0700 {
		t.Fatalf("runtime dir mode = %v, err = %v; want 0700", dirFI.Mode(), err)
	}
	sockFI, err := os.Stat(sock)
	if err != nil || sockFI.Mode().Perm() != 0600 {
		t.Fatalf("socket mode = %v, err = %v; want 0600", sockFI.Mode(), err)
	}
}
