package proc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

type Managed struct {
	Name string
	// cmd is deliberately unexported: the lifecycle (Wait/Stop/Signal) is
	// owned by Managed, and an exported *exec.Cmd would invite callers to
	// call Wait directly and race the internal reaper (exec.Cmd.Wait is not
	// safe to call twice). Use PID()/Name() for identity (F20).
	cmd *exec.Cmd
	// done is closed when the process exits. Closing (rather than sending on
	// a buffered channel) broadcasts to every reader, so Wait() and Stop() —
	// which the supervisor's monitor and teardown call concurrently — all wake
	// instead of competing for a single value. err is written before the close
	// and read only after a reader observes it, so no lock is needed.
	done chan struct{}
	err  error
}

func Start(name string, argv, env []string, dir string, log io.Writer) (*Managed, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty command")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = dir
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	m := &Managed{Name: name, cmd: cmd, done: make(chan struct{})}
	go func() {
		m.err = cmd.Wait()
		close(m.done)
	}()
	return m, nil
}

func (m *Managed) PID() int {
	if m.cmd == nil || m.cmd.Process == nil {
		return 0
	}
	return m.cmd.Process.Pid
}

func (m *Managed) Signal(sig os.Signal) error {
	ss, ok := sig.(syscall.Signal)
	if !ok {
		return fmt.Errorf("unsupported signal %v", sig)
	}
	if err := syscall.Kill(-m.PID(), ss); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("signal %s process group %d: %w", m.Name, m.PID(), err)
	}
	return nil
}

func (m *Managed) Stop(timeout time.Duration) error {
	pid := m.PID()
	if pid == 0 {
		return nil
	}
	if err := m.Signal(syscall.SIGTERM); err != nil {
		return err
	}
	select {
	case <-m.done:
		return nil
	case <-time.After(timeout):
	}
	if err := m.Signal(syscall.SIGKILL); err != nil {
		return err
	}
	select {
	case <-m.done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("%s (pid %d) did not exit after SIGKILL", m.Name, pid)
	}
}

func (m *Managed) Wait() error {
	<-m.done
	return m.err
}

func Detached(args, env []string, logPath string) error {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open session log: %w", err)
	}
	defer f.Close()

	// Prefer a new session so the supervisor survives SSH command exit/SIGHUP.
	// Some restricted environments deny setsid; fall back to a plain detached
	// child (the supervisor also ignores SIGHUP).
	for _, attr := range []*syscall.SysProcAttr{{Setsid: true}, {}} {
		cmd := exec.Command(os.Args[0], args...)
		cmd.Env = env
		cmd.Stdout = f
		cmd.Stderr = f
		cmd.Stdin = nil
		cmd.SysProcAttr = attr
		if err := cmd.Start(); err != nil {
			if attr.Setsid && errors.Is(err, syscall.EPERM) {
				continue
			}
			// Some kernels report EPERM wrapped differently; match the string too.
			if attr.Setsid && strings.Contains(err.Error(), "operation not permitted") {
				continue
			}
			return fmt.Errorf("start detached supervisor: %w", err)
		}
		return nil
	}
	return fmt.Errorf("start detached supervisor: operation not permitted")
}

// Identity returns the process start-time token from /proc/<pid>/stat
// (field 22). Comparing it prevents PID reuse from killing an unrelated
// process.
func Identity(pid int) (string, error) {
	if pid <= 0 {
		return "", errors.New("invalid pid")
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	s := string(b)
	end := strings.LastIndex(s, ")")
	if end < 0 || end+2 >= len(s) {
		return "", errors.New("malformed /proc stat")
	}
	fields := strings.Fields(s[end+2:])
	// After the comm field, field 3 is state; field 22 is starttime, i.e.
	// index 19 of this slice.
	if len(fields) < 20 {
		return "", errors.New("short /proc stat")
	}
	return fields[19], nil
}

func Alive(pid int, identity string) bool {
	got, err := Identity(pid)
	return err == nil && identity != "" && got == identity
}
