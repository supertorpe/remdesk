package proc

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStartStopKillsProcessGroup(t *testing.T) {
	// The shell ignores SIGTERM by default in some modes; the trap makes the
	// direct child exit cleanly while the background sleep is still killed by the
	// process-group SIGTERM sent by Stop().
	m, err := Start("shell", []string{"/bin/sh", "-c", "trap 'exit 0' TERM; sleep 30 & wait"}, nil, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	pid := m.PID()
	if pid <= 0 {
		t.Fatalf("bad pid %d", pid)
	}
	if err := m.Stop(2 * time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// The group's remaining children may take a moment to exit after the
	// direct child is reaped; poll instead of asserting once. A zombie
	// member does not count as alive: it has already exited, and
	// kill(-pgid, 0) keeps succeeding for unreaped zombies (a container's
	// PID 1 may never reap them), which would make this check fail on a
	// dead group under CPU contention.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !groupHasRunningMember(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process group %d still alive", pid)
}

func TestIdentityAndAlive(t *testing.T) {
	id, err := Identity(os.Getpid())
	if err != nil || id == "" {
		t.Fatalf("Identity = %q, %v", id, err)
	}
	if !Alive(os.Getpid(), id) {
		t.Fatal("Alive(own pid) = false")
	}
	if Alive(os.Getpid(), id+"-wrong") {
		t.Fatal("Alive with wrong identity = true")
	}
	if Alive(99999999, id) {
		t.Fatal("Alive with nonexistent pid = true")
	}
}

func TestDetachedStartsChild(t *testing.T) {
	dir := t.TempDir()
	logPath := dir + "/log"
	if err := Detached([]string{"--version"}, nil, logPath); err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			t.Skipf("container does not allow Setsid: %v", err)
		}
		t.Fatal(err)
	}
	// The child is this test binary re-executed; only assert the log file exists.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(logPath); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("detached child did not create its log")
}

// The polling check must treat a zombie-only group as exited: a zombie has
// already terminated, but kill(-pgid, 0) keeps succeeding for it until some
// ancestor reaps it — and orphans reparented to a container PID 1 that does
// not reap (the go test binary does not) are never reaped. This is the
// deterministic stand-in for the load-induced race in
// TestStartStopKillsProcessGroup: under CPU contention the direct child can
// exit before its background sleep's death is reaped, orphaning the sleep.
func TestGroupHasRunningMemberIgnoresZombies(t *testing.T) {
	// Short-lived child in its own process group; the test never Waits on it
	// during the check, so it lingers as a zombie in that group.
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Wait() }) // reap at test end only
	// Wait until the child has actually exited and zombified.
	deadline := time.Now().Add(2 * time.Second)
	zombied := false
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pgid))
		if err == nil && strings.Contains(string(data), ") Z") {
			zombied = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !zombied {
		t.Fatal("child did not zombify within 2s; cannot test zombie semantics")
	}
	// Sanity: the old check would consider the group alive — kill succeeds
	// on zombies.
	if err := syscall.Kill(-pgid, 0); err != nil {
		t.Logf("note: kill(-pgid, 0) on the zombie group returned %v", err)
	}
	if groupHasRunningMember(pgid) {
		t.Fatal("zombie-only group reported as having running members")
	}
}

// groupHasRunningMember reports whether any non-zombie process is still a
// member of process group pgid. kill(-pgid, 0) is not sufficient for a "the
// group is dead" assertion: it also succeeds while the group's only remaining
// members are unreaped zombies. A zombie has already exited, so it does not
// count as alive.
func groupHasRunningMember(pgid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true // unknown: keep polling rather than pass vacuously
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue // process exited between readdir and read
		}
		s := string(data)
		end := strings.LastIndex(s, ")")
		if end < 0 || end+2 >= len(s) {
			continue
		}
		f := strings.Fields(s[end+2:])
		// After comm: f[0]=state, f[1]=ppid, f[2]=pgrp.
		if len(f) < 3 {
			continue
		}
		if g, err := strconv.Atoi(f[2]); err == nil && g == pgid && f[0] != "Z" {
			return true
		}
	}
	return false
}

// Safety net: Stop must confirm the child's death even when another goroutine
// is blocked in Wait() on the same done channel — the session supervisor's
// monitor does exactly this for Xvnc/JWM. If the blocked Wait() consumer wins
// the race for the single done value, Stop cannot confirm and burns the full
// SIGTERM+SIGKILL timeout, stalling teardown for seconds per monitored child.
func TestStopConfirmsDeathWithConcurrentWaitBlocked(t *testing.T) {
	m, err := Start("child", []string{"/bin/sh", "-c", "exec sleep 30"}, nil, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = m.Wait() }() // monitor-style consumer, blocks on done
	time.Sleep(50 * time.Millisecond)
	if err := m.Stop(2 * time.Second); err != nil {
		t.Fatalf("Stop failed to confirm death with Wait() concurrently blocked: %v", err)
	}
}

var _ = strconv.Itoa
var _ = strings.TrimSpace
