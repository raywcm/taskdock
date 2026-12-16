# TaskDock

Keep terminal programs running after you close your terminal or drop SSH.
Single binary for Linux and macOS, no external dependencies.

<p align="center">
  <img src="docs/assets/demo.gif" width="100%" alt="TaskDock demo: live session preview for Claude Code, go test, and tmux windows, switching to the metra Monitor tab, attaching natively to Claude Code, and detaching with Ctrl+Q">
</p>

Unlike `tmux` or `screen`, TaskDock does not wrap your apps in a client-side VT
emulator. Output goes straight to your real terminal, so native scrollback,
touch scrolling and selection on mobile SSH clients (like Termius), Kitty
shortcuts (`Shift+Enter`), truecolor, mouse events, and OSC sequences work out
of the box. Coding agents (`claude`, `codex`, `opencode`), shells, editors, and
TUIs run as-is without changing `TERM` or writing terminal config.

## What it does

- **Direct TTY passthrough**: Each task daemon keeps a shadow screen off the hot path to restore screen contents and terminal modes on reconnect, and resyncs slow SSH links during heavy output bursts instead of dropping the connection.
- **Session list with live preview**: Group sessions with `group/name`, spot active output and unread bell alerts at a glance, scroll a live read-only preview pane below the list, and attach to existing multi-window `tmux` sessions in the same view.
- **Simple session context**: Attach/detach banners, an automatic `[<name>]` prompt prefix in interactive `bash` and `zsh` (set `TDOCK_NO_PROMPT=1` to turn it off), dynamic agent window titles (`OSC 0`/`OSC 2`) reflected right in the session list, and an `OSC 2` window title that restores on detach.
- **Multi-terminal attach**: Shared control by default. The PTY tracks the smallest active controller (`min(rows), min(cols)`) and expands back when it leaves; read-only viewers never resize or send input.

## Screenshots

<table>
  <tr>
    <td width="50%" align="center">
      <strong>Sessions &amp; Preview</strong><br>
      <img src="docs/assets/sessions.png" width="100%" alt="TaskDock session list with collapsible groups, multi-window tmux sessions, activity indicators, and live Claude Code preview">
    </td>
    <td width="50%" align="center">
      <strong>Claude Code</strong><br>
      <img src="docs/assets/claude.png" width="100%" alt="Claude Code running natively full-screen inside TaskDock">
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <strong>Tab Plugin (metra)</strong><br>
      <img src="docs/assets/plugin-metra.png" width="100%" alt="Live metra performance monitor inside a TaskDock plugin tab">
    </td>
    <td width="50%" align="center">
      <strong>Native Shell</strong><br>
      <img src="docs/assets/native-shell.png" width="100%" alt="Native bash session with TaskDock [name] prompt prefix and attach/detach banners">
    </td>
  </tr>
</table>

## Install

```sh
curl -fsSL https://github.com/raywcm/taskdock/releases/latest/download/install.sh | sh
```

Installs to `~/.local/bin` (add it to `PATH`) with SHA-256 verification on Linux
and macOS (`amd64`/`arm64`). Running tasks stay alive across upgrades. Archives
and Deb/RPM packages are on the [releases](https://github.com/raywcm/taskdock/releases)
page; see [docs/usage.md](docs/usage.md#install-and-packages) for custom prefixes or versions.

### Build from source

Requires Go 1.26+, Git, and `make`.

```sh
git clone https://github.com/raywcm/taskdock.git
cd taskdock
make build
./scripts/install.sh --prefix "$HOME/.local" ./bin/tdock
```

## Usage

Start sessions in the background (or foreground) and open `tdock` to browse or
reconnect:

```sh
tdock new -ds agents/claude -- claude
tdock new -ds build -- make test
tdock new -s work -- bash
tdock
```

On SSH, run `tdock` on the remote machine. Tasks keep running after you
disconnect, though they do not survive a host reboot.

| In the session list | Action |
| --- | --- |
| `↑/↓`, `Enter` | Select and attach natively (`H` attaches with full scrollback) |
| `Space` | Collapse or expand `group/name` groups and multi-window `tmux` sessions |
| `[` / `]`, `Alt+↑/↓`, wheel | Scroll the live preview pane |
| `Tab` / `Shift+Tab`, `←/→` | Switch between **Sessions**, plugin tabs, and **Settings** |
| `n`, `g`, `F2`/`e`, `s`, `Delete`/`x` | Create, move to group, rename, stop, or delete a session |
| `Shift+↑/↓`, `Ctrl+F` | Reorder or search sessions |
| `c` | Attach as shared, read-only, or takeover |
| `,`, `?`, `q` | Open settings, keyboard help, or quit the list without stopping tasks |

Inside a session, press **Ctrl+Q**, **F12**, or **Ctrl+B d** to detach, and
**Ctrl+B Tab** or **Ctrl+B l** to jump straight to your previous session. Fast
switching replays the last `64 KB` by default; press **Ctrl+B e** or **F11** to
expand up to the full history limit (`512 KB`, both configurable under `,`
Settings). Plain `Ctrl+C`, `Ctrl+D`, and `Ctrl+E` go straight to the app. See
[docs/usage.md](docs/usage.md) for flags like `--full` and `--no-escape`.

## CLI

```sh
tdock new -ds build -- make test
tdock ls --json
tdock logs --follow build
tdock rename build release-build
tdock stop build
tdock delete build
tdock attach -t work -r          # or --shared / --takeover / --full
tdock settings set switch-limit 64k
tdock settings set burst-limit 512k
```

Common `tmux`-style aliases work too (`new-session`, `list-sessions`,
`attach-session`/`a`, `rename-session`, `has-session`, `kill-session`). Logs
retain up to four ~8 MiB generations (~32 MiB) per task, and IPC sockets only
accept the same Unix user.

## Tab Plugins

You can embed other terminal tools as tabs by dropping a JSON file into
`~/.config/taskdock/plugins/` (or running `tdock plugin add`):

```json
{
  "id": "btop",
  "title": "Top",
  "command": ["btop"],
  "order": 20,
  "keep_alive": true
}
```

```sh
tdock plugin add btop --title Top --order 20 --keep-alive -- btop
tdock plugin ls
tdock plugin rm btop
```

If [`metra`](https://github.com/raywcm/metra) is installed, TaskDock picks it up
automatically as a **Monitor** tab without any config. Any discovered plugin can
be toggled in **Settings**. On a plugin tab, press `Enter` to send keyboard and
mouse input into the tool, and `Esc` to return to the tab bar.

## Docs

- [Usage](docs/usage.md): CLI reference, keys, tmux, settings, plugins, install, and recovery
- [Architecture](docs/architecture.md): broker design, shadow screen, protocol v1, testing, and language packs

[MIT License](LICENSE) · [Third-party notices](THIRD_PARTY_NOTICES.md)
