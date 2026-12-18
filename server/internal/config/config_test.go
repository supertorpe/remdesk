package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseResolution(t *testing.T) {
	w, h, err := ParseResolution("1920x1080")
	if err != nil || w != 1920 || h != 1080 {
		t.Fatalf("ParseResolution(1920x1080) = %d, %d, %v", w, h, err)
	}
	for _, bad := range []string{"", "1920", "1920X1080", "axb", "100x100x100", "1x1"} {
		if _, _, err := ParseResolution(bad); err == nil {
			t.Errorf("ParseResolution(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestValidateStart(t *testing.T) {
	dir := t.TempDir()
	good := StartConfig{Workdir: dir, Resolution: "1600x900", App: []string{"xterm", "-e", "bash"}}
	if err := ValidateStart(good); err != nil {
		t.Fatalf("ValidateStart(good) = %v", err)
	}
	tests := []struct {
		name string
		cfg  StartConfig
	}{
		{"relative workdir", StartConfig{Workdir: "relative", Resolution: "1600x900"}},
		{"missing workdir", StartConfig{Workdir: filepath.Join(dir, "nope"), Resolution: "1600x900"}},
		{"bad resolution", StartConfig{Workdir: dir, Resolution: "1600X900"}},
		{"empty app", StartConfig{Workdir: dir, Resolution: "1600x900", App: []string{""}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateStart(tt.cfg); err == nil {
				t.Fatal("ValidateStart unexpectedly succeeded")
			}
		})
	}
}

func TestXDGDirs(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	if got, want := StateDir(), filepath.Join(root, "state", "remdesk"); got != want {
		t.Fatalf("StateDir() = %q, want %q", got, want)
	}
	if got, want := CacheDir(), filepath.Join(root, "cache", "remdesk"); got != want {
		t.Fatalf("CacheDir() = %q, want %q", got, want)
	}
}

func TestHomeFallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if Home() == "" {
		t.Fatal("Home() is empty")
	}
	_ = os.Getenv("HOME")
}

// Safety net F12: the empty-application-command check must be single-sourced
// with one shared message across the exec path, the control socket's exec
// handler, and start validation. RED before the fix: RequireApp does not
// exist (compile error).
func TestRequireApp(t *testing.T) {
	for _, argv := range [][]string{nil, {}, {""}} {
		err := RequireApp(argv)
		if err == nil || err.Error() != "empty application command" {
			t.Fatalf("RequireApp(%q) = %v; want 'empty application command'", argv, err)
		}
	}
	if err := RequireApp([]string{"xterm"}); err != nil {
		t.Fatalf("RequireApp(valid) = %v; want nil", err)
	}
}

// Safety net F12: start validation's empty-app rejection must use the same
// message as the exec paths. RED before the fix: the message is
// "application command is empty".
func TestValidateStartEmptyAppMessage(t *testing.T) {
	dir := t.TempDir()
	err := ValidateStart(StartConfig{Workdir: dir, Resolution: "1600x900", App: []string{""}})
	if err == nil || err.Error() != "empty application command" {
		t.Fatalf("ValidateStart with empty app = %v; want 'empty application command'", err)
	}
}
