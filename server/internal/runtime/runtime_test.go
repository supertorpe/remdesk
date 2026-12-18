package runtime

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"remdesk/server/internal/config"
)

func makeArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0755, Size: int64(len(body)), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUnpack(t *testing.T) {
	root := t.TempDir()
	arc := makeArchive(t, map[string]string{
		"bin/Xvnc":             "xvnc",
		"bin/xkbcomp":          "xkbcomp",
		"share/xkb/rules/base": "rules",
	})
	dir, err := unpack(arc, "digest1", root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bin", "Xvnc")); err != nil {
		t.Fatalf("bin/Xvnc missing: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dir, "bin", "xkbcomp"))
	if err != nil || fi.Mode().Perm() != 0755 {
		t.Fatalf("xkbcomp mode = %v, err = %v", fi.Mode(), err)
	}
	// Idempotent: same digest reuses the directory.
	again, err := unpack(arc, "digest1", root)
	if err != nil || again != dir {
		t.Fatalf("second unpack = %q, %v; want %q", again, err, dir)
	}
}

func TestUnpackRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	arc := makeArchive(t, map[string]string{"../escape": "bad"})
	if _, err := unpack(arc, "digest2", root); err == nil {
		t.Fatal("unpack accepted a traversal entry")
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); !os.IsNotExist(err) {
		t.Fatalf("file escaped the cache root: %v", err)
	}
}

func TestEnsureMissingArch(t *testing.T) {
	// Tested on the host arch only; unsupported-arch handling is checked by
	// building with GOARCH=ppc64le in the Makefile's cross-build smoke test.
	if !AvailableForTest() {
		t.Fatal("host architecture unexpectedly unavailable")
	}
}

func TestEnsurePathsIncludeSt(t *testing.T) {
	// Guarded like TestEnsureMissingArch: the embedded archives exist for the
	// host arch only.
	if !AvailableForTest() {
		t.Fatal("host architecture unexpectedly unavailable")
	}
	paths, err := Ensure()
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(paths.St)
	if err != nil {
		t.Fatalf("Paths.St %q: %v", paths.St, err)
	}
	if fi.IsDir() || fi.Mode()&0111 == 0 {
		t.Fatalf("Paths.St %q is not an executable file (mode %v)", paths.St, fi.Mode())
	}
	if !strings.Contains(paths.BinPath, filepath.Dir(paths.St)) {
		t.Fatalf("BinPath %q does not include st's bin dir", paths.BinPath)
	}
	if !filepath.IsAbs(paths.St) {
		t.Fatalf("Paths.St %q is not absolute; the supervisor execs it with a PATH that lacks BinPath", paths.St)
	}
}

func TestGCRuntimePrunesOldDigests(t *testing.T) {
	root := t.TempDir()
	rt := filepath.Join(root, "runtime")
	if err := os.MkdirAll(rt, 0700); err != nil {
		t.Fatal(err)
	}
	mk := func(name string, age time.Duration) {
		p := filepath.Join(rt, name)
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	keepD := strings.Repeat("a", 64)
	o1 := strings.Repeat("1", 64)
	o2 := strings.Repeat("2", 64)
	o3 := strings.Repeat("3", 64)
	o4 := strings.Repeat("4", 64)
	mk(keepD, 48*time.Hour)
	mk(o1, 30*24*time.Hour)
	mk(o2, 20*24*time.Hour)
	mk(o3, 10*24*time.Hour)
	mk(o4, 5*24*time.Hour)
	removed, err := gcRuntime(root, []string{keepD}, 3)
	if err != nil {
		t.Fatal(err)
	}
	// Non-keep digest dirs sorted oldest-first: o1(30d) o2(20d) o3(10d) o4(5d).
	// Only the oldest, which is also past gcMaxAge, is removed; the newest 3
	// survive even when old (a live session on them may still exec).
	if len(removed) != 1 || removed[0] != o1 {
		t.Fatalf("removed = %v; want exactly [%s]", removed, o1)
	}
	for _, name := range []string{keepD, o2, o3, o4} {
		if _, err := os.Stat(filepath.Join(rt, name)); err != nil {
			t.Fatalf("%s removed but should survive: %v", name, err)
		}
	}
}

func TestGCRuntimeAgeGate(t *testing.T) {
	root := t.TempDir()
	rt := filepath.Join(root, "runtime")
	if err := os.MkdirAll(rt, 0700); err != nil {
		t.Fatal(err)
	}
	mk := func(name string, age time.Duration) {
		p := filepath.Join(rt, name)
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	recent := strings.Repeat("b", 64)
	old := strings.Repeat("c", 64)
	mk(recent, time.Hour)
	mk(old, 30*24*time.Hour)
	// keepRecent=0 removes nothing that is young; the 30d-old dir goes.
	removed, err := gcRuntime(root, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != old {
		t.Fatalf("removed = %v; want exactly [%s]", removed, old)
	}
	if _, err := os.Stat(filepath.Join(rt, recent)); err != nil {
		t.Fatalf("recent dir removed: %v", err)
	}
}

func TestGCRuntimeIgnoresForeignEntries(t *testing.T) {
	root := t.TempDir()
	rt := filepath.Join(root, "runtime")
	if err := os.MkdirAll(rt, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rt, "fontconfig"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rt, ".unpack.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(rt, ".unpack-crash123")
	if err := os.MkdirAll(leftover, 0700); err != nil {
		t.Fatal(err)
	}
	removed, err := gcRuntime(root, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != ".unpack-crash123" {
		t.Fatalf("removed = %v; want exactly the .unpack-* leftover", removed)
	}
	if _, err := os.Stat(filepath.Join(rt, "fontconfig")); err != nil {
		t.Fatalf("non-hex dir touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rt, ".unpack.lock")); err != nil {
		t.Fatalf("lock file touched: %v", err)
	}
}

func TestEnsurePrunesStaleDigests(t *testing.T) {
	if !AvailableForTest() {
		t.Skip("embedded archives exist for the host arch only")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if _, err := Ensure(); err != nil {
		t.Fatal(err)
	}
	rt := filepath.Join(config.CacheDir(), "runtime")
	// Four distinct 64-char lowercase-hex names, all 30 days old.
	stale := make([]string, 4)
	for i := range stale {
		stale[i] = strings.Repeat("e", 63) + string(rune('1'+i))
		p := filepath.Join(rt, stale[i])
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-30 * 24 * time.Hour)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Ensure(); err != nil {
		t.Fatal(err)
	}
	gone := 0
	for _, name := range stale {
		if _, err := os.Stat(filepath.Join(rt, name)); os.IsNotExist(err) {
			gone++
		}
	}
	// keepRecent=3: of four stale dirs the newest three survive, one goes.
	if gone != 1 {
		t.Fatalf("%d of 4 stale dirs removed; want exactly 1", gone)
	}
}
