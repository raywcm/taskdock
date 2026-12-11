# TaskDock

<table>
  <tr>
    <td width="50%" align="center">
      <strong>Sessions &amp; Live Preview</strong><br>
      <img src="docs/assets/sessions.png" width="100%" alt="TaskDock session list with collapsible groups, multi-window tmux sessions, live activity indicators, and golden-ratio live preview">
    </td>
    <td width="50%" align="center">
      <strong>Tab Plugin (metra)</strong><br>
      <img src="docs/assets/plugin-metra.png" width="100%" alt="Live metra performance monitor running inside a TaskDock plugin tab">
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <strong>Native Shell</strong><br>
      <img src="docs/assets/native-shell.png" width="100%" alt="Native bash session with TaskDock [name] prompt prefix, attach/detach banners, and OSC 2 title">
    </td>
    <td width="50%" align="center">
      <strong>Claude Code</strong><br>
      <img src="docs/assets/claude.png" width="100%" alt="Claude Code running natively full-screen inside TaskDock">
    </td>
  </tr>
</table>

Keep terminal programs running after you close your terminal or lose SSH.
Reconnect from a lightweight task list or share control from multiple terminals.
Linux and macOS, single binary, zero external dependencies.

TaskDock uses **pure native TTY passthrough** instead of wrapping applications
in a client-side VT emulator. Native scrollback, touch scrolling and selection
(including mobile SSH clients such as Termius), Kitty keyboard shortcuts
(`Shift+Enter`), truecolor, mouse, and OSC sequences go straight to your real
terminal. Coding agents such as **Codex, Claude Code, and OpenCode**, shells,
editors, and TUIs run natively without plugins, wrappers, or tmux configuration.

## Highlights

- **Pure native TTY passthrough**: Zero client-side VT redraw layer, zero `TERM` / `TMUX_PANE` spoofing, near-zero idle CPU.
- **Instant reconnect & burst self-healing**: Each task daemon runs a passive shadow screen off the hot path to restore screen contents and terminal modes immediately on reconnect—and automatically resyncs slow SSH connections during multi-megabyte output bursts instead of disconnecting.
- **Non-intrusive session indicators**:
  - Localized attach/detach banners (`Ctrl+Q` / `F12` to detach).
  - Automatic `[<name>]` shell prompt prefix for interactive `bash` and `zsh` (updates live on `tdock rename`; set `TDOCK_NO_PROMPT=1` to disable).
  - Dynamic `OSC 2` window/tab title (`TaskDock · <name> [id]`), updating when multiple controllers share a session and restoring on detach.
- **Cooperative multi-terminal control**: Shared control by default, with PTY dimensions automatically adapting to the **smallest** active controller (`min(rows), min(cols)`) and restoring larger dimensions when smaller controllers detach. Read-only viewers never resize or send input.

## Install

```sh
curl -fsSL https://github.com/raywcm/taskdock/releases/latest/download/install.sh | sh
```

Installs to `~/.local/bin` after SHA-256 verification. Supports Linux and macOS
on `amd64`/`arm64`. Add `~/.local/bin` to `PATH`. Existing tasks keep running on
upgrade. See [releases](https://github.com/raywcm/taskdock/releases) for archives
and Deb/RPM packages, or [installation options](docs/installation.md) for a
specific version or installation directory.

### From source

Requires Go 1.26+, Git, and `make`. Go is not needed at runtime.

```sh
git clone https://github.com/raywcm/taskdock.git
cd taskdock
make build
./scripts/install.sh --prefix "$HOME/.local" ./bin/tdock
```

Add `~/.local/bin` to `PATH`, or run `./bin/tdock` directly.

## Use

Start coding agents, shells, or long-running tools in detached or foreground sessions:

```sh
tdock new -ds codex -- codex
tdock new -ds claude -- claude
tdock new -ds opencode -- opencode
tdock
```

Select a session and press **Enter** to attach natively. Press **Ctrl+Q** or
**F12** at any time to detach and return to the task list while the program keeps
running in the background.

```sh
tdock new -s work -- bash
# Prompt shows [work] ...; press Ctrl+Q or F12 to detach.
tdock
# Select work and press Enter to reconnect with your screen restored.
```

When using SSH, run `tdock` on the remote host. Reconnect to the same host and
account after a dropped connection. Tasks do not survive a host reboot.

| In the task list | Action |
| --- | --- |
| `↑/↓`, `Enter` | Select and attach natively to a running session (including multi-window `tmux` sessions; `H` for full history) |
| `Space` | Collapse or expand session groups (`group/name`) and multi-window `tmux` trees |
| `[` / `]`, `Alt+↑/↓`, wheel | Scroll the live read-only preview pane up/down |
| `Tab` / `Shift+Tab`, `←/→` | Switch between **Sessions**, enabled plugin tabs, and **Settings** |
| `n`, `F2`/`e`, `s`, `Delete`/`x` | Create, rename, stop, or delete (stop/delete require confirmation) |
| `Shift+↑/↓` | Reorder sessions (saved across terminals) |
| `Ctrl+F` | Search running sessions by name, ID, directory, or command |
| `c` | Choose shared control, read-only, or confirmed takeover |
| `F5`/`r`, `,`, `F1`/`?` | Refresh, open settings, or show keyboard help |
| `q` / `Ctrl+C` | Exit the manager without stopping tasks |

Press `,` to change **Language**, **Color mode** (`Automatic`, `Dark`, or
`Light`), **Refresh interval**, **CPU / memory** display, **Quick replay**
(default `64 KB` for fast switching), and **Full history** (default `512 KB`).
TaskDock uses a lightweight terminal appearance that inherits your terminal's
own background and marks selection with a colored `›`. Press `Enter` to save or
`Esc` to cancel.

Inside a session, **Ctrl+Q**, **F12**, or **Ctrl+B d** detaches (on macOS, use
`Control+Q`; `F12` may require `Fn`), and **Ctrl+B e** or **F11** expands the
scrollback to the full history limit on demand (press **Ctrl+B** twice to send a
literal `Ctrl+B` to the application). Standalone **Ctrl+D**, **Ctrl+E**, and
**Ctrl+C** go directly to the application. Use `tdock attach --full TASK` to
load full history immediately, or `tdock attach --no-escape TASK` to forward
every key, including `Ctrl+Q` and `F12`, to the application. Starting a nested
session inside TaskDock is blocked, while management commands (`ls`, `logs`,
`rename`, `stop`, etc.) remain available.

## CLI

```sh
tdock new -ds build -- make test
tdock ls --json
tdock logs --follow build
tdock rename build release-build
tdock stop build
tdock delete build
tdock attach -t work -r          # Read-only; or --shared / --takeover / --full
tdock settings set switch-limit 64k
tdock settings set burst-limit 512k
tdock plugin add metra --title Monitor --zh 性能 --order 10 --keep-alive -- metra
tdock plugin ls
tdock plugin rm metra
```

Common tmux-style session commands and flags are supported:
`new-session`/`new` (`-s`, `-d`, `-A`, `-c`, `-n`), `list-sessions`/`ls`,
`attach-session`/`attach`/`a` (`-t`, `-r`, `-d`), `rename-session`/`rename`,
`has-session`/`has`, and `kill-session`/`kill`. See [usage](docs/usage.md) for
the complete CLI reference.

Each task retains bounded output logs (two rotating files of ~8 MiB) on disk, and
all IPC sockets authenticate the same Unix user account.

## Tab Plugins

External terminal tools can contribute live preview tabs by placing a JSON
manifest in `~/.config/taskdock/plugins/` (or `<state-dir>/plugins/`):

```json
{
  "id": "metra",
  "title": "Monitor",
  "titles": { "zh-CN": "性能", "en": "Monitor" },
  "command": ["metra"],
  "order": 10,
  "keep_alive": true
}
```

Use `tdock plugin add|ls|rm` to manage manifests from the CLI. If [`metra`](https://github.com/raywcm/metra)
is installed (`PATH`, `~/.local/bin`, `~/.cargo/bin`, or `~/bin`), TaskDock
auto-discovers it as a built-in **Monitor** tab without any manual manifest.
Plugins whose executable is not found are skipped automatically, and each
discovered plugin can be enabled or disabled in **Settings**. When selected, the
plugin runs inside the tab viewport (set `"keep_alive": true` to keep it running
in the background for instant tab switching); press `Enter` to forward keyboard
and mouse events directly into the plugin in-place, and `Esc` to return focus to
the tab bar (native terminal text selection stays untouched everywhere else).

## Documentation

- [Usage](docs/usage.md) · [Compatibility](docs/compatibility.md)
- [Build and packaging](docs/installation.md) · [Testing](docs/stability.md)
- [Architecture](docs/architecture.md) · [Protocol](docs/protocol.md)
- [Language packs](docs/i18n.md) · [Roadmap](docs/roadmap.md)
- [GitHub Actions](https://github.com/raywcm/taskdock/actions)

[MIT License](LICENSE). Dependency licenses are included in
[third-party notices](THIRD_PARTY_NOTICES.md).
