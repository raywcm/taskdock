# Architecture

Each task runs inside its own broker process, started by re-executing `tdock` as
`__broker` in a new session (`setsid`). The broker owns the PTY, child process,
rotating output logs, passive shadow screen, and runtime state. A readiness pipe
synchronizes startup.

```mermaid
flowchart LR
    UI[CLI / TUI] --> Service
    Service --> State[JSON files + file locks]
    Service --> Broker
    UI <-->|Unix socket frames| Broker
    Broker <-->|Raw PTY bytes| App[Child process]
    Broker --> Shadow[Passive shadow VT]
    Broker --> Logs[4 × ~8 MiB rotating logs]
```

## Packages

| Package | Role |
| --- | --- |
| `task`, `store` | Data models, validation, atomic JSON snapshots, catalog/broker file locks |
| `protocol`, `ipc` | Binary v1 framing, Unix sockets, UID and instance verification |
| `broker`, `daemon` | Client subscriptions, cooperative PTY sizing, shadow screen, log rotation |
| `ptyprocess` | PTY allocation, resize, wait, process-group signaling |
| `vtscreen` | Off-hot-path VT parser, snapshot/delta rendering, OSC 8 / reflow handling |
| `terminal` | Raw TTY attach, detach key scanner, bracketed paste passthrough, mode reset |
| `tui` | Session list, collapsible groups & `tmux` trees, live preview pane, plugin tabs |
| `service`, `cli` | Command dispatch and shared operations |
| `config`, `i18n`, `metrics` | Settings persistence, embedded locale packs, process-tree CPU/RSS & CWD sampling |

## Lifecycle and storage

- `spec.json` and `runtime.json` are written atomically (temp file, `fsync`,
  rename, directory `fsync`) with `0700` dirs and `0600` files.
- A catalog lock serializes create, rename, reorder (`order.json`), delete, and
  recover. Each broker holds its task lock for its lifetime; recovery checks the
  broker lock before retiring stale records and never signals stored PIDs.
- Child processes inherit `TDOCK_SESSION`, which blocks nested `tdock` TUI,
  `new`, or `attach` calls while leaving management commands usable.

## Native passthrough, shadow screen, and burst resync

- **Hot path**: Live attach forwards raw PTY bytes directly to the host terminal
  without an intermediate redraw loop.
- **Shadow screen (`vtscreen`)**: Each broker feeds PTY output into a passive VT
  state machine in the background so reconnecting clients can restore the
  current screen, scrollback, and terminal modes (alt-screen, mouse, Kitty
  keyboard, bracketed paste, `OSC 8` hyperlinks) without forcing every app to
  redraw from scratch.
- **Fast switch & expand**: Attaching replays up to `switch-limit` (default
  `64 KB`) for instant switching, with delta replay when a client still has a
  matching cursor/epoch. `Ctrl+B e` / `F11` sends an `Expand` frame to replay up
  to `burst-limit` (default `512 KB`).
- **Burst self-healing**: When a slow client (e.g. over SSH) falls behind during
  heavy output, the broker drops queued raw chunks and resyncs from the shadow
  screen instead of disconnecting.
- **Cooperative sizing**: Multiple writers share control by default. The broker
  computes the PTY size as `min(rows), min(cols)` across active writers and
  restores larger dimensions when smaller writers detach. Read-only viewers and
  live preview streams never resize the PTY.

## Broker protocol v1

One Unix stream socket per task. Both peers verify Unix UID (`SO_PEERCRED` /
`LOCAL_PEERCRED`). `Hello` must arrive within 2 seconds and match both
`task_id` and `instance_id`.

Header is 8 bytes: `"MT"` (2) | version `1` (1) | kind (1) | big-endian uint32
payload length (4). Data frames (`Input`, `Output`, `GuardedInput`, `Expand`,
`Preview`) allow up to `64 KiB`; control JSON frames allow up to `8 KiB`. Each
broker accepts at most 32 concurrent connections.

| Kind | Name | Direction | Summary |
| --- | --- | --- | --- |
| 1 | `Hello` | Client → broker | `task_id`, `instance_id`, `mode` (`attach`/`control`), attach options, capabilities |
| 2 | `Welcome` | Broker → client | Negotiated mode, `replay` (`none`/`initial`/`snapshot`/`delta`), `size`, `seq`/`delta_epoch`, `alt_screen` |
| 3 | `Input` | Client → broker | Raw terminal input bytes (writable attach only) |
| 4 | `Output` | Broker → client | Raw PTY output bytes |
| 5 | `Resize` | Client → broker | Nonzero `rows`/`cols` |
| 6 | `Detach` | Client → broker | Graceful disconnect (leaves task running) |
| 7 | `Exit` | Broker → client | Child exit `code` and optional `signal` |
| 8 | `Error` | Broker → client | `code`, `message`, then close |
| 9 | `Ping` | Client → broker | Health / runtime query |
| 10 | `Pong` | Broker → client | Current runtime JSON |
| 11 | `Stop` | Client → broker | Idempotent stop request |
| 12 | `Notice` | Broker → client | `role` / `refresh` updates (writers, size, epoch) |
| 13 | `GuardedInput` | Client → broker | PID-checked input injection (used for shell prompt/idle hooks) |
| 14 | `Expand` | Client → broker | Request expanded scrollback replay up to `limit_bytes` |
| 15 | `Preview` | Broker → client | Structured read-only preview lines + alt-screen/dimensions |

Capabilities (`attach-modes-v1`, `output-byte-queue-v1`, `guarded-input-v1`,
`idle-input-v1`, `snapshot-v1`, `alt-screen-state-v1`, `delta-replay-v1`,
`expand-history-v1`, `preview-stream-v1`) let newer frontends negotiate features
safely with older running brokers across upgrades.

## Testing and releases

Requires Go 1.26+ (CGO disabled for release builds) and Python 3 with `pyte` for
PTY regression scripts.

```sh
make check                    # go vet, go test -race, third-party notice check
make build
python3 -m venv .venv
.venv/bin/pip install -r scripts/requirements-screen.txt
.venv/bin/python scripts/integration.py bin/tdock
```

CI runs the full Go race suite and PTY regression scripts (`integration.py`,
`rename_regression.py`, `screen_regression.py`, `ui_regression.py`,
`connection_modes_regression.py`, `tmux_cli_regression.py`,
`native_session_regression.py`, `theme_regression.py`, `color_regression.py`,
`search_regression.py`, `idle_cpu_regression.py`, `tui_exit_regression.py`,
`detach_keys_regression.py`, `installer_test.py`) on Ubuntu 24.04 and macOS 15.

To build local release archives and Deb/RPM packages (GoReleaser + nFPM):

```sh
make snapshot
```

Tagged releases (`vX.Y.Z`) require release notes at `docs/releases/vX.Y.Z.md`.

## Language packs

Locales live in `internal/i18n/locales/*.json` and are embedded in the binary
(`en`, `zh-CN`, `ja`, `es`, `fr`). To add one:

1. Copy `en.json` to `<locale>.json` and set `code`, `name`, `order`, and optional `aliases`.
2. Translate `messages` and `cli` values while keeping keys and command names intact.
3. Run `go test ./internal/i18n ./internal/config ./internal/tui ./internal/cli`.
