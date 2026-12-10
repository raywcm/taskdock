#!/usr/bin/env python3
"""Verify pure native TTY passthrough, session indicators (banner, prompt, OSC 2),
server-side snapshot recovery, overflow self-healing, and smallest-writer sizing."""

import fcntl
import json
import os
import pathlib
import re
import shutil
import signal
import struct
import sys
import tempfile
import termios
import time

from integration import ENV, Harness, drain, until, wait_output
from screen_regression import Terminal
from ui_regression import wait_view

FIXTURE = r"""
import os
import tty
import signal

name = __import__("sys").argv[1]
tty.setraw(0)


def paint(*args):
    s = os.get_terminal_size(0)
    os.write(1, ("READY-%s\r\nSIZE:%d,%d\r\n" % (name, s.lines, s.columns)).encode())


signal.signal(signal.SIGWINCH, paint)
paint()
while True:
    p = os.read(0, 4096)
    if not p:
        break
    os.write(1, b"INPUT:" + p.hex().encode() + b"\r\n")
"""


def received(h, ref):
    return b"".join(
        bytes.fromhex(part.decode())
        for part in re.findall(rb"INPUT:([0-9a-f]+)", h.cli("logs", ref, "--raw").stdout)
    )


def latest_size(h, ref):
    matches = re.findall(rb"SIZE:(\d+),(\d+)", h.cli("logs", ref, "--raw").stdout)
    assert matches, h.cli("logs", ref, "--raw").stdout
    return int(matches[-1][0]), int(matches[-1][1])


def resize(pid, fd, term, rows, cols):
    term.columns, term.rows = cols, rows
    term.main.resize(lines=rows, columns=cols)
    term.alt.resize(lines=rows, columns=cols)
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
    os.kill(pid, signal.SIGWINCH)


def check_env_and_indicators(h):
    probe = (
        "import os; print('NAME=' + os.environ.get('TDOCK_NAME', ''), "
        "'SESS=' + os.environ.get('TDOCK_SESSION', ''), "
        "'TMUX_PANE=' + os.environ.get('TMUX_PANE', 'NONE')); "
        "import sys; sys.stdout.flush(); input()"
    )
    saved = dict(ENV)
    ENV.pop("TMUX", None)
    ENV.pop("TMUX_PANE", None)
    try:
        ref = h.create("native-env", sys.executable, "-c", probe)
        until(lambda: b"TMUX_PANE=NONE" in h.cli("logs", ref).stdout)
        logs = h.cli("logs", ref).stdout
        assert b"NAME=native-env" in logs, logs
        assert ("SESS=" + ref).encode() in logs, logs
        assert b"TMUX_PANE=NONE" in logs, logs

        # Attach & detach banners + OSC 2 save/set/restore
        pid, fd = h.spawn_tty("attach", ref)
        raw = wait_output(fd, b"NAME=native-env")
        assert b"\x1b[22;2t" in raw and b"\x1b]2;TaskDock \xc2\xb7 native-env [" in raw, raw
        assert b"Ctrl+Q or F12 to detach" in raw, raw
        os.write(fd, b"\x11")
        out = drain(fd, 0.3)
        assert h.join(pid, on_output=lambda b: None) == 0
        # Verify detach restores window title and prints detach notice.
        pid2, fd2 = h.spawn_tty("attach", ref)
        wait_output(fd2, b"TaskDock \xc2\xb7 native-env [")
        os.write(fd2, b"\x1b[24~")
        detach_out = bytearray()
        assert h.join(pid2, on_output=detach_out.extend) == 0
        assert b"\x1b[23;2t" in detach_out, detach_out
        assert b"\x1b[?1049l" not in detach_out, detach_out
        assert b"Detached" in detach_out, detach_out

        # Repeated TUI enter/detach on a main-screen task must not emit ?1049l
        # (which jumps cursor back) or pollute the outer shell with Detached lines.
        tui_pid, tui_fd = h.spawn_tty()
        tui_term = Terminal()
        tui_term.feed(b"OUTER-LINE-0\r\n")
        wait_view(tui_fd, tui_term, lambda s: "native-env" in s and "Memory" in s)
        for _ in range(3):
            os.write(tui_fd, b"\r")
            wait_view(tui_fd, tui_term, lambda s: "NAME=native-env" in s and "Ctrl+Q" in s)
            os.write(tui_fd, b"\x11")
            wait_view(tui_fd, tui_term, lambda s: "native-env" in s and "Memory" in s)
        os.write(tui_fd, b"q")
        assert h.join(tui_pid, on_output=tui_term.feed) == 0
        main_text = "\n".join(tui_term.main.display)
        assert "Detached" not in main_text, main_text
        h.cli("stop", ref)
        h.cli("delete", ref)
    finally:
        ENV.clear()
        ENV.update(saved)
    print("PASS native env (TDOCK_NAME/TDOCK_SESSION, no TMUX_PANE), enter/detach banners and OSC 2 title", flush=True)


def check_shell_prompt_prefix(h):
    bash = shutil.which("bash")
    if not bash:
        print("SKIP bash prompt prefix: bash unavailable", flush=True)
        return
    saved = dict(ENV)
    ENV["HOME"] = str(h.state / "empty-home")
    os.makedirs(ENV["HOME"], exist_ok=True)
    ENV.pop("TDOCK_NO_PROMPT", None)
    try:
        ref = h.create("demo-shell", bash)
        until(lambda: b"(demo-shell) " in h.cli("logs", ref).stdout, seconds=6)
        h.cli("rename", ref, "renamed-shell")
        pid, fd = h.spawn_tty("attach", ref)
        wait_output(fd, b"(demo-shell) ")
        os.write(fd, b"\r")
        wait_output(fd, b"(renamed-shell) ")
        os.write(fd, b"\x11")
        assert h.join(pid) == 0
        h.cli("stop", ref)
        h.cli("delete", ref)
    finally:
        ENV.clear()
        ENV.update(saved)
    print("PASS interactive bash prompt shows (name) prefix and updates live on rename", flush=True)


def check_overflow_self_healing(h):
    # Verify default 512 KB burst limit caps a 2.5 MiB resize-style burst without transferring all 2.5 MiB.
    assert json.loads(h.cli("settings", "--json").stdout)["burst_limit_kb"] == 512
    h.cli("settings", "set", "burst-limit", "1m")
    assert json.loads(h.cli("settings", "--json").stdout)["burst_limit_kb"] == 1024
    h.cli("settings", "set", "burst-limit", "512k")
    assert json.loads(h.cli("settings", "--json").stdout)["burst_limit_kb"] == 512

    burst = r"""
import os, sys, tty
tty.setraw(0)
os.write(1, b"START-BURST\r\n")
line = ("X" * 1000 + "\r\n").encode()
while True:
    cmd = os.read(0, 64)
    if b"SMALL" in cmd:
        for _ in range(2500):  # ~2.5 MiB > 512 KiB default burst limit
            os.write(1, line)
        os.write(1, b"AFTER-SMALL-OK\r\n")
    elif b"GO" in cmd:
        for _ in range(11000):  # ~11 MiB > 8 MiB max outputQueueBytes
            os.write(1, line)
        os.write(1, b"AFTER-BURST-OK\r\n")
    elif b"PING" in cmd:
        os.write(1, b"PONG-STILL-ALIVE\r\n")
"""
    ref = h.create("burst-work", sys.executable, "-c", burst)
    until(lambda: b"START-BURST" in h.cli("logs", ref).stdout)
    pid, fd = h.spawn_tty("attach", ref)
    term = Terminal()
    wait_view(fd, term, lambda s: "START-BURST" in s)
    # Trigger a 2.5 MiB burst while actively reading (simulating Linux sshd's
    # multi-MiB TCP send buffer): leaky-bucket cap must still coalesce >512 KB
    # and resync with a <=512 KB snapshot instead of transferring all 2.5 MiB.
    os.write(fd, b"SMALL")
    small_raw = wait_output(fd, b"AFTER-SMALL-OK", timeout=10)
    term.feed(small_raw)
    assert len(small_raw) < 1200 * 1024, f"512 KB active burst cap did not drop 2.5 MiB burst: got {len(small_raw)} bytes"
    # Trigger an >11 MiB burst and pause reading from fd until the child finishes.
    os.write(fd, b"GO")
    until(lambda: b"AFTER-BURST-OK" in h.cli("logs", ref).stdout, seconds=15)
    # Resume reading: the slow native client must resync instead of disconnecting.
    wait_view(fd, term, lambda s: "AFTER-BURST-OK" in s, timeout=10)
    os.write(fd, b"PING")
    wait_view(fd, term, lambda s: "PONG-STILL-ALIVE" in s, timeout=5)
    os.write(fd, b"\x11")
    assert h.join(pid) == 0
    h.cli("stop", ref)
    h.cli("delete", ref)
    print(f"PASS 512 KB burst limit skipped 2.5 MiB backlog ({len(small_raw)//1024} KiB wire) and >11 MiB burst resyncs without eviction", flush=True)


def check_shared_smallest_window_and_title(h):
    ref = h.create("shared-size", sys.executable, "-c", FIXTURE, "shared")
    until(lambda: b"READY-shared" in h.cli("logs", ref).stdout)
    p1, f1 = h.spawn_tty("attach", ref)
    t1 = Terminal()
    wait_view(f1, t1, lambda s: "READY-shared" in s)
    resize(p1, f1, t1, 40, 120)
    until(lambda: latest_size(h, ref) == (40, 120))

    # Read-only small viewer must not shrink PTY.
    ro, rfd = h.spawn_tty("attach", ref, "-r")
    rt = Terminal()
    wait_view(rfd, rt, lambda s: "Read only" in s)
    time.sleep(0.2)
    assert latest_size(h, ref) == (40, 120)

    # Second smaller writer shrinks PTY to min(40, 24) x min(120, 80) = (24, 80)
    # and updates OSC 2 title on first writer to Shared control.
    p2, f2 = h.spawn_tty("attach", ref)
    t2 = Terminal()
    wait_view(f2, t2, lambda s: "Shared control" in s)
    until(lambda: latest_size(h, ref) == (24, 80))
    raw1 = drain(f1, 0.3)
    assert b"Shared control" in raw1, raw1

    # Detaching smaller writer restores 40x120.
    os.write(f2, b"\x11")
    assert h.join(p2) == 0
    until(lambda: latest_size(h, ref) == (40, 120))

    os.write(rfd, b"\x11")
    assert h.join(ro) == 0
    os.write(f1, b"\x11")
    assert h.join(p1) == 0
    h.cli("stop", ref)
    h.cli("delete", ref)
    print("PASS smallest-writer sizing, read-only isolation, live OSC 2 shared title, and size restoration on detach", flush=True)


def check_small_join_snapshot_resizes_first(h):
    # Ensure a smaller writer joining an existing large alt-screen session does not
    # receive a pre-resize 40x120 snapshot that wraps onto its 24x80 viewport.
    script = r"""
import os, tty, signal
tty.setraw(0)
full = [True]
def paint(*a):
    s = os.get_terminal_size(0)
    if full[0]:
        full[0] = False
        out = "\x1b[?1049h\x1b[2J\x1b[1;1HHDR:" + f"{s.lines}x{s.columns} " + ("=" * max(0, s.columns - 14))
        out += f"\x1b[{s.lines};1HFTR:{s.lines}x{s.columns} " + ("-" * max(0, s.columns - 14))
        os.write(1, out.encode())
    else:
        os.write(1, f"\x1b[1;1HHDR:{s.lines}x{s.columns}\x1b[K\x1b[{s.lines};1HFTR:{s.lines}x{s.columns}\x1b[K".encode())
signal.signal(signal.SIGWINCH, paint)
paint()
while True:
    p = os.read(0, 1024)
    if not p:
        break
    if p == b"R":
        full[0] = True
        paint()
"""
    ref = h.create("small-snap", sys.executable, "-c", script)
    until(lambda: b"HDR:" in h.cli("logs", ref, "--raw").stdout)
    p1, f1 = h.spawn_tty("attach", ref)
    t1 = Terminal(120, 40)
    resize(p1, f1, t1, 40, 120)
    os.write(f1, b"R")
    wait_view(f1, t1, lambda s: "FTR:40x120" in s)

    p2, f2 = h.spawn_tty("attach", ref)
    t2 = Terminal(80, 24)
    wait_view(f2, t2, lambda s: "FTR:24x80" in s)
    assert t2.display[0].startswith("HDR:24x80"), t2.display[0]
    assert t2.display[23].startswith("FTR:24x80"), t2.display[22:24]
    assert not t2.display[22].strip(), t2.display[22]

    os.write(f2, b"\x11")
    assert h.join(p2) == 0
    os.write(f1, b"\x11")
    assert h.join(p1) == 0
    h.cli("stop", ref)
    h.cli("delete", ref)
    print("PASS small-window join resizes shadow snapshot before rendering onto 24x80", flush=True)


def check_main_screen_scrollback_restored_on_reconnect(h):
    script = (
        "import sys; "
        "[sys.stdout.write(f'TURN-{i:03d}\\n') for i in range(1, 121)]; "
        "sys.stdout.write('AGENT-PROMPT> '); sys.stdout.flush(); input()"
    )
    ref = h.create("scrollback-agent", sys.executable, "-c", script)
    until(lambda: b"AGENT-PROMPT>" in h.cli("logs", ref).stdout)
    pid, fd = h.spawn_tty("attach", ref)
    raw = wait_output(fd, b"AGENT-PROMPT>")
    assert b"\x1b[H\x1b[2J\x1b[3J" in raw, raw[:120]
    assert b"\x1b[?2026h" in raw and b"\x1b[?2026l" in raw, raw[:120]
    i1 = raw.find(b"TURN-001")
    i60 = raw.find(b"TURN-060")
    i120 = raw.find(b"TURN-120")
    ip = raw.find(b"AGENT-PROMPT>")
    assert i1 >= 0 and i60 > i1 and i120 > i60 and ip > i120, (i1, i60, i120, ip)
    os.write(fd, b"\x11")
    assert h.join(pid) == 0
    h.cli("stop", ref)
    h.cli("delete", ref)
    print("PASS main-screen reconnect restores bounded scrollback with clean clear and sync output", flush=True)


def check_reconnect_snapshot_follows_burst_limit(h):
    # Emit ~630 KiB across 5,000 lines in paced batches (<256 KiB each) so even
    # -race CI brokers drain every batch into retained scrollback without dropping
    # lines in the async pending ring or exceeding the 2s IPC handshake timeout.
    script = "\n".join([
        "import sys, time",
        "pad = 'a' * 110",
        "for b in range(5):",
        "    for i in range(1, 1001):",
        "        sys.stdout.write(f'ROW-{b*1000+i:05d} {pad}\\n')",
        "    sys.stdout.flush()",
        "    time.sleep(0.5)",
        "sys.stdout.write('SNAP-END> ')",
        "sys.stdout.flush()",
        "input()",
    ])
    ref = h.create("snap-budget", sys.executable, "-c", script)
    until(lambda: b"SNAP-END>" in h.cli("logs", ref).stdout, seconds=15)
    try:
        h.cli("settings", "set", "burst-limit", "128k")
        pid1, fd1 = h.spawn_tty("attach", ref)
        raw128 = wait_output(fd1, b"SNAP-END>", timeout=10)
        os.write(fd1, b"\x11")
        assert h.join(pid1) == 0

        h.cli("settings", "set", "burst-limit", "512k")
        pid2, fd2 = h.spawn_tty("attach", ref)
        raw512 = wait_output(fd2, b"SNAP-END>", timeout=10)
        os.write(fd2, b"\x11")
        assert h.join(pid2) == 0
    finally:
        h.cli("settings", "set", "burst-limit", "512k")
        h.cli("stop", ref)
        h.cli("delete", ref)

    assert 96 * 1024 <= len(raw128) <= 150 * 1024, f"128k reconnect snapshot out of range: {len(raw128)}"
    assert 400 * 1024 <= len(raw512) <= 540 * 1024, f"512k reconnect snapshot out of range: {len(raw512)}"
    assert b"ROW-05000" in raw128 and b"ROW-05000" in raw512
    assert b"ROW-02500" in raw512 and b"ROW-02500" not in raw128
    print(f"PASS reconnect snapshot scales with burst-limit (128k->{len(raw128)//1024} KiB, 512k->{len(raw512)//1024} KiB)", flush=True)


def check_tui_session_switch_and_delta_resume(h):
    # Main-screen session with scrollback + live updates via file trigger, plus an alt-screen session.
    trigger = pathlib.Path(h.root) / "delta-trigger"
    main_script = "\n".join([
        "import os, sys, time",
        "for i in range(1, 81): sys.stdout.write(f'HIST-{i:03d}\\n')",
        "sys.stdout.write('MAIN-LIVE-1\\n'); sys.stdout.flush()",
        f"path = {str(trigger)!r}",
        "while not os.path.exists(path): time.sleep(0.05)",
        "sys.stdout.write('MAIN-DELTA-2\\n'); sys.stdout.flush()",
        "input()",
    ])
    alt_script = (
        "import sys; sys.stdout.write('\\x1b[?1049h\\x1b[2J\\x1b[HALT-ONLY-SCREEN'); "
        "sys.stdout.flush(); input()"
    )
    a_ref = h.create("sess-main", sys.executable, "-c", main_script)
    alt_ref = h.create("sess-alt", sys.executable, "-c", alt_script)
    b_ref = h.create("sess-other", sys.executable, "-c", "import sys; print('OTHER-SESSION-CLEAN', flush=True); input()")
    until(lambda: b"MAIN-LIVE-1" in h.cli("logs", a_ref).stdout)
    until(lambda: b"ALT-ONLY-SCREEN" in h.cli("logs", alt_ref).stdout)
    until(lambda: b"OTHER-SESSION-CLEAN" in h.cli("logs", b_ref).stdout)

    tui_pid, tui_fd = h.spawn_tty()
    tui_term = Terminal()
    wait_view(tui_fd, tui_term, lambda s: "sess-main" in s and "sess-alt" in s and "sess-other" in s)

    def select_and_enter(target_name):
        os.write(tui_fd, b"\x06" + target_name.encode() + b"\r")

    # 1. Enter sess-main first time -> receives clear + scrollback + MAIN-LIVE-1.
    select_and_enter("sess-main")
    first_raw = wait_output(tui_fd, b"MAIN-LIVE-1")
    tui_term.feed(first_raw)
    assert b"\x1b[H\x1b[2J\x1b[3J" in first_raw, first_raw[:120]
    assert b"HIST-001" in first_raw, "first attach should restore scrollback"
    os.write(tui_fd, b"\x11")
    wait_view(tui_fd, tui_term, lambda s: "Memory" in s and "sess-main" in s)

    # 2. Visit alt-screen session -> must NOT clear main screen or print main banner.
    select_and_enter("sess-alt")
    alt_raw = wait_output(tui_fd, b"ALT-ONLY-SCREEN")
    tui_term.feed(alt_raw)
    assert b"\x1b[2J\x1b[3J" not in alt_raw, alt_raw[:120]
    os.write(tui_fd, b"\x11")
    wait_view(tui_fd, tui_term, lambda s: "Memory" in s and "sess-alt" in s)

    # 3. Trigger new output in sess-main while detached, then re-enter sess-main:
    # must resume via delta WITHOUT clearing screen or replaying HIST-001!
    trigger.write_text("go")
    until(lambda: b"MAIN-DELTA-2" in h.cli("logs", a_ref).stdout)
    select_and_enter("sess-main")
    delta_raw = wait_output(tui_fd, b"MAIN-DELTA-2")
    tui_term.feed(delta_raw)
    assert b"\x1b[2J\x1b[3J" not in delta_raw, delta_raw[:120]
    assert b"HIST-001" not in delta_raw, "delta resume unexpectedly replayed scrollback history"
    os.write(tui_fd, b"\x11")
    wait_view(tui_fd, tui_term, lambda s: "Memory" in s and "sess-main" in s)

    # 4. Switch to different main-screen session sess-other -> must clear sess-main completely!
    select_and_enter("sess-other")
    other_raw = wait_output(tui_fd, b"OTHER-SESSION-CLEAN")
    tui_term.feed(other_raw)
    assert b"\x1b[H\x1b[2J\x1b[3J" in other_raw, other_raw[:120]
    main_display = "\n".join(tui_term.main.display)
    assert "OTHER-SESSION-CLEAN" in main_display and "MAIN-LIVE-1" not in main_display and "MAIN-DELTA-2" not in main_display, main_display
    os.write(tui_fd, b"\x11")
    wait_view(tui_fd, tui_term, lambda s: "Memory" in s and "sess-other" in s)
    os.write(tui_fd, b"q")
    assert h.join(tui_pid, on_output=tui_term.feed) == 0
    for ref in (a_ref, alt_ref, b_ref):
        h.cli("stop", ref)
        h.cli("delete", ref)
    print("PASS TUI delta resume skips history reload across alt-screen visits and clears on session switch", flush=True)


def main():
    binary = pathlib.Path(sys.argv[1] if len(sys.argv) > 1 else "bin/tdock").resolve()
    with tempfile.TemporaryDirectory(prefix="tdock-native-") as root:
        h = Harness(root, binary)
        try:
            h.cli("settings", "set", "language", "en")
            check_env_and_indicators(h)
            check_shell_prompt_prefix(h)
            check_overflow_self_healing(h)
            check_shared_smallest_window_and_title(h)
            check_small_join_snapshot_resizes_first(h)
            check_main_screen_scrollback_restored_on_reconnect(h)
            check_reconnect_snapshot_follows_burst_limit(h)
            check_tui_session_switch_and_delta_resume(h)
        finally:
            h.cleanup()


if __name__ == "__main__":
    main()
