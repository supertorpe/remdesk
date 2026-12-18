#!/usr/bin/env bash
# remdesk installer: fetch the latest release and install under $HOME.
set -euo pipefail

REPO="supertorpe/remdesk"
INSTALL_DIR="${REMDSK_HOME:-$HOME/.local/share/remdesk}"
BIN_DIR="$HOME/.local/bin"

for tool in curl tar sha256sum; do
  command -v "$tool" >/dev/null 2>&1 || {
    echo "install.sh: missing required tool: $tool" >&2
    exit 1
  }
done

version="${INSTALL_VERSION:-}"
if [[ -z $version ]]; then
  # || version="" keeps set -e from aborting before the friendly check below
  # when the API call itself fails (curl error, pipefail).
  version="$(curl -fsS --max-time 10 \
    "https://api.github.com/repos/$REPO/releases/latest" |
    sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')" || version=""
fi
[[ -n $version ]] || { echo "install.sh: cannot determine latest release" >&2; exit 1; }
version="${version#v}"

tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT

# -L follows GitHub's 302 redirect for release assets; without it curl
# writes an empty file to -o and still exits 0 (-f only fails on 4xx/5xx).
curl -fsSL --max-time 120 -o "$tmp/remdesk-$version.tar.gz" \
  "https://github.com/$REPO/releases/download/v$version/remdesk-$version.tar.gz"
tar -xzf "$tmp/remdesk-$version.tar.gz" -C "$tmp"
( cd "$tmp/remdesk-$version" && sha256sum -c sha256sums.txt >/dev/null ) || {
  echo "install.sh: checksum verification failed" >&2
  exit 1
}

mkdir -p "$INSTALL_DIR" "$INSTALL_DIR/dist" "$BIN_DIR"
cp -- "$tmp/remdesk-$version/remdesk" "$INSTALL_DIR/remdesk"
cp -- "$tmp/remdesk-$version/VERSION" "$INSTALL_DIR/VERSION"
cp -- "$tmp/remdesk-$version/dist/remdesk-server-linux-amd64" "$INSTALL_DIR/dist/"
cp -- "$tmp/remdesk-$version/dist/remdesk-server-linux-arm64" "$INSTALL_DIR/dist/"
chmod 0755 "$INSTALL_DIR/remdesk" "$INSTALL_DIR/dist/"*

ln -sf -- "$INSTALL_DIR/remdesk" "$BIN_DIR/remdesk"
case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) echo "install.sh: warning: $BIN_DIR is not on your PATH" >&2 ;;
esac

echo "install.sh: remdesk $version installed to $INSTALL_DIR"

# Self-removal only when a real file exists (piped runs have no file to remove;
# $0 is the interpreter name there, which never matches a real file in cwd).
if [[ -f $0 ]]; then
  rm -f -- "$0"
fi
