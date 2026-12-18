package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const DefaultResolution = "1600x900"

type StartConfig struct {
	Workdir    string
	Resolution string
	Persist    bool
	App        []string
}

func ValidateStart(c StartConfig) error {
	if c.Workdir == "" || !filepath.IsAbs(c.Workdir) {
		return errors.New("workdir must be an absolute remote path")
	}
	fi, err := os.Stat(c.Workdir)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("workdir %q is not an accessible directory: %w", c.Workdir, err)
	}
	if _, _, err := ParseResolution(c.Resolution); err != nil {
		return err
	}
	// An empty app list is valid here: Start substitutes the default
	// terminal. A non-empty list must still pass the shared check so its
	// rejection message matches the exec paths (F12).
	if len(c.App) > 0 {
		if err := RequireApp(c.App); err != nil {
			return err
		}
	}
	return nil
}

// RequireApp is the single source of the application-command check: a command
// is present and its first element is non-empty. Start validation, the exec
// command path, and the control socket's exec handler all reject through it,
// so the check and its message cannot drift (F12).
func RequireApp(argv []string) error {
	if len(argv) == 0 || argv[0] == "" {
		return errors.New("empty application command")
	}
	return nil
}

func ParseResolution(s string) (int, int, error) {
	parts := strings.Split(s, "x")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid resolution %q: want WxH", s)
	}
	w, errW := strconv.Atoi(parts[0])
	h, errH := strconv.Atoi(parts[1])
	if errW != nil || errH != nil || w < 320 || h < 240 {
		return 0, 0, fmt.Errorf("invalid resolution %q: width and height must be >= 320x240", s)
	}
	return w, h, nil
}

func Home() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return "/"
}

func StateDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "remdesk")
	}
	return filepath.Join(Home(), ".local", "state", "remdesk")
}

func CacheDir() string {
	if d := os.Getenv("XDG_CACHE_HOME"); d != "" {
		return filepath.Join(d, "remdesk")
	}
	return filepath.Join(Home(), ".cache", "remdesk")
}
