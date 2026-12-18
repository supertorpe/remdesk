package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Review fix (Phase 1): the launcher sends a bare `stop` when --session is
// absent, and the server must accept it (sole live session stops, several
// list, none errors). The harness mocks ssh, so only a real-binary test
// covers the cmd dispatch.
func TestBareStopDispatch(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "remdesk-server")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	t.Setenv("REMDSK_STATE_DIR", t.TempDir())
	out, err := exec.Command(bin, "stop").CombinedOutput()
	if err == nil {
		t.Fatalf("bare stop exited 0 on an empty state dir; output: %s", out)
	}
	if !strings.Contains(string(out), "no live sessions") {
		t.Fatalf("bare stop output = %q, want a 'no live sessions' error", out)
	}
}
