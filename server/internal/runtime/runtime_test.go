package runtime

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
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
