#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/bin" "$TMP/dist"
: > "$TMP/dist/remdesk-server-linux-amd64"
# Marker payload: lets the harness observe which dist binary was uploaded —
# the transfer streams the file over ssh, so its path is not a command arg.
printf 'marker-tmp-dist-arm64\n' > "$TMP/dist/remdesk-server-linux-arm64"
chmod +x "$TMP/dist/remdesk-server-"*

# Sandbox the update config for every section: sections that run an installed
# copy (VERSION file present) reach update_check, and an unset config would
# make the non-TTY first-run branch write the developer's real
# ~/.config/remdesk/config. Exported before any launcher invocation.
export REMDSK_CONFIG="$TMP/cfg"

cat > "$TMP/bin/ssh" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$MOCK_LOG"
if [[ -n ${MOCK_SSH_FAIL:-} && $* == *"${MOCK_SSH_FAIL}"* ]]; then
  echo "ssh: connect to host ${MOCK_SSH_FAIL_HOST:-mockhost} port 22: Connection refused" >&2
  exit 255
fi
if [[ $1 == -N ]]; then
  if [[ -n ${MOCK_TUNNEL_FAIL:-} ]]; then
    echo "${MOCK_TUNNEL_MSG:-ssh: Bind returned error: Address already in use}" >&2
    exit 255
  fi
  if [[ -n ${MOCK_TUNNEL_SLEEP:-} ]]; then
    sleep "$MOCK_TUNNEL_SLEEP"
    exit 0
  fi
fi
case "$*" in
  *REMDSK_HOME=*|*REMDSK_ARCH=*)
    # Batch 1: remote HOME (only requested when the command asks for it) and
    # remote arch. Bare values, one marker per line.
    if [[ $* == *REMDSK_HOME=* ]]; then printf 'REMDSK_HOME=%s\n' /home/mock; fi
    if [[ $* == *REMDSK_ARCH=* ]]; then printf 'REMDSK_ARCH=%s\n' aarch64; fi ;;
  *REMDSK_VERSION=*|*REMDSK_SUM=*)
    # Batch 2: remote server version + checksum (what the remote
    # sha256sum|awk pipeline would print: a bare sum).
    printf 'REMDSK_VERSION=%s\nREMDSK_SUM=%s\n' 'remdesk-server 0.2.0' \
      "${MOCK_REMOTE_SUM:-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa}" ;;
  *" start"*) echo "SESSION ${MOCK_SID:-abc123} 6080" ;;
  *" status"*)
    if [[ -n ${MOCK_STALE:-} ]]; then
      echo "STATUS abc123 6080 ${MOCK_PERSIST:-true} stale=${MOCK_STALE}"
    else
      echo "STATUS abc123 6080 ${MOCK_PERSIST:-true}"
    fi ;;
  *" stop"*) echo stopped ;;
  *'cat >'*)
    if [[ -n ${MOCK_FAIL_UPLOAD:-} ]]; then exit 1; fi
    cat >>"$MOCK_LOG" ;;
  *) ;;
esac
exit 0
EOF
cat > "$TMP/bin/scp" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$MOCK_LOG"
[[ -z ${MOCK_FAIL_UPLOAD:-} ]] || exit 1
exit 0
EOF
cat > "$TMP/bin/xdg-open" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$MOCK_LOG"
EOF
cat > "$TMP/bin/curl" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$MOCK_LOG"
prev=""; out=""; loc=0
for a in "$@"; do
  [[ $prev == -o ]] && out=$a
  case $a in
    --location|-L) loc=1 ;;
    -[!-]?*) [[ ${a#-} == *L* ]] && loc=1 ;;
  esac
  prev=$a
done
if [[ ${MOCK_API_FAIL:-} == 1 ]]; then
  case $* in *releases/latest*) exit 22 ;; esac
fi
case $* in
  *releases/latest*) printf '{"tag_name": "%s"}\n' "${MOCK_LATEST_TAG:-v0.0.0}" ;;
  *releases/download/*)
    # GitHub answers asset URLs with a 302 and an empty body. curl without
    # -L writes nothing to -o and still exits 0 (-f only fails on 4xx/5xx),
    # so the extractor then chokes on a zero-byte "tarball". The stub must
    # reproduce that trap or the download bug slips through unnoticed.
    if (( loc )); then
      if [[ -n $out && -n ${MOCK_ASSET_DIR:-} ]]; then
        cp "$MOCK_ASSET_DIR/$(basename "$out")" "$out"
      fi
    else
      if [[ -n $out ]]; then : > "$out"; fi
    fi ;;
  *) if [[ -n $out && -n ${MOCK_ASSET_DIR:-} ]]; then
       cp "$MOCK_ASSET_DIR/$(basename "$out")" "$out"
     fi ;;
esac
EOF
cat > "$TMP/bin/sha256sum" <<'EOF'
#!/usr/bin/env bash
case "$1" in
  -c|--check) exec /usr/bin/sha256sum "$@" ;;
esac
printf '%s\n' 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb  local'
EOF
chmod +x "$TMP/bin/"*

export MOCK_LOG="$TMP/log"
export PATH="$TMP/bin:$PATH"
# Do not set REMDSK_SERVER_BIN: this harness must exercise remote-arch selection.

fail=0
check() { if ! grep -q -- "$1" "$MOCK_LOG"; then echo "MISSING: $1" >&2; fail=1; fi; }

# 1. remote arch drives binary selection and deployment
cp "$ROOT/remdesk" "$TMP/remdesk"
( cd "$TMP" && ./remdesk --resolution 800x600 --workdir /home/u --keep user@host -- xterm -e bash ) \
  >"$TMP/out1" 2>&1 || { echo "start failed"; cat "$TMP/out1"; fail=1; }
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk --resolution 800x600 --workdir /home/u --keep user@host -- xterm -e bash ) \
  >"$TMP/out2" 2>&1 || true
grep -q 'uname -m' "$MOCK_LOG" || { echo "remote arch not queried" >&2; fail=1; }
grep -q 'marker-tmp-dist-arm64' "$MOCK_LOG" || { echo "arm64 binary not selected" >&2; fail=1; }
grep -q -- '--keep' "$MOCK_LOG" || { echo "--keep not forwarded" >&2; fail=1; }
grep -q -- '-L' "$MOCK_LOG" || { echo "no SSH forward" >&2; fail=1; }
grep -q 'vnc.html' "$MOCK_LOG" || { echo "browser not opened" >&2; fail=1; }
grep -q 'mkdir -p' "$MOCK_LOG" || { echo "remote parent dir not created before upload" >&2; fail=1; }
if grep -q -- ' stop ' "$MOCK_LOG"; then echo "kept session was stopped" >&2; fail=1; fi

# 2a. reconnect to a persistent session: no stop, no upgrade needed
: > "$MOCK_LOG"
export MOCK_PERSIST=true
( cd "$TMP" && ./remdesk --session abc123 user@host ) >/dev/null 2>&1 || true
if grep -q -- ' stop ' "$MOCK_LOG"; then echo "persistent reconnect stopped the session" >&2; fail=1; fi
grep -q -- 'status' "$MOCK_LOG" || { echo "reconnect did not read status" >&2; fail=1; }
if grep -q -- ' persist ' "$MOCK_LOG"; then echo "persistent reconnect issued needless persist" >&2; fail=1; fi

# 2b. reconnect to a non-persistent session: the tunnel end stops it
: > "$MOCK_LOG"
export MOCK_PERSIST=false
( cd "$TMP" && ./remdesk --session abc123 user@host ) >/dev/null 2>&1 || true
grep -q -- ' stop ' "$MOCK_LOG" || { echo "non-persistent reconnect was not stopped" >&2; fail=1; }

# 2c. --keep on a reconnect upgrades a non-persistent session
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk --keep --session abc123 user@host ) >/dev/null 2>&1 || true
grep -q -- ' persist ' "$MOCK_LOG" || { echo "--keep reconnect did not upgrade persistence" >&2; fail=1; }
if grep -q -- ' stop ' "$MOCK_LOG"; then echo "upgraded reconnect was stopped" >&2; fail=1; fi
export MOCK_PERSIST=true

# 2d. A stale reconnect must fail clearly instead of tunneling to a dead
# session and claiming it is ready. The server reports staleness in the 5th
# STATUS field (F14); the launcher must parse and honor it (F4).
: > "$MOCK_LOG"
export MOCK_STALE=true
rc=0
out=$( cd "$TMP" && ./remdesk --session abc123 user@host 2>&1 ) || rc=$?
unset MOCK_STALE
if (( rc == 0 )); then echo "stale reconnect exited 0" >&2; fail=1; fi
if grep -q 'ready at' <<<"$out"; then echo "stale reconnect claimed the session ready" >&2; fail=1; fi
if ! grep -q 'abc123' <<<"$out"; then echo "stale reconnect did not name the session (got: $out)" >&2; fail=1; fi

# 3. shell metacharacters stay literal in the remote command
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk --workdir '/tmp/a b;touch pwned' user@host ) >/dev/null 2>&1 || true
if [ -e "$TMP/pwned" ] || [ -e pwned ]; then echo "workdir escaped into a shell" >&2; fail=1; fi
# remote_cmd uses printf %q, so the log contains a shell-escaped form; assert
# the payload is present but was not interpreted as a shell command.
grep -q 'pwned' "$MOCK_LOG" || { echo "workdir not passed verbatim" >&2; fail=1; }

# 4. bare host / ssh-config alias (no user@) is accepted
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk 192.168.107.93 ) >"$TMP/out4" 2>&1 || { echo "bare host failed"; cat "$TMP/out4"; fail=1; }
grep -q 'uname -m' "$MOCK_LOG" || { echo "bare host did not reach ssh" >&2; fail=1; }
grep -q '192.168.107.93' "$MOCK_LOG" || { echo "bare host target not used" >&2; fail=1; }

# 5. local help/version work without SSH
"$ROOT/remdesk" --version | grep -q remdesk || { echo "--version broken" >&2; fail=1; }
"$ROOT/remdesk" --help | grep -q -- '--keep' || { echo "--help broken" >&2; fail=1; }

# 5b. Safety net F10/F15: the usage text and README must document the real
# environment knobs and the list/status pruning side effect. RED before the
# fix: usage hides REMDSK_SERVER_BIN/REMDSK_STATE_DIR and neither surface
# mentions that list/status prune stale sessions.
"$ROOT/remdesk" --help >"$TMP/help5b" 2>&1
grep -q 'REMDSK_SERVER_BIN' "$TMP/help5b" || { echo "5b usage hides REMDSK_SERVER_BIN" >&2; fail=1; }
grep -q 'REMDSK_STATE_DIR' "$TMP/help5b" || { echo "5b usage hides REMDSK_STATE_DIR" >&2; fail=1; }
grep -qi 'prune' "$TMP/help5b" || { echo "5b usage does not mention the list/status pruning side effect" >&2; fail=1; }
grep -q 'REMDSK_SERVER_BIN' "$ROOT/README.md" || { echo "5b README hides REMDSK_SERVER_BIN" >&2; fail=1; }
grep -q 'REMDSK_STATE_DIR' "$ROOT/README.md" || { echo "5b README hides REMDSK_STATE_DIR" >&2; fail=1; }
grep -qi 'prune' "$ROOT/README.md" || { echo "5b README does not mention the list/status pruning side effect" >&2; fail=1; }

# 6. installed copy: symlink invocation resolves the real script dir
mkdir -p "$TMP/inst/dist" "$TMP/link"
cp "$ROOT/remdesk" "$TMP/inst/remdesk"
chmod +x "$TMP/inst/remdesk"
echo 9.8.7 > "$TMP/inst/VERSION"
: > "$TMP/inst/dist/remdesk-server-linux-amd64"
printf 'marker-inst-dist-arm64\n' > "$TMP/inst/dist/remdesk-server-linux-arm64"
chmod +x "$TMP/inst/dist/"*
ln -s "$TMP/inst/remdesk" "$TMP/link/remdesk"

"$TMP/link/remdesk" --version | grep -q '9.8.7' || { echo "symlinked --version did not read VERSION file" >&2; fail=1; }

: > "$MOCK_LOG"
( "$TMP/link/remdesk" user@host ) >"$TMP/out6" 2>&1 || { echo "symlinked session start failed"; cat "$TMP/out6"; fail=1; }
grep -q 'marker-inst-dist-arm64' "$MOCK_LOG" || { echo "symlinked run did not select the installed dist binary" >&2; fail=1; }

# 7. update check: config, prompt, env skip, hint, silence
export REMDSK_CONFIG="$TMP/cfg"
rm -f "$REMDSK_CONFIG"

mk_install() { # $1: target dir -> install-like tree with VERSION 1.0.0
  mkdir -p "$1/dist"
  cp "$ROOT/remdesk" "$1/remdesk"
  chmod +x "$1/remdesk"
  echo 1.0.0 > "$1/VERSION"
  : > "$1/dist/remdesk-server-linux-amd64"
  : > "$1/dist/remdesk-server-linux-arm64"
  chmod +x "$1/dist/"*
}
mk_install "$TMP/inst2"

# 7a. non-TTY first run writes AUTOUPDATE=yes without prompting
: > "$MOCK_LOG"
export MOCK_LATEST_TAG=v0.9.0
( cd "$TMP/inst2" && ./remdesk user@host ) >"$TMP/out7a" 2>&1 || { echo "7a session failed"; cat "$TMP/out7a"; fail=1; }
grep -q '^AUTOUPDATE=yes$' "$REMDSK_CONFIG" || { echo "7a config not written" >&2; fail=1; }
grep -q '0.9.0 available' "$TMP/out7a" && { echo "7a older tag produced a hint" >&2; fail=1; }

# 7b. AUTOUPDATE=no suppresses the API call
echo 'AUTOUPDATE=no' > "$REMDSK_CONFIG"
: > "$MOCK_LOG"
( cd "$TMP/inst2" && ./remdesk user@host ) >"$TMP/out7b" 2>&1 || { echo "7b session failed"; cat "$TMP/out7b"; fail=1; }
grep -q 'releases/latest' "$MOCK_LOG" && { echo "7b API called despite AUTOUPDATE=no" >&2; fail=1; }

# 7c. REMDSK_UPDATE_CHECK=0 skips the check even when enabled
echo 'AUTOUPDATE=yes' > "$REMDSK_CONFIG"
: > "$MOCK_LOG"
( cd "$TMP/inst2" && REMDSK_UPDATE_CHECK=0 ./remdesk user@host ) >"$TMP/out7c" 2>&1 || { echo "7c session failed"; cat "$TMP/out7c"; fail=1; }
grep -q 'releases/latest' "$MOCK_LOG" && { echo "7c API called despite REMDSK_UPDATE_CHECK=0" >&2; fail=1; }

# 7d. newer tag produces the hint line
: > "$MOCK_LOG"
export MOCK_LATEST_TAG=v2.0.0
rm -f "$TMP/update-check-cache"   # 7d: exercise a fresh fetch, not the TTL cache
( cd "$TMP/inst2" && ./remdesk user@host ) >"$TMP/out7d" 2>&1 || { echo "7d session failed"; cat "$TMP/out7d"; fail=1; }
grep -q '2.0.0 available' "$TMP/out7d" || { echo "7d hint not printed" >&2; fail=1; }

# 7e. API failure is silent and the session still starts
: > "$MOCK_LOG"
export MOCK_API_FAIL=1
rm -f "$TMP/update-check-cache"   # 7e: exercise the failed-fetch path, not the TTL cache
( cd "$TMP/inst2" && ./remdesk user@host ) >"$TMP/out7e" 2>&1 || { echo "7e session failed on API failure"; cat "$TMP/out7e"; fail=1; }
grep -q 'available' "$TMP/out7e" && { echo "7e hint printed on API failure" >&2; fail=1; }
unset MOCK_API_FAIL

# 7f. dev checkout (no VERSION file) never checks and never prompts
rm -f "$REMDSK_CONFIG"
mkdir -p "$TMP/devcheck/dist"
cp "$ROOT/remdesk" "$TMP/devcheck/remdesk"
chmod +x "$TMP/devcheck/remdesk"
: > "$TMP/devcheck/dist/remdesk-server-linux-amd64"
: > "$TMP/devcheck/dist/remdesk-server-linux-arm64"
chmod +x "$TMP/devcheck/dist/"*
: > "$MOCK_LOG"
( cd "$TMP/devcheck" && ./remdesk --resolution 800x600 user@host ) >"$TMP/out7f" 2>&1 || { echo "7f session failed"; cat "$TMP/out7f"; fail=1; }
grep -q 'releases/latest' "$MOCK_LOG" && { echo "7f dev checkout hit the API" >&2; fail=1; }
[ -f "$REMDSK_CONFIG" ] && { echo "7f dev checkout wrote a config" >&2; fail=1; }

# 7g. unwritable config dir: session survives, no shell error noise on stderr
mkdir -p "$TMP/ro"
chmod 555 "$TMP/ro"
( REMDSK_CONFIG="$TMP/ro/cfg" "$TMP/inst2/remdesk" --resolution 800x600 user@host ) >"$TMP/out7g" 2>"$TMP/err7g" || {
  echo "7g session failed with read-only config dir"; cat "$TMP/err7g"; fail=1; }
if grep -qE '(line|línea) [0-9]+' "$TMP/err7g"; then
  echo "7g shell error noise leaked to stderr" >&2; fail=1
fi
# Locale-independent belt: every stderr line must come from the launcher
# itself (the ssh/scp/xdg-open mocks write to $MOCK_LOG, not stderr).
if grep -qv '^remdesk: ' "$TMP/err7g"; then
  echo "7g unexpected non-remdesk stderr output" >&2; fail=1
fi
chmod 755 "$TMP/ro"

# 7h. update-check TTL cache: a fresh entry answers the next run without the
# API; an expired entry refetches; a skipped check never writes.
rm -f "$REMDSK_CONFIG" "$TMP/update-check-cache"
export MOCK_LATEST_TAG=v2.0.0
: > "$MOCK_LOG"
( cd "$TMP/inst2" && ./remdesk user@host ) >"$TMP/out7h1" 2>&1 || { echo "7h1 run failed"; cat "$TMP/out7h1"; fail=1; }
grep -q 'releases/latest' "$MOCK_LOG" || { echo "7h1 miss did not call the API" >&2; fail=1; }
[[ -f "$TMP/update-check-cache" ]] || { echo "7h1 cache not written" >&2; fail=1; }
grep -q '^tag=2.0.0$' "$TMP/update-check-cache" || { echo "7h1 cache tag wrong" >&2; fail=1; }
grep -q '^ts=[0-9]\+$' "$TMP/update-check-cache" || { echo "7h1 cache ts missing" >&2; fail=1; }
[[ $(stat -c %a "$TMP/update-check-cache" 2>/dev/null) == 600 ]] || { echo "7h1 cache not 0600" >&2; fail=1; }
grep -q '2.0.0 available' "$TMP/out7h1" || { echo "7h1 hint not printed" >&2; fail=1; }

: > "$MOCK_LOG"
( cd "$TMP/inst2" && ./remdesk user@host ) >"$TMP/out7h2" 2>&1 || { echo "7h2 run failed"; cat "$TMP/out7h2"; fail=1; }
if grep -q 'releases/latest' "$MOCK_LOG"; then echo "7h2 cache hit still called the API" >&2; fail=1; fi
grep -q '2.0.0 available' "$TMP/out7h2" || { echo "7h2 cache hit lost the hint" >&2; fail=1; }

# Guard: in a red state the cache may not exist; 7h1/7h2 already fail loudly
# then, so the no-op cannot mask anything.
sed -i 's/^ts=.*/ts=1/' "$TMP/update-check-cache" || true
: > "$MOCK_LOG"
( cd "$TMP/inst2" && ./remdesk user@host ) >"$TMP/out7h3" 2>&1 || { echo "7h3 run failed"; cat "$TMP/out7h3"; fail=1; }
grep -q 'releases/latest' "$MOCK_LOG" || { echo "7h3 expired cache did not refetch" >&2; fail=1; }

# 7h5. a future/clock-skewed ts must not pin the check: treat it as expired
# and refetch (otherwise a hand-edited or skewed cache suppresses the hint
# until manually deleted).
sed -i 's/^ts=.*/ts=99999999999/' "$TMP/update-check-cache" || true
: > "$MOCK_LOG"
( cd "$TMP/inst2" && ./remdesk user@host ) >"$TMP/out7h5" 2>&1 || { echo "7h5 run failed"; cat "$TMP/out7h5"; fail=1; }
grep -q 'releases/latest' "$MOCK_LOG" || { echo "7h5 future ts did not refetch" >&2; fail=1; }

echo 'AUTOUPDATE=no' > "$REMDSK_CONFIG"
rm -f "$TMP/update-check-cache"
: > "$MOCK_LOG"
( cd "$TMP/inst2" && ./remdesk user@host ) >"$TMP/out7h4" 2>&1 || { echo "7h4 run failed"; cat "$TMP/out7h4"; fail=1; }
if grep -q 'releases/latest' "$MOCK_LOG"; then echo "7h4 skipped check called the API" >&2; fail=1; fi
[ ! -f "$TMP/update-check-cache" ] || { echo "7h4 skipped check wrote a cache" >&2; fail=1; }
rm -f "$REMDSK_CONFIG" "$TMP/update-check-cache"

# 8. remdesk update
mk_release_fixture() { # $1: version, $2: good|bad -> echoes tarball path
  local dir="$TMP/fx-$1-$2"
  mkdir -p "$dir/remdesk-$1/dist"
  cp "$ROOT/remdesk" "$dir/remdesk-$1/remdesk"
  echo "$1" > "$dir/remdesk-$1/VERSION"
  : > "$dir/remdesk-$1/dist/remdesk-server-linux-amd64"
  : > "$dir/remdesk-$1/dist/remdesk-server-linux-arm64"
  chmod +x "$dir/remdesk-$1/remdesk" "$dir/remdesk-$1/dist/"*
  ( cd "$dir/remdesk-$1" && /usr/bin/sha256sum remdesk VERSION dist/* > sha256sums.txt )
  if [[ $2 == bad ]]; then
    sed -i 's/^[0-9a-f][0-9a-f]*/00000000/' "$dir/remdesk-$1/sha256sums.txt"
  fi
  tar -czf "$dir/remdesk-$1.tar.gz" -C "$dir" "remdesk-$1"
  printf '%s\n' "$dir/remdesk-$1.tar.gz"
}

# 8a. happy path: files replaced, VERSION updated, config preserved
echo 'AUTOUPDATE=yes' > "$REMDSK_CONFIG"
mkdir -p "$TMP/upd/dist" "$TMP/assets"
cp "$ROOT/remdesk" "$TMP/upd/remdesk"
chmod +x "$TMP/upd/remdesk"
echo 1.0.0 > "$TMP/upd/VERSION"
: > "$TMP/upd/dist/remdesk-server-linux-amd64"
: > "$TMP/upd/dist/remdesk-server-linux-arm64"
chmod +x "$TMP/upd/dist/"*
good_tar="$(mk_release_fixture 2.0.0 good)"
export MOCK_LATEST_TAG=v2.0.0 MOCK_ASSET_DIR="$TMP/assets"
cp "$good_tar" "$TMP/assets/"
( "$TMP/upd/remdesk" update ) >"$TMP/out8a" 2>&1 || { echo "8a update failed"; cat "$TMP/out8a"; fail=1; }
grep -q 'updated to 2.0.0' "$TMP/out8a" || { echo "8a no updated message" >&2; fail=1; }
grep -q '^2.0.0$' "$TMP/upd/VERSION" || { echo "8a VERSION not updated" >&2; fail=1; }
grep -q '^AUTOUPDATE=yes$' "$REMDSK_CONFIG" || { echo "8a config not preserved" >&2; fail=1; }

# 8b. already up to date
( "$TMP/upd/remdesk" update ) >"$TMP/out8b" 2>&1 || { echo "8b update failed"; cat "$TMP/out8b"; fail=1; }
grep -q 'already up to date (2.0.0)' "$TMP/out8b" || { echo "8b message wrong" >&2; fail=1; }

# 8c. checksum mismatch: install untouched, nonzero exit
mkdir -p "$TMP/upd2/dist"
cp "$ROOT/remdesk" "$TMP/upd2/remdesk"
chmod +x "$TMP/upd2/remdesk"
echo 1.0.0 > "$TMP/upd2/VERSION"
: > "$TMP/upd2/dist/remdesk-server-linux-amd64"
: > "$TMP/upd2/dist/remdesk-server-linux-arm64"
chmod +x "$TMP/upd2/dist/"*
bad_tar="$(mk_release_fixture 3.0.0 bad)"
export MOCK_LATEST_TAG=v3.0.0
cp "$bad_tar" "$TMP/assets/"
( "$TMP/upd2/remdesk" update ) >"$TMP/out8c" 2>&1 && { echo "8c update succeeded despite bad checksums" >&2; fail=1; }
grep -q '^1.0.0$' "$TMP/upd2/VERSION" || { echo "8c VERSION was modified" >&2; fail=1; }

# 8d. dev checkout refuses
( "$ROOT/remdesk" update ) >"$TMP/out8d" 2>&1 && { echo "8d update succeeded on dev checkout" >&2; fail=1; }
grep -q 'not an installed copy' "$TMP/out8d" || { echo "8d refusal message wrong" >&2; fail=1; }

# 8e. failure mid-swap (cp fails) leaves no .remdesk-update.* stage dir behind
mkdir -p "$TMP/upd3/dist"
cp "$ROOT/remdesk" "$TMP/upd3/remdesk"
chmod +x "$TMP/upd3/remdesk"
echo 1.0.0 > "$TMP/upd3/VERSION"
: > "$TMP/upd3/dist/remdesk-server-linux-amd64"
: > "$TMP/upd3/dist/remdesk-server-linux-arm64"
chmod +x "$TMP/upd3/dist/"*
export MOCK_LATEST_TAG=v4.0.0
cp "$(mk_release_fixture 4.0.0 good)" "$TMP/assets/"
cat > "$TMP/bin/cp" <<'EOF'
#!/usr/bin/env bash
for a in "$@"; do
  case "$a" in *.remdesk-update.*) exit 1 ;; esac
done
exec /usr/bin/cp "$@"
EOF
chmod +x "$TMP/bin/cp"
( "$TMP/upd3/remdesk" update ) >"$TMP/out8e" 2>&1 || true
rm -f "$TMP/bin/cp"
if ls "$TMP/upd3"/.remdesk-update.[0-9]* >/dev/null 2>&1; then
  echo "8e stage dir leaked after mid-swap failure" >&2; fail=1
fi

# 8e2. install path containing a single quote: the EXIT trap must stay
# syntactically valid — an unbalanced quote breaks the trap and skips
# cleanup entirely. Locale-independent check: stderr must be exactly the
# one remdesk message (a broken trap appends a bash parse error).
quote_dir="$TMP/o'brien"
mk_install "$quote_dir"
cat > "$TMP/bin/tar" <<'EOF'
#!/usr/bin/env bash
exit 2
EOF
chmod +x "$TMP/bin/tar"
( "$quote_dir/remdesk" update ) >"$TMP/out8e2" 2>"$TMP/err8e2" || true
rm -f "$TMP/bin/tar"
if [[ "$(wc -l <"$TMP/err8e2")" != 1 ]] || ! grep -qx 'remdesk: extract failed' "$TMP/err8e2"; then
  echo "8e2 broken EXIT trap or extra stderr on quoted install path" >&2; fail=1
fi
if ls "$quote_dir"/.remdesk-update.[0-9]* >/dev/null 2>&1; then
  echo "8e2 stage dir leaked on quoted install path" >&2; fail=1
fi

# 8f. concurrent update refuses while another run holds the lock
flock -x "$TMP/upd2/.remdesk-update.lock" -c 'sleep 3' &
lock_pid=$!
sleep 0.3
( "$TMP/upd2/remdesk" update ) >"$TMP/out8f" 2>&1 && { echo "8f update succeeded despite held lock" >&2; fail=1; }
grep -q 'another update' "$TMP/out8f" || { echo "8f lock refusal message wrong" >&2; cat "$TMP/out8f"; fail=1; }
wait "$lock_pid" 2>/dev/null || true
# lock released: the same update now proceeds — the 4.0.0 fixture in
# $TMP/assets is good, so this run actually upgrades upd2 to 4.0.0; what
# matters is that the lock refusal is gone.
( "$TMP/upd2/remdesk" update ) >"$TMP/out8f2" 2>&1 || true
grep -q 'another update' "$TMP/out8f2" && { echo "8f lock not released after holder exited" >&2; fail=1; }

# 9. install.sh
# 9a. run as a file: installs, symlinks, removes itself
fake_home="$TMP/home"
mkdir -p "$fake_home"
inst_tar="$(mk_release_fixture 5.5.5 good)"
mkdir -p "$TMP/assets2"
cp "$inst_tar" "$TMP/assets2/"
cp "$ROOT/install.sh" "$TMP/install-copy.sh"
chmod +x "$TMP/install-copy.sh"
( cd "$TMP" && HOME="$fake_home" MOCK_ASSET_DIR="$TMP/assets2" INSTALL_VERSION=v5.5.5 \
    ./install-copy.sh ) >"$TMP/out9a" 2>&1 || { echo "9a install failed"; cat "$TMP/out9a"; fail=1; }
[ -x "$fake_home/.local/share/remdesk/remdesk" ] || { echo "9a launcher not installed" >&2; fail=1; }
[ -f "$fake_home/.local/share/remdesk/VERSION" ] || { echo "9a VERSION not installed" >&2; fail=1; }
[ -x "$fake_home/.local/share/remdesk/dist/remdesk-server-linux-amd64" ] || { echo "9a amd64 binary not installed" >&2; fail=1; }
[ -x "$fake_home/.local/share/remdesk/dist/remdesk-server-linux-arm64" ] || { echo "9a arm64 binary not installed" >&2; fail=1; }
[[ "$(readlink "$fake_home/.local/bin/remdesk")" == "$fake_home/.local/share/remdesk/remdesk" ]] || { echo "9a symlink wrong" >&2; fail=1; }
[ -f "$TMP/install-copy.sh" ] && { echo "9a install.sh did not remove itself" >&2; fail=1; }
grep -q '5.5.5 installed' "$TMP/out9a" || { echo "9a success message missing" >&2; fail=1; }

# 9b. piped run: no self-removal target exists; install still works
cp "$ROOT/install.sh" "$TMP/install-pipe.sh"
( cd "$TMP" && HOME="$fake_home" MOCK_ASSET_DIR="$TMP/assets2" INSTALL_VERSION=v5.5.5 \
    bash < "$TMP/install-pipe.sh" ) >"$TMP/out9b" 2>&1 || { echo "9b piped install failed"; cat "$TMP/out9b"; fail=1; }
[ -f "$TMP/install-pipe.sh" ] || { echo "9b piped run deleted an unrelated file" >&2; fail=1; }
grep -q '5.5.5 installed' "$TMP/out9b" || { echo "9b success message missing" >&2; fail=1; }

# 9c. checksum mismatch: install refused, nothing placed, script kept
bad_inst_tar="$(mk_release_fixture 6.6.6 bad)"
mkdir -p "$TMP/assets3"
cp "$bad_inst_tar" "$TMP/assets3/"
cp "$ROOT/install.sh" "$TMP/install-bad.sh"
chmod +x "$TMP/install-bad.sh"
( cd "$TMP" && HOME="$TMP/home-bad" MOCK_ASSET_DIR="$TMP/assets3" INSTALL_VERSION=v6.6.6 \
    ./install-bad.sh ) >"$TMP/out9c" 2>&1 && { echo "9c install succeeded despite bad checksums" >&2; fail=1; }
grep -q 'checksum verification failed' "$TMP/out9c" || { echo "9c failure message wrong" >&2; fail=1; }
[ -e "$TMP/home-bad/.local/share/remdesk/remdesk" ] && { echo "9c files were placed despite failed verification" >&2; fail=1; }
[ -f "$TMP/install-bad.sh" ] || { echo "9c install.sh removed itself on failure" >&2; fail=1; }

# 10. make release-package produces the spec layout with valid checksums
cd "$ROOT"
mkdir -p dist   # harness must work on a clean checkout with no dist/ yet
fake_dist=0
for a in amd64 arm64; do
  if [[ ! -f dist/remdesk-server-linux-$a ]]; then
    : > "dist/remdesk-server-linux-$a"
    fake_dist=1
  fi
done
make_paths_clean="${PATH#"$TMP/bin:"}"
PATH="$make_paths_clean" make release-package VERSION=0.0.1 >/dev/null 2>&1 || { echo "10 release-package failed" >&2; fail=1; }
# Invalid VERSION shapes must be rejected before any dist/ side effects.
for bad_version in 1abc latest 1.2; do
  PATH="$make_paths_clean" make release-package VERSION="$bad_version" >/dev/null 2>&1 \
    && { echo "10 accepted invalid VERSION: $bad_version" >&2; fail=1; }
done
# Capture the listing once: `tar | grep -q` races under pipefail (grep exits
# on first match, tar gets SIGPIPE writing the rest, pipeline reads as failure).
rel_listing="$(tar -tzf dist/remdesk-0.0.1.tar.gz)"
for entry in \
  install.sh \
  remdesk-0.0.1/remdesk \
  remdesk-0.0.1/VERSION \
  remdesk-0.0.1/sha256sums.txt \
  remdesk-0.0.1/dist/remdesk-server-linux-amd64 \
  remdesk-0.0.1/dist/remdesk-server-linux-arm64
do
  grep -qxF -- "$entry" <<<"$rel_listing" || { echo "10 missing from tarball: $entry" >&2; fail=1; }
done
extract_dir="$TMP/relcheck"
mkdir -p "$extract_dir"
tar -xzf dist/remdesk-0.0.1.tar.gz -C "$extract_dir"
( cd "$extract_dir/remdesk-0.0.1" && /usr/bin/sha256sum -c sha256sums.txt >/dev/null ) \
  || { echo "10 tarball checksums invalid" >&2; fail=1; }
grep -q '^0.0.1$' "$extract_dir/remdesk-0.0.1/VERSION" || { echo "10 VERSION content wrong" >&2; fail=1; }
rm -rf "$extract_dir"
if [[ $fake_dist == 1 ]]; then
  rm -f dist/remdesk-server-linux-amd64 dist/remdesk-server-linux-arm64
fi

# 11. release workflow: tag-triggered package build + direct publish
wf=".github/workflows/release.yml"
[[ -f $wf ]] || { echo "11 missing $wf" >&2; fail=1; }
if [[ -f $wf ]]; then
  grep -q "v\[0-9\]\*\.\[0-9\]\*\.\[0-9\]\*" "$wf" || { echo "11 no vX.Y.Z tag trigger" >&2; fail=1; }
  grep -q 'workflow_dispatch' "$wf" || { echo "11 no manual dispatch" >&2; fail=1; }
  grep -q 'make release VERSION=' "$wf" || { echo "11 workflow does not call make release" >&2; fail=1; }
  grep -q 'gh release create' "$wf" || { echo "11 workflow does not create a GitHub release" >&2; fail=1; }
  grep -q -- '--generate-notes' "$wf" || { echo "11 release lacks generated notes" >&2; fail=1; }
  grep -q -- '--draft' "$wf" && { echo "11 release must publish directly, not draft" >&2; fail=1; }
  grep -q 'contents: write' "$wf" || { echo "11 publish job lacks contents: write" >&2; fail=1; }
  grep -q 'actions/checkout' "$wf" || { echo "11 workflow does not check out the repo" >&2; fail=1; }
fi

# 12. Safety net: a successful run completes the upload with a chmod on the
# server path (mechanism-neutral: any transfer command must be followed).
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk user@host ) >/dev/null 2>&1 || { echo "12 session failed" >&2; fail=1; }
grep -qF 'chmod +x /home/mock/.remdesk/remdesk-server' "$MOCK_LOG" || { echo "12 chmod did not follow the upload" >&2; fail=1; }

# 13. Safety net: a failed remote transfer aborts the run with the upload
# failure message and a nonzero exit. The failure injection is mechanism-
# specific (the mock decides which command fails); the assertion is not.
: > "$MOCK_LOG"
export MOCK_FAIL_UPLOAD=1
rc=0
out=$( cd "$TMP" && ./remdesk user@host 2>&1 ) || rc=$?
unset MOCK_FAIL_UPLOAD
if (( rc == 0 )); then echo "13 failed upload exited 0" >&2; fail=1; fi
grep -q 'upload failed' <<<"$out" || { echo "13 failure message missing (got: $out)" >&2; fail=1; }

# 14. Safety net: when the remote checksum equals the local one, the upload
# branch is skipped entirely (no mkdir, no chmod) — the checksum gate holds.
: > "$MOCK_LOG"
probe_sum="$(sha256sum probe 2>/dev/null | awk '{print $1}')"
export MOCK_REMOTE_SUM="$probe_sum"
( cd "$TMP" && ./remdesk user@host ) >/dev/null 2>&1 || { echo "14 session failed" >&2; fail=1; }
unset MOCK_REMOTE_SUM
if grep -q 'mkdir -p' "$MOCK_LOG"; then echo "14 upload branch ran despite matching checksums" >&2; fail=1; fi
if grep -q 'chmod +x' "$MOCK_LOG"; then echo "14 chmod ran despite matching checksums" >&2; fail=1; fi

# 14b. A remote path containing a backslash makes GNU sha256sum prefix its
# output line with '\' (coreutils escaping). Left unstripped, the sum never
# matches the local one and every run re-uploads forever.
: > "$MOCK_LOG"
probe_sum="$(sha256sum probe 2>/dev/null | awk '{print $1}')"
export MOCK_REMOTE_SUM="\\$probe_sum"
( cd "$TMP" && ./remdesk user@host ) >/dev/null 2>&1 || { echo "14b session failed" >&2; fail=1; }
unset MOCK_REMOTE_SUM
if grep -q 'mkdir -p' "$MOCK_LOG"; then echo "14b backslash-escaped sum forced a re-upload" >&2; fail=1; fi
if grep -q 'chmod +x' "$MOCK_LOG"; then echo "14b chmod ran despite matching (escaped) checksums" >&2; fail=1; fi

# 15. Server-path handling: whatever --server-path contains, the value may
# reach remote commands only in shell-escaped form; the raw input string
# must never appear in a remote command.
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk --server-path '/tmp/srv;bin' user@host ) >/dev/null 2>&1 || true
if grep -qF '/tmp/srv;bin' "$MOCK_LOG"; then
  echo "15 raw server-path form reached a remote command" >&2; fail=1
fi
grep -qF '/tmp/srv\;bin' "$MOCK_LOG" || { echo "15 escaped server-path form absent from remote commands" >&2; fail=1; }

# 16. An SSH failure before session start must not be silent. Verified bug:
# `./remdesk stop <unreachable-host>` exited 255 with zero output — an
# unguarded probe pipeline under set -euo pipefail plus 2>/dev/null.
: > "$MOCK_LOG"
export MOCK_SSH_FAIL='REMDSK_HOME=' MOCK_SSH_FAIL_HOST=deadhost
rc=0
out=$( cd "$TMP" && ./remdesk stop --session abc123 user@deadhost 2>&1 ) || rc=$?
unset MOCK_SSH_FAIL MOCK_SSH_FAIL_HOST
if (( rc == 0 )); then echo "16 ssh failure exited 0" >&2; fail=1; fi
if [[ -z ${out// } ]]; then echo "16 ssh failure was silent" >&2; fail=1; fi
grep -q 'deadhost' <<<"$out" || { echo "16 target not named (got: $out)" >&2; fail=1; }
grep -q 'Connection refused' <<<"$out" || { echo "16 ssh cause not surfaced (got: $out)" >&2; fail=1; }

# 17. The batch-1 probe (HOME+arch) surfaces the ssh cause, not just "cannot
# query". MOCK_SSH_FAIL='uname -m' matches the batched command.
: > "$MOCK_LOG"
export MOCK_SSH_FAIL='uname -m'
rc=0
out=$( cd "$TMP" && ./remdesk user@host 2>&1 ) || rc=$?
unset MOCK_SSH_FAIL
if (( rc == 0 )); then echo "17 arch-probe failure exited 0" >&2; fail=1; fi
grep -q 'cannot query remote host' <<<"$out" || { echo "17 message missing (got: $out)" >&2; fail=1; }
grep -q 'Connection refused' <<<"$out" || { echo "17 cause not surfaced (got: $out)" >&2; fail=1; }

# 18. The batch-2 probe (version+checksum) surfaces the ssh cause too.
# MOCK_SSH_FAIL='sha256sum' matches the batched command.
: > "$MOCK_LOG"
export MOCK_SSH_FAIL='sha256sum'
rc=0
out=$( cd "$TMP" && ./remdesk user@host 2>&1 ) || rc=$?
unset MOCK_SSH_FAIL
if (( rc == 0 )); then echo "18 checksum-probe failure exited 0" >&2; fail=1; fi
grep -q 'cannot query remote server state' <<<"$out" || { echo "18 message missing (got: $out)" >&2; fail=1; }
grep -q 'Connection refused' <<<"$out" || { echo "18 cause not surfaced (got: $out)" >&2; fail=1; }

# 19. A tunnel that dies with a bind error names the local port and the
# --local-port escape hatch instead of leaving a dead tab and silence.
: > "$MOCK_LOG"
export MOCK_TUNNEL_FAIL=1
rc=0
out=$( cd "$TMP" && ./remdesk user@host 2>&1 ) || rc=$?
unset MOCK_TUNNEL_FAIL
if (( rc == 0 )); then echo "19 dead tunnel exited 0" >&2; fail=1; fi
if [[ -z ${out// } ]]; then echo "19 dead tunnel was silent" >&2; fail=1; fi
grep -q 'could not be forwarded' <<<"$out" || { echo "19 missing forward-failure line (got: $out)" >&2; fail=1; }
grep -q -- '--local-port' <<<"$out" || { echo "19 missing --local-port hint (got: $out)" >&2; fail=1; }

# 20. A tunnel that dies without a bind error still explains itself.
: > "$MOCK_LOG"
export MOCK_TUNNEL_FAIL=1 MOCK_TUNNEL_MSG='ssh: Connection reset by peer'
rc=0
out=$( cd "$TMP" && ./remdesk user@host 2>&1 ) || rc=$?
unset MOCK_TUNNEL_FAIL MOCK_TUNNEL_MSG
if (( rc == 0 )); then echo "20 dead tunnel exited 0" >&2; fail=1; fi
grep -q 'SSH tunnel to user@host ended' <<<"$out" || { echo "20 missing tunnel-ended line (got: $out)" >&2; fail=1; }
grep -q 'Connection reset by peer' <<<"$out" || { echo "20 cause not surfaced (got: $out)" >&2; fail=1; }

# 21. Ctrl-C on a healthy tunnel stays quiet and still stops a non-persistent
# session: the INT trap must not trigger the tunnel-death diagnostic.
: > "$MOCK_LOG"
export MOCK_TUNNEL_SLEEP=3
# `trap - INT` resets SIGINT to default in the subshell: async jobs in a
# non-interactive shell ignore INT on entry (POSIX), and ignored-on-entry
# signals can't be trapped, so without this reset the kill never lands.
( trap - INT; cd "$TMP" && exec ./remdesk user@host ) >"$TMP/out21" 2>&1 &
lp=$!
# 1s margin: the probes are instant mocks, but a loaded CI box must still
# have the launcher parked in `wait` before the signal lands.
sleep 1
kill -INT "$lp"
rc=0
wait "$lp" 2>/dev/null || rc=$?
unset MOCK_TUNNEL_SLEEP
if grep -qE 'forwarded|ended' "$TMP/out21"; then echo "21 Ctrl-C printed a tunnel message" >&2; fail=1; fi
grep -q -- ' stop ' "$MOCK_LOG" || { echo "21 Ctrl-C did not stop the session" >&2; fail=1; }
if (( rc == 0 )); then echo "21 Ctrl-C exited 0" >&2; fail=1; fi

# 22. The launcher preflights its own tools: a missing ssh must produce a
# friendly message, not a raw command-not-found deep in the run. Invoke via
# "$BASH" (absolute path), NOT `bash`: bash applies a leading PATH= assignment
# BEFORE looking up the command name, so `PATH=... bash ...` dies with 127
# before the launcher starts; an absolute path skips the PATH lookup entirely.
# The launcher itself then runs with the restricted PATH the child sees.
mkdir -p "$TMP/min1" "$TMP/min2"
ln -s "$(command -v dirname)" "$TMP/min1/dirname"
ln -s "$(command -v dirname)" "$TMP/min2/dirname"
ln -s "$TMP/bin/ssh" "$TMP/min2/ssh"
rc=0
out=$( PATH="$TMP/min1" "$BASH" "$ROOT/remdesk" user@host 2>&1 ) || rc=$?
if (( rc == 0 )); then echo "22 missing-tool run exited 0" >&2; fail=1; fi
grep -q 'missing required tool: ssh' <<<"$out" || { echo "22 preflight message missing (got: $out)" >&2; fail=1; }
rc=0
out=$( PATH="$TMP/min2" "$BASH" "$ROOT/remdesk" user@host 2>&1 ) || rc=$?
if (( rc == 0 )); then echo "22b missing sha256sum run exited 0" >&2; fail=1; fi
grep -q 'missing required tool: sha256sum' <<<"$out" || { echo "22b message missing (got: $out)" >&2; fail=1; }

# 23. exec passthrough: the app argv reaches the remote server verbatim, and
# the missing pieces are refused with clear messages. remote_cmd joins the
# %q-escaped words with plain spaces, and nothing in this command line needs
# escaping (verified: path words, --, -e are all %q-safe), so the log carries
# plain forms — grep patterns must NOT carry literal backslashes (single
# quotes keep them, and -F matches them literally).
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk exec --session abc123 user@host -- xterm -e bash ) >/dev/null 2>&1 \
  || { echo "23 exec failed" >&2; fail=1; }
grep -qF 'exec abc123' "$MOCK_LOG" || { echo "23 exec verb not forwarded (got: $(cat "$MOCK_LOG"))" >&2; fail=1; }
grep -qF 'xterm -e bash' "$MOCK_LOG" || { echo "23 app argv not forwarded verbatim (got: $(cat "$MOCK_LOG"))" >&2; fail=1; }
rc=0
out=$( cd "$TMP" && ./remdesk exec user@host -- xterm 2>&1 ) || rc=$?
if (( rc == 0 )); then echo "23 exec without --session exited 0" >&2; fail=1; fi
grep -q 'exec needs --session ID' <<<"$out" || { echo "23 missing --session refusal (got: $out)" >&2; fail=1; }
rc=0
out=$( cd "$TMP" && ./remdesk exec --session abc123 user@host 2>&1 ) || rc=$?
if (( rc == 0 )); then echo "23 exec without app exited 0" >&2; fail=1; fi
grep -q 'needs an application command' <<<"$out" || { echo "23 missing app refusal (got: $out)" >&2; fail=1; }
"$ROOT/remdesk" --help | grep -q 'remdesk exec' || { echo "23 usage lacks exec" >&2; fail=1; }

# 24. list flag forwarding: --full/--machine ride through to the server for
# the list verb only, and conflicting/out-of-place uses are refused.
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk list --full user@host ) >/dev/null 2>&1 \
  || { echo "24 list --full failed" >&2; fail=1; }
grep -qF 'list --full' "$MOCK_LOG" || { echo "24 --full not forwarded (got: $(cat "$MOCK_LOG"))" >&2; fail=1; }
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk list user@host ) >/dev/null 2>&1 \
  || { echo "24 plain list failed" >&2; fail=1; }
grep -qF 'list' "$MOCK_LOG" && ! grep -qF -- '--full' "$MOCK_LOG" \
  || { echo "24 plain list must not carry --full (got: $(cat "$MOCK_LOG"))" >&2; fail=1; }
rc=0
out=$( cd "$TMP" && ./remdesk list --full --machine user@host 2>&1 ) || rc=$?
if (( rc == 0 )); then echo "24 conflicting flags exited 0" >&2; fail=1; fi
grep -q 'mutually exclusive' <<<"$out" || { echo "24 conflict refusal (got: $out)" >&2; fail=1; }
rc=0
out=$( cd "$TMP" && ./remdesk status --full user@host 2>&1 ) || rc=$?
if (( rc == 0 )); then echo "24 status --full exited 0" >&2; fail=1; fi
grep -q 'applies only to' <<<"$out" || { echo "24 out-of-place flag refusal (got: $out)" >&2; fail=1; }

# 25. one-command stop: with no --session the launcher no longer refuses
# locally; it forwards a bare `stop` and lets the server decide (sole live
# session stops, several list, none errors). With --session the old path is
# unchanged.
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk stop user@host ) >/dev/null 2>&1 \
  || { echo "25 bare stop failed" >&2; fail=1; }
grep -qE 'remdesk-server stop( |$)' "$MOCK_LOG" \
  || { echo "25 bare stop not forwarded (got: $(cat "$MOCK_LOG"))" >&2; fail=1; }
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk stop --session abc123 user@host ) >/dev/null 2>&1 \
  || { echo "25 stop --session failed" >&2; fail=1; }
grep -qF 'stop abc123' "$MOCK_LOG" || { echo "25 stop --session not forwarded (got: $(cat "$MOCK_LOG"))" >&2; fail=1; }

# 26. reconnect ignore-warnings: --workdir/--resolution alongside --session
# warn on stderr, but the reconnect proceeds (exit 0, mock status is live).
rc=0
out=$( cd "$TMP" && ./remdesk --session abc123 --workdir /home/u user@host 2>&1 ) || rc=$?
(( rc == 0 )) || { echo "26 reconnect with --workdir failed (rc=$rc, got: $out)" >&2; fail=1; }
grep -q 'ignored when reconnecting' <<<"$out" || { echo "26 workdir warning missing (got: $out)" >&2; fail=1; }
rc=0
out=$( cd "$TMP" && ./remdesk --resolution 800x600 --session abc123 user@host 2>&1 ) || rc=$?
(( rc == 0 )) || { echo "26 reconnect with --resolution failed (rc=$rc, got: $out)" >&2; fail=1; }
grep -q 'ignored when reconnecting' <<<"$out" || { echo "26 resolution warning missing (got: $out)" >&2; fail=1; }
rc=0
out=$( cd "$TMP" && ./remdesk --session abc123 user@host 2>&1 ) || rc=$?
(( rc == 0 )) || { echo "26 plain reconnect failed (rc=$rc, got: $out)" >&2; fail=1; }
! grep -q 'ignored when reconnecting' <<<"$out" || { echo "26 plain reconnect must not warn (got: $out)" >&2; fail=1; }

# 27. Probe batching: HOME/arch ride ONE marker-separated ssh call and
# version/sum ride ONE — co-location, not just marker presence: a split
# back into single-shot probes would carry the markers on separate log
# lines and must fail here.
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk user@host ) >"$TMP/out27" 2>&1 || { echo "27 run failed"; cat "$TMP/out27"; fail=1; }
cnt() { grep -cF "$1" "$MOCK_LOG" || true; }
both() { { grep -F "$1" "$MOCK_LOG" || true; } | grep -cF "$2" || true; }
[[ "$(cnt 'REMDSK_HOME=')" == 1 && "$(cnt 'REMDSK_ARCH=')" == 1 \
   && "$(both 'REMDSK_HOME=' 'REMDSK_ARCH=')" == 1 ]] \
  || { echo "27 batch 1 is not a single co-located ssh call" >&2; fail=1; }
[[ "$(cnt 'REMDSK_VERSION=')" == 1 && "$(cnt 'REMDSK_SUM=')" == 1 \
   && "$(both 'REMDSK_VERSION=' 'REMDSK_SUM=')" == 1 ]] \
  || { echo "27 batch 2 is not a single co-located ssh call" >&2; fail=1; }

# 28. Launch phase lines: every phase marks itself on stderr, in order; the
# reconnect path says reconnecting instead of starting.
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk user@host ) >"$TMP/out28" 2>"$TMP/err28" || { echo "28 run failed"; cat "$TMP/err28"; fail=1; }
# The launch path announces on stderr only; stdout stays empty (the
# SESSION/STATUS/list stdout contracts belong to those subcommands alone).
[[ ! -s $TMP/out28 ]] || { echo "28 launch wrote to stdout: $(cat "$TMP/out28")" >&2; fail=1; }
prev=0
for p in 'connecting to user@host...' 'checking remote host...' \
         'uploading remdesk-server to user@host' 'starting session...' \
         'establishing SSH tunnel...' 'opening browser...' \
         'session abc123 ready at'; do
  idx="$(grep -n -m1 -F "remdesk: $p" "$TMP/err28" | cut -d: -f1)" || idx=""
  [[ -n $idx ]] || { echo "28 phase missing: $p" >&2; fail=1; continue; }
  (( idx > prev )) || { echo "28 phases out of order: $p" >&2; fail=1; }
  prev=$idx
done

export MOCK_PERSIST=true
: > "$MOCK_LOG"
( cd "$TMP" && ./remdesk --session abc123 user@host ) >"$TMP/out28b" 2>"$TMP/err28b" || true
[[ ! -s $TMP/out28b ]] || { echo "28 reconnect wrote to stdout: $(cat "$TMP/out28b")" >&2; fail=1; }
unset MOCK_PERSIST
grep -q 'remdesk: reconnecting to session abc123...' "$TMP/err28b" \
  || { echo "28 reconnect phase missing" >&2; fail=1; }
if grep -q 'remdesk: starting session...' "$TMP/err28b"; then
  echo "28 reconnect claimed starting session" >&2; fail=1
fi

# 29. Tunnel record: a live launch records the session URL under the
# local state dir; `remdesk url` reprints it (URL on stdout only, the
# chosen session named on stderr) and the record is removed when the
# launcher exits. MOCK_TUNNEL_SLEEP keeps the mock tunnel (and thus the
# launcher) alive long enough to inspect.
home_url="$TMP/home-url"
mkdir -p "$home_url"
tunnels="$home_url/.local/state/remdesk/tunnels"
export MOCK_TUNNEL_SLEEP=4
( cd "$TMP" && HOME="$home_url" ./remdesk --local-port 15080 user@host ) >"$TMP/out29" 2>"$TMP/err29" &
lp=$!
rec=""
for _ in {1..100}; do
  rec="$(find "$tunnels" -maxdepth 1 -name 'abc123.*' -print -quit 2>/dev/null || true)"
  [[ -n $rec ]] && break
  sleep 0.1
done
[[ -n $rec ]] || { echo "29 no tunnel record appeared under $tunnels" >&2; fail=1; }
if [[ -n $rec ]]; then
  recpid="${rec##*.}"
  [[ $rec == "$tunnels/abc123."* && $recpid =~ ^[0-9]+$ ]] \
    || { echo "29 record name wrong: $rec" >&2; fail=1; }
  kill -0 "$recpid" 2>/dev/null \
    || { echo "29 record pid is not the live launcher pid: $recpid" >&2; fail=1; }
  grep -q '^target=user@host$' "$rec" || { echo "29 record target wrong" >&2; fail=1; }
  grep -q '^port=15080$' "$rec" || { echo "29 record port wrong" >&2; fail=1; }
  grep -q '^url=http://127.0.0.1:15080/vnc.html' "$rec" || { echo "29 record url wrong" >&2; fail=1; }
  # A plain launch must emit view_only=false explicitly: noVNC persists the
  # setting when the user toggles it in the UI, and an absent parameter lets
  # that persisted state leak into this (interactive) session.
  grep -q '^url=.*view_only=false$' "$rec" || { echo "29 record url lacks view_only=false: $(cat "$rec")" >&2; fail=1; }
  grep -q "^pid=$recpid\$" "$rec" || { echo "29 record pid field wrong" >&2; fail=1; }
  [[ "$(stat -c '%a' "$rec")" == 600 ]] || { echo "29 record mode not 0600: $(stat -c '%a' "$rec")" >&2; fail=1; }
  [[ "$(stat -c '%a' "$tunnels")" == 700 ]] || { echo "29 tunnels dir mode not 0700" >&2; fail=1; }
  ( cd "$TMP" && HOME="$home_url" ./remdesk url user@host ) >"$TMP/out29u" 2>"$TMP/err29u" \
    || { echo "29 url failed" >&2; fail=1; }
  [[ "$(cat "$TMP/out29u")" == "http://127.0.0.1:15080/vnc.html?autoconnect=true&resize=remote&path=websockify&view_only=false" ]] \
    || { echo "29 url stdout wrong: $(cat "$TMP/out29u")" >&2; fail=1; }
  grep -q 'abc123' "$TMP/err29u" || { echo "29 url stderr does not name the session" >&2; fail=1; }
fi
wait "$lp" || true
[[ -z "$(find "$tunnels" -maxdepth 1 -name 'abc123.*' -print -quit 2>/dev/null)" ]] \
  || { echo "29 record survived launcher exit" >&2; fail=1; }
unset MOCK_TUNNEL_SLEEP

# 30. --view-only: the recorded URL carries view_only=true, on start and
# on reconnect alike (both flow through the one URL construction site).
home_vo="$TMP/home-vo"
mkdir -p "$home_vo"
export MOCK_TUNNEL_SLEEP=4
( cd "$TMP" && HOME="$home_vo" ./remdesk --local-port 15081 --view-only user@host ) >"$TMP/out30" 2>"$TMP/err30" &
lp=$!
rec=""
for _ in {1..100}; do
  rec="$(find "$home_vo/.local/state/remdesk/tunnels" -maxdepth 1 -name 'abc123.*' -print -quit 2>/dev/null || true)"
  [[ -n $rec ]] && break
  sleep 0.1
done
[[ -n $rec ]] || { echo "30 no tunnel record appeared" >&2; fail=1; }
if [[ -n $rec ]]; then
  grep -q '^url=.*view_only=true' "$rec" || { echo "30 record url lacks view_only=true: $(cat "$rec")" >&2; fail=1; }
fi
wait "$lp" || true
rec=""
export MOCK_TUNNEL_SLEEP=4 MOCK_PERSIST=true
( cd "$TMP" && HOME="$home_vo" ./remdesk --local-port 15082 --session abc123 --view-only user@host ) >"$TMP/out30b" 2>"$TMP/err30b" &
lp=$!
for _ in {1..100}; do
  rec="$(find "$home_vo/.local/state/remdesk/tunnels" -maxdepth 1 -name 'abc123.*' -print -quit 2>/dev/null || true)"
  [[ -n $rec ]] && break
  sleep 0.1
done
[[ -n $rec ]] || { echo "30b no tunnel record on reconnect" >&2; fail=1; }
if [[ -n $rec ]]; then
  grep -q '^port=15082$' "$rec" || { echo "30b record port wrong" >&2; fail=1; }
  grep -q '^url=.*view_only=true' "$rec" || { echo "30b reconnect url lacks view_only=true" >&2; fail=1; }
fi
wait "$lp" || true
unset MOCK_TUNNEL_SLEEP MOCK_PERSIST

# 31. url with no live records: dead-pid records are pruned on read and
# the command fails with a friendly error and empty stdout.
home_none="$TMP/home-none"
mkdir -p "$home_none/.local/state/remdesk/tunnels"
sleep 0.05 & deadpid=$!
wait "$deadpid" 2>/dev/null || true
printf 'target=user@host\nport=15090\nurl=http://127.0.0.1:15090/vnc.html\npid=%s\n' "$deadpid" \
  > "$home_none/.local/state/remdesk/tunnels/def456.$deadpid"
( cd "$TMP" && HOME="$home_none" ./remdesk url ) >"$TMP/out31" 2>"$TMP/err31" \
  && { echo "31 url should fail with no live records" >&2; fail=1; }
[[ ! -s $TMP/out31 ]] || { echo "31 url wrote stdout on failure: $(cat "$TMP/out31")" >&2; fail=1; }
grep -qi 'no live session' "$TMP/err31" || { echo "31 error message wrong: $(cat "$TMP/err31")" >&2; fail=1; }
[[ ! -e "$home_none/.local/state/remdesk/tunnels/def456.$deadpid" ]] \
  || { echo "31 dead record not pruned" >&2; fail=1; }

# 32. url filtering: forgiving target match (user@ stored, bare host
# asked — the tab-closed recovery user may not remember the connect
# form), --session hex-prefix match, non-hex --session rejected.
home_f="$TMP/home-filter"
mkdir -p "$home_f/.local/state/remdesk/tunnels"
printf 'target=user@host\nport=15080\nurl=http://127.0.0.1:15080/vnc.html?autoconnect=true\npid=%s\n' "$$" \
  > "$home_f/.local/state/remdesk/tunnels/abc123def456.$$"
printf 'target=other\nport=15081\nurl=http://127.0.0.1:15081/vnc.html?autoconnect=true\npid=%s\n' "$$" \
  > "$home_f/.local/state/remdesk/tunnels/999888777.$$"
( cd "$TMP" && HOME="$home_f" ./remdesk url host ) >"$TMP/out32a" 2>"$TMP/err32a" \
  || { echo "32a forgiving target match failed: $(cat "$TMP/err32a")" >&2; fail=1; }
[[ "$(cat "$TMP/out32a")" == "http://127.0.0.1:15080/vnc.html?autoconnect=true" ]] \
  || { echo "32a url stdout wrong: $(cat "$TMP/out32a")" >&2; fail=1; }
( cd "$TMP" && HOME="$home_f" ./remdesk url --session abc ) >"$TMP/out32b" 2>/dev/null \
  || { echo "32b session prefix match failed" >&2; fail=1; }
[[ "$(cat "$TMP/out32b")" == "http://127.0.0.1:15080/vnc.html?autoconnect=true" ]] \
  || { echo "32b url stdout wrong: $(cat "$TMP/out32b")" >&2; fail=1; }
( cd "$TMP" && HOME="$home_f" ./remdesk url --session '../etc' ) >"$TMP/out32c" 2>"$TMP/err32c" \
  && { echo "32c non-hex --session should be rejected" >&2; fail=1; }
( cd "$TMP" && HOME="$home_f" ./remdesk url nosuchhost ) >"$TMP/out32d" 2>"$TMP/err32d" \
  && { echo "32d unknown target should fail" >&2; fail=1; }
[[ ! -s $TMP/out32d ]] || { echo "32d url wrote stdout on failure" >&2; fail=1; }

# 33. verb dispatch: a verb whose target is literally `url` (an SSH alias
# named url passes the target regex) must run the verb path — the `url`
# subcommand dispatch must not hijack the post-verb argument position.
home_verb="$TMP/home-verb"
mkdir -p "$home_verb/.local/state/remdesk/tunnels"
printf 'target=url\nport=15080\nurl=http://127.0.0.1:15080/vnc.html?autoconnect=true\npid=%s\n' "$$" \
  > "$home_verb/.local/state/remdesk/tunnels/abc123.$$"
( cd "$TMP" && HOME="$home_verb" ./remdesk stop url ) >"$TMP/out33" 2>"$TMP/err33" \
  || { echo "33 stop url failed: $(cat "$TMP/err33")" >&2; fail=1; }
[[ $(cat "$TMP/out33") != *vnc.html* ]] \
  || { echo "33 stop url printed a URL — verb hijacked by url dispatch: $(cat "$TMP/out33")" >&2; fail=1; }

# 34. the server-supplied sid is validated before it becomes part of a
# local path: a traversal-shaped sid must fail the launch, never write a
# tunnel record outside the tunnels dir (the cleanup trap would then
# delete an arbitrary file on the user's machine).
home_sid="$TMP/home-sid"
mkdir -p "$home_sid"
export MOCK_SID='../evil' MOCK_TUNNEL_SLEEP=4
( cd "$TMP" && HOME="$home_sid" ./remdesk --local-port 15083 user@host ) >"$TMP/out34" 2>"$TMP/err34" &
lp=$!
esc=""
for _ in {1..100}; do
  esc="$(find "$home_sid/.local/state/remdesk" -maxdepth 1 -name 'evil.*' -print -quit 2>/dev/null || true)"
  [[ -n $esc ]] && break
  sleep 0.1
done
rc=0; wait "$lp" || rc=$?
unset MOCK_SID MOCK_TUNNEL_SLEEP
[[ $rc != 0 ]] || { echo "34 traversal sid should fail the launch" >&2; fail=1; }
[[ -z $esc ]] || { echo "34 traversal sid escaped the tunnels dir: $esc" >&2; fail=1; }

# 35a. cmd_url completeness: when a newer record evicts the current best,
# the evicted session must still be reported on stderr (the others line is
# how a user with several live sessions identifies which one they got).
home_ev="$TMP/home-evict"
mkdir -p "$home_ev/.local/state/remdesk/tunnels"
printf 'target=host\nport=15080\nurl=http://127.0.0.1:15080/vnc.html?old\npid=%s\n' "$$" \
  > "$home_ev/.local/state/remdesk/tunnels/aaa111.$$"
printf 'target=host\nport=15081\nurl=http://127.0.0.1:15081/vnc.html?new\npid=%s\n' "$$" \
  > "$home_ev/.local/state/remdesk/tunnels/zzz222.$$"
# aaa sorts first in the glob; zzz is a whole second newer, so it evicts aaa.
touch -d '2026-12-19 00:00:01' "$home_ev/.local/state/remdesk/tunnels/aaa111.$$"
touch -d '2026-12-19 00:00:02' "$home_ev/.local/state/remdesk/tunnels/zzz222.$$"
( cd "$TMP" && HOME="$home_ev" ./remdesk url ) >"$TMP/out35a" 2>"$TMP/err35a" \
  || { echo "35a url failed: $(cat "$TMP/err35a")" >&2; fail=1; }
[[ "$(cat "$TMP/out35a")" == "http://127.0.0.1:15081/vnc.html?new" ]] \
  || { echo "35a url stdout wrong: $(cat "$TMP/out35a")" >&2; fail=1; }
grep -q 'other live session' "$TMP/err35a" \
  || { echo "35a no others line — evicted best dropped: $(cat "$TMP/err35a")" >&2; fail=1; }
grep -q 'aaa111' "$TMP/err35a" \
  || { echo "35a others does not name the evicted best: $(cat "$TMP/err35a")" >&2; fail=1; }

# 35b. cmd_url recency: records written in the same wall-clock second are
# ordered by sub-second mtime — the winner must be the genuinely newest,
# not the glob-first.
home_multi="$TMP/home-multi"
mkdir -p "$home_multi/.local/state/remdesk/tunnels"
printf 'target=host\nport=15080\nurl=http://127.0.0.1:15080/vnc.html?old\npid=%s\n' "$$" \
  > "$home_multi/.local/state/remdesk/tunnels/aaa111.$$"
printf 'target=host\nport=15081\nurl=http://127.0.0.1:15081/vnc.html?new\npid=%s\n' "$$" \
  > "$home_multi/.local/state/remdesk/tunnels/zzz222.$$"
# aaa sorts first in the glob but is the OLDER record: same whole second,
# sub-second mtimes distinguish them.
touch -d '2026-12-19 00:00:00.100000000' "$home_multi/.local/state/remdesk/tunnels/aaa111.$$"
touch -d '2026-12-19 00:00:00.200000000' "$home_multi/.local/state/remdesk/tunnels/zzz222.$$"
( cd "$TMP" && HOME="$home_multi" ./remdesk url ) >"$TMP/out35" 2>"$TMP/err35" \
  || { echo "35b url failed: $(cat "$TMP/err35")" >&2; fail=1; }
[[ "$(cat "$TMP/out35")" == "http://127.0.0.1:15081/vnc.html?new" ]] \
  || { echo "35b url stdout wrong (same-second tie must go by sub-second recency): $(cat "$TMP/out35")" >&2; fail=1; }
grep -q 'aaa111' "$TMP/err35" \
  || { echo "35b others does not name the runner-up: $(cat "$TMP/err35")" >&2; fail=1; }

if [ "$fail" -ne 0 ]; then exit 1; fi
echo "launcher harness: PASS"
