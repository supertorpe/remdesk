# remdesk

Run a GUI application on a remote Linux machine and interact with it in your
local browser. No Docker, Xpra, VNC server, or desktop environment is needed on
either machine beyond a browser locally and SSH access remotely.

## How it works

`remdesk` is a local Bash launcher. It detects the remote CPU architecture,
uploads the matching `remdesk-server` binary over SCP if needed, asks the server
to start a session over SSH, forwards one loopback HTTP port, and opens noVNC in
your browser. The Go binary embeds a static Xvnc, JWM, st, and noVNC; it unpacks the
runtime on first use into `$XDG_CACHE_HOME/remdesk/runtime/` and runs everything
as your SSH user. Remote HTTP/VNC listeners are bound to `127.0.0.1` only.

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/supertorpe/remdesk/main/install.sh | bash
```

This downloads the latest GitHub release, verifies its checksums, installs to
`~/.local/share/remdesk`, and symlinks `~/.local/bin/remdesk`. The installer
removes itself when run as a file; piped runs leave nothing behind. No `sudo`
is used and nothing is written outside `$HOME`.

Note that `curl | bash` is trust-on-first-use: you run whatever is on the
repo's `main` branch at that moment, and only the release tarball's checksums
are verified afterwards.

Alternatively, download `remdesk-<version>.tar.gz` from the
[releases page](https://github.com/supertorpe/remdesk/releases), extract it,
and run `./install.sh` from inside the extracted directory — the installer
fetches and verifies the latest release itself rather than installing the
extracted files, so the tarball is useful mainly for inspection.

## Updates

On first run, remdesk asks whether to check for new releases on every run.
If stdin is not a terminal (scripts, CI), it enables the check without asking.
The answer is stored in `~/.config/remdesk/config` (`AUTOUPDATE=yes|no`); you
can edit it by hand or set `REMDSK_UPDATE_CHECK=0` to skip the check for one
run. When a newer release exists, remdesk prints a hint; apply it with:

```bash
remdesk update
```

`remdesk update` downloads the new release, verifies its checksums, and
replaces the local install. Remote hosts pick up the new server binary
automatically on their next run (the launcher uploads it when its checksum
differs).

The check hits the GitHub API at most once every six hours when it succeeds:
the latest tag is cached in `~/.config/remdesk/update-check-cache` (0600) and
reused until it expires; a failed fetch is never cached, so an API outage
retries on every run. `REMDSK_UPDATE_CHECK=0` skips the check entirely;
`remdesk update` always fetches fresh.

## Usage

    ./remdesk user@host
    ./remdesk user@host --workdir /home/user/projects
    ./remdesk user@host --resolution 1920x1080
    ./remdesk user@host --workdir /home/user/projects -- gitk
    ./remdesk --keep user@host -- xterm -e bash
    ./remdesk --session <ID> user@host
    ./remdesk list user@host
    ./remdesk status user@host
    ./remdesk stop user@host --session <ID>
    ./remdesk exec user@host --session <ID> -- xterm -e bash
    ./remdesk url user@host
    ./remdesk --view-only user@host

Options: `--workdir`, `--resolution`, `--local-port`, `--keep`, `--session`,
`--server-path`, `--update`, `--view-only`, `--help`, `--version`.

While a session starts, remdesk prints one line per phase to stderr —
`connecting to <target>...`, `checking remote host...`, (when an upload is
needed) `uploading remdesk-server to <target>`, `starting session...`,
`establishing SSH tunnel...`, `opening browser...` — and finishes with
`session <ID> ready at <URL>`. On `--session` reconnects, the starting line
becomes `reconnecting to session <ID>...`.

The browser tab is titled `remdesk`, and the connection status reads
`Connected (secure via SSH tunnel)` — the session's traffic rides the SSH
tunnel.

The session desktop has a calm dark background and a slim bottom tray: the
`Menu` button (or a right-click on the desktop) opens the session menu —
terminal, restart, exit — and the task list shows the open windows. The
terminal keeps the last 2000 lines of output as scrollback: scroll with the
wheel or `Shift+PageUp`/`Shift+PageDown`. Full-screen apps (`less`, `vim`)
own the screen — scrollback is inactive there — and text scrolled out of
view is not selectable.

`remdesk url [user@]host [--session ID] [--open]` reprints the URL of a live
session from a local tunnel record — no SSH, no side effects; with no filter
it prints the newest live session's URL. The URL is loopback-only
(`http://127.0.0.1:...`): a viewer on another machine needs its own SSH
tunnel to the host. `--view-only` stops the browser from sending keyboard
and mouse input to the session — a demo convenience, not a security
boundary.

Session ids may be abbreviated to any unique prefix of 3 or more characters
for `stop`, `status`, `logs`, `exec`, and `persist`; an ambiguous prefix
errors with the candidates.

`remdesk list` prints a human-friendly table (id, state, age, resolution,
app, persist). `--full` shows whole session ids; `--machine` restores the
legacy parseable line for scripts.

Environment: `REMDSK_SERVER_BIN` overrides the local server binary the
launcher uploads (default: `dist/remdesk-server-linux-<remote-arch>` next to
the script). `REMDSK_STATE_DIR` overrides the state directory and is applied
on the remote host by `remdesk-server` (default:
`${XDG_STATE_HOME:-$HOME/.local/state}/remdesk`).

With `--keep`, the session and its apps survive disconnect; reconnect with
`--session ID`. Without it, the session is stopped when the local command exits.
`remdesk stop [user@]host` stops the session: with `--session ID` (or a
unique id prefix) that one; without it, the only live session — several live
sessions are listed and refused instead. On reconnect, `--workdir` and
`--resolution` do not apply to the existing session; the launcher warns
instead of dropping them silently.
`remdesk exec [user@]host --session ID -- APP ARG...` spawns another app into
a live session (mirrors `remdesk-server exec`).

Remote server commands (also available over SSH):

    remdesk-server start [--workdir DIR] [--resolution WxH] [--keep] [-- APP...]
    remdesk-server stop [ID]
    remdesk-server list
    remdesk-server status [ID]
    remdesk-server exec ID -- APP ARG...
    remdesk-server logs [-f] ID
    remdesk-server persist ID
    remdesk-server version

## State and cleanup

Session metadata, logs, and control sockets live under
`${XDG_STATE_HOME:-$HOME/.local/state}/remdesk/`. Metadata is `0600`, directories
are `0700`. Stopping a session terminates its app, JWM, Xvnc, and HTTP server
process groups before removing its metadata; logs are kept for diagnosis.

Note that `list` and `status` are not read-only: they first prune stale
sessions, which kills the recorded child process groups and deletes the
stale sessions' metadata and sockets. On a shared host, expect that state
mutation from a read-only-looking command. Session logs are not deleted by
pruning; they age out after a retention window instead.

## Local requirements

Bash, OpenSSH client, SCP, `sha256sum`, and `xdg-open`, `gio`, or `open`.

## Build

A Go toolchain is not required locally; Docker is used only at build time:

    make image
    make runtime          # static JWM and st archives for amd64 and arm64
    make assets           # vendor noVNC v1.7.0
    make build            # dist/remdesk-server-linux-amd64 and -arm64
    make test
    make ci

Building `linux/arm64` on an amd64 host requires binfmt/QEMU:

    docker run --rm --privileged tonistiigi/binfmt --install arm64

## Credits

remdesk embeds or vendors the following third-party software:

- **Xvnc** — VNC server for X, distributed with the [coder/portabledesktop
  runtime](https://github.com/coder/portabledesktop) (Go module pinned in
  `go.mod`); the session's X server.
- **JWM** — low-resource X11 window manager by Joe Wingbermuehle, v2.4.6,
  built statically from the upstream release tarball by `Dockerfile.jwm`
  (MIT License).
- **st** — the suckless simple terminal, vendored unpatched at
  `third_party/st/` (pinned commit `fdaadd5b1e1bc900769b3c38031c0a658e5cd4da`,
  MIT/X Consortium License); the in-session terminal.
- **noVNC** — HTML5 VNC client, v1.7.0, vendored into
  `server/internal/webui/web/` (MPL-2.0; see the vendored `LICENSE.txt`).
- Go modules: [klauspost/compress](https://github.com/klauspost/compress)
  (Apache-2.0 / MIT) and
  [coder/websocket](https://github.com/coder/websocket) (MIT), used by the
  server's WebSocket transport.

