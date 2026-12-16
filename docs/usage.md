# Usage

## Sessions and groups

```sh
tdock new -s work -- bash
tdock new -ds build -- make test
tdock new -ds agents/claude -c ~/project -- claude
tdock attach work
```

- Interactive `new` attaches immediately; `-d`, `--json`, or non-TTY stdin starts
  the session in the background.
- Omit the command to launch `$SHELL` (or `/bin/sh`). A single quoted string
  runs via `$SHELL -c`; multiple arguments run directly as `argv`. Use `--` to
  stop flag parsing before the command.
- Omitting `-s` assigns a sequential name (`session1`, `session2`, ...). A
  trailing-slash name such as `-s agents/` auto-names inside that group
  (`agents/session1`, ...).
- Put `/` in a name (such as `agents/claude` and `agents/api-server`) to group
  sessions under a collapsible header in the TUI. Press `Space` to collapse or
  expand a group.
- Targets accept session names, full IDs, or unique ID prefixes of at least 4
  characters.

## Session list and live preview

Run `tdock` to open the session list.

| Key | Action |
| --- | --- |
| `↑/↓`, `Enter` | Select and attach natively (`H` attaches with full history) |
| `Space` | Collapse or expand `group/name` groups and multi-window `tmux` trees |
| `[` / `]`, `Alt+↑/↓`, wheel | Scroll the live read-only preview pane |
| `Tab` / `Shift+Tab`, `←/→` | Switch between **Sessions**, plugin tabs, and **Settings** |
| `n`, `g`, `F2`/`e`, `s`, `Delete`/`x` | Create, move to group, rename, stop, or delete (stop/delete ask to confirm) |
| `Shift+↑/↓` | Reorder sessions (persisted across terminals) |
| `Ctrl+F` | Filter sessions by name, ID, directory, or command |
| `c` | Choose attach mode (`shared`, `read-only`, or `takeover`) |
| `F5`/`r`, `,`, `F1`/`?` | Refresh, open settings, or show help |
| `q` / `Ctrl+C` | Exit the TUI without stopping running sessions |

Sessions with recent output show an animated Braille spinner;
background sessions that emit a terminal bell (`BEL`) or notification
(`OSC 9/99/777`) show `★` and forward a desktop/bell alert to the outer terminal.
When a coding agent sets a dynamic window title (`OSC 0`/`OSC 2`), TaskDock
displays it in place of the session name while keeping the underlying name and
group intact. Pressing `n` on a group or session automatically inherits its
group prefix and live working directory.

The lower preview pane renders live read-only output (scrolling back up to 200
lines) without resizing the running application. Selecting a group or
multi-window `tmux` header shows all member sessions side by side in a
horizontal live grid (click any tile to jump straight to that member). The pane
hides automatically on narrow or short terminals and can be toggled in Settings
(`preview`).

## Native attach and keys

When attached, TaskDock forwards bytes straight between your real terminal and
the task PTY. Interactive `bash` and `zsh` sessions automatically get a
`[<name>]` prompt prefix (updates live on `tdock rename`; set
`TDOCK_NO_PROMPT=1` to disable). The window/tab title updates via `OSC 2`
(`TaskDock · <name> [id]`) and restores on detach.

- **Ctrl+Q**, **F12**, or **Ctrl+B d**: detach and leave the task running (on
  macOS, use `Control+Q`; `F12` may require `Fn`).
- **Ctrl+B Tab** or **Ctrl+B l**: switch straight to the previously attached
  session without returning to the list.
- **Ctrl+B e** or **F11**: expand scrollback up to the full history limit
  (`burst-limit`, default `512 KB`). Quick switching replays `switch-limit`
  (default `64 KB`).
- **Ctrl+B** twice: send a literal `Ctrl+B` to the application.
- **Ctrl+C**, **Ctrl+D**, **Ctrl+E**, and bracketed paste go straight to the
  application.

Use `tdock attach --full TASK` to load full history on attach, or
`tdock attach --no-escape TASK` to disable all detach keys for that connection.
Starting a nested `tdock` manager, `new`, or `attach` inside a TaskDock session
is blocked, while inspection and management commands (`ls`, `show`, `logs`,
`rename`, `stop`, etc.) keep working.

## Multiple clients

```sh
tdock attach work                # Shared control (default)
tdock attach work --read-only    # View only; never resizes or sends input
tdock attach work --shared       # Multiple writers share control
tdock attach work --takeover     # Disconnect other writers; keep readers
```

When multiple writers share a session, the PTY tracks the **smallest** active
controller (`min(rows), min(cols)`) and expands back when smaller controllers
detach. All connections authenticate the same Unix UID.

## tmux integration

If `tmux` is running under the same user, its sessions appear in the **Sessions**
list alongside TaskDock sessions (toggle with `tdock settings set tmux off` or
in Settings). Multi-window `tmux` sessions render as expandable trees (`Enter`
or `Space` to collapse/expand); `Enter` on a single-window `tmux` session or an
individual window attaches natively, and `Ctrl+B d` returns to TaskDock.

Common `tmux`-style CLI commands and aliases are supported:

| Command | Aliases & flags |
| --- | --- |
| `new-session` | `new`, `-s NAME`, `-n WINDOW`, `-c DIR`, `-d`, `-A` |
| `list-sessions` | `ls`, `--json` |
| `attach-session` | `attach`, `a`, `-t SESSION`, `-r`, `--shared`, `-d` / `--takeover`, `--full`, `--no-escape` |
| `rename-session` | `rename`, `-t SESSION NAME` |
| `has-session` | `has`, `-t SESSION` (exit `0` if running, `1` otherwise) |
| `kill-session` | `kill`, `-t SESSION` (stops and deletes the session) |

Direct `tmux` helper subcommands are also available (`tdock tmux ls`,
`tdock tmux capture -t NAME`, `tdock tmux view -t NAME`, with optional `-L` or
`-S`).

## Logs and lifecycle

```sh
tdock ls --json
tdock show work
tdock rename work work-old
tdock logs work
tdock logs --follow work
tdock logs --tail 4096 work
tdock stop work
tdock delete work
```

- `stop` sends `SIGTERM`, then `SIGKILL` after 5 seconds (override at creation
  time with `TDOCK_STOP_GRACE=30s`).
- Each task retains up to four rotating output files of ~8 MiB (the active
  `output.log` plus three archives, ~32 MiB total). `logs` strips control
  sequences by default; pass `--raw` for original bytes.

## Settings

Open Settings in the TUI with `,` (or switch to the **Settings** tab). Use
`↑/↓` to pick a field, `←/→` to change it, `Enter` to save, `Esc` to cancel.

```sh
tdock settings --json
tdock settings set language en            # auto, en, zh-CN, ja, es, fr
tdock settings set color-mode auto        # auto, dark, light
tdock settings set refresh 2              # 1, 2, or 5 seconds
tdock settings set resources on           # on, off
tdock settings set preview on             # on, off
tdock settings set tmux on                # on, off
tdock settings set mouse on               # on, off (TUI mouse & touch clicks)
tdock settings set switch-limit 64k       # fast replay limit on switch
tdock settings set burst-limit 512k       # full history / burst resync limit
tdock settings set plugin:metra on        # toggle an individual plugin tab
tdock settings reset
```

## Tab Plugins

Place a JSON manifest in `~/.config/taskdock/plugins/` (or
`<state-dir>/plugins/`), or manage them from the CLI:

```sh
tdock plugin add btop --title Top --order 20 --keep-alive -- btop
tdock plugin ls
tdock plugin rm btop
```

Manifest fields: `id`, `title`, optional `titles` (per-locale map), `command`
(argv array), `order`, and `keep_alive` (`true` keeps the process running in the
background for instant tab switching).

If [`metra`](https://github.com/raywcm/metra) is installed in `PATH`,
`~/.local/bin`, `~/.cargo/bin`, or `~/bin`, TaskDock automatically adds it as a
**Monitor** tab without a manifest. On any plugin tab, press `Enter` to forward
keyboard and mouse input into the tool and `Esc` to return to the tab bar.

## Install and packages

```sh
curl -fsSL https://github.com/raywcm/taskdock/releases/latest/download/install.sh | sh
```

To inspect or customize the install:

```sh
curl -fsSLo install.sh https://github.com/raywcm/taskdock/releases/latest/download/install.sh
sh install.sh --version v0.10.18 --prefix "$HOME/.local"
# System-wide:
sudo sh install.sh --prefix /usr/local
```

Upgrades replace the binary atomically without stopping running brokers.
Archives and `.deb`/`.rpm` packages (with `checksums.txt`) are published on
[GitHub Releases](https://github.com/raywcm/taskdock/releases).

## Storage, recovery, and limits

- State directory precedence: `--state-dir`, `TDOCK_STATE_DIR`,
  `$XDG_STATE_HOME/taskdock`, or `~/.local/state/taskdock`. Existing `mtask`
  directories are reused in place. Directories are `0700`, files `0600`.
- Tasks survive terminal closure and dropped SSH connections, but not a host
  reboot, OOM kill, or host login-session cleanup (`KillUserProcesses=yes`).
- A crashed broker's PTY cannot be recovered; `tdock recover TASK` cleans up
  stale metadata without signalling old PIDs.
- Killing a frontend with `SIGKILL` skips terminal cleanup; run `reset` if your
  terminal stays in raw/mouse mode.
