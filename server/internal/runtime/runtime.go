package runtime

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	pdruntime "github.com/coder/portabledesktop/runtime"
	"github.com/klauspost/compress/zstd"

	"remdesk/server/internal/config"
)

//go:embed jwm-linux-amd64.tar.zst
var jwmAMD64 []byte

//go:embed jwm-linux-arm64.tar.zst
var jwmARM64 []byte

//go:embed st-linux-amd64.tar.zst
var stAMD64 []byte

//go:embed st-linux-arm64.tar.zst
var stARM64 []byte

type Paths struct {
	Xvnc    string
	XKBDir  string
	JWM     string
	St      string
	BinPath string // os.PathListSeparator-joined dirs to prepend to PATH
}

// AvailableForTest reports whether this host has an embedded Xvnc archive.
func AvailableForTest() bool { return pdruntime.Available() }

func Ensure() (Paths, error) {
	if !pdruntime.Available() {
		return Paths{}, fmt.Errorf("unsupported runtime architecture %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	cacheRoot := config.CacheDir()
	if err := os.MkdirAll(filepath.Join(cacheRoot, "runtime"), 0700); err != nil {
		return Paths{}, err
	}
	lock, err := os.OpenFile(filepath.Join(cacheRoot, "runtime", ".unpack.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return Paths{}, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return Paths{}, err
	}
	xdir, err := unpack(pdruntime.Archive(), pdruntime.SHA256(), cacheRoot)
	if err != nil {
		return Paths{}, fmt.Errorf("unpack Xvnc runtime: %w", err)
	}
	jwm := jwmArchive(runtime.GOARCH)
	if jwm == nil {
		return Paths{}, fmt.Errorf("unsupported JWM architecture %s", runtime.GOARCH)
	}
	sum := sha256.Sum256(jwm)
	jdir, err := unpack(jwm, hex.EncodeToString(sum[:]), cacheRoot)
	if err != nil {
		return Paths{}, fmt.Errorf("unpack JWM runtime: %w", err)
	}
	st := stArchive(runtime.GOARCH)
	if st == nil {
		return Paths{}, fmt.Errorf("unsupported st architecture %s", runtime.GOARCH)
	}
	stSum := sha256.Sum256(st)
	sdir, err := unpack(st, hex.EncodeToString(stSum[:]), cacheRoot)
	if err != nil {
		return Paths{}, fmt.Errorf("unpack st runtime: %w", err)
	}
	binX := filepath.Join(xdir, "bin")
	binJ := filepath.Join(jdir, "bin")
	binS := filepath.Join(sdir, "bin")
	return Paths{
		Xvnc:    filepath.Join(xdir, pdruntime.XvncPath), // XvncPath is archive-root-relative: "bin/Xvnc"
		XKBDir:  filepath.Join(xdir, pdruntime.XKBDir),
		JWM:     filepath.Join(binJ, "jwm"),
		St:      filepath.Join(binS, "st"),
		BinPath: binX + string(os.PathListSeparator) + binJ + string(os.PathListSeparator) + binS,
	}, nil
}

func jwmArchive(arch string) []byte {
	switch arch {
	case "amd64":
		return jwmAMD64
	case "arm64":
		return jwmARM64
	default:
		return nil
	}
}

func stArchive(arch string) []byte {
	switch arch {
	case "amd64":
		return stAMD64
	case "arm64":
		return stARM64
	default:
		return nil
	}
}

func unpack(archive []byte, digest, root string) (string, error) {
	dest := filepath.Join(root, "runtime", digest)
	ready := filepath.Join(dest, ".remdesk-ready")
	if _, err := os.Stat(ready); err == nil {
		return dest, nil
	}
	if err := os.MkdirAll(filepath.Join(root, "runtime"), 0700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(filepath.Join(root, "runtime"), ".unpack-")
	if err != nil {
		return "", err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	zr, err := zstd.NewReader(bytes.NewReader(archive))
	if err != nil {
		cleanup()
		return "", fmt.Errorf("open zstd archive: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			cleanup()
			return "", fmt.Errorf("read tar: %w", err)
		}
		name := filepath.Clean(hdr.Name)
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			cleanup()
			return "", fmt.Errorf("unsafe archive entry %q", hdr.Name)
		}
		target := filepath.Join(tmp, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0700); err != nil {
				cleanup()
				return "", err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				cleanup()
				return "", err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				cleanup()
				return "", err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				cleanup()
				return "", err
			}
			_ = f.Close()
			mode := os.FileMode(0600)
			if strings.HasPrefix(name, "bin"+string(filepath.Separator)) {
				mode = 0755
			}
			if err := os.Chmod(target, mode); err != nil {
				cleanup()
				return "", err
			}
		default:
			cleanup()
			return "", fmt.Errorf("unsupported archive entry type for %q", hdr.Name)
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, ".remdesk-ready"), nil, 0600); err != nil {
		cleanup()
		return "", err
	}
	if err := os.Rename(tmp, dest); err != nil {
		cleanup()
		if _, statErr := os.Stat(ready); statErr == nil {
			return dest, nil // another unpacker won the race
		}
		return "", err
	}
	return dest, nil
}
