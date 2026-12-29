#!/usr/bin/env python3
"""Verify pure native TTY passthrough, session indicators (banner, prompt, OSC 2),
server-side snapshot recovery, overflow self-healing, and smallest-writer sizing."""

import fcntl
import json
import os
import pathlib
import re
import select
import shutil
import signal
import struct
import subprocess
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
        until(lambda: b"[demo-shell] " in h.cli("logs", ref).stdout, seconds=6)
        h.cli("rename", ref, "renamed-shell")
        pid, fd = h.spawn_tty("attach", ref)
        wait_output(fd, b"[demo-shell] ")
        os.write(fd, b"\r")
        wait_output(fd, b"[renamed-shell] ")
        os.write(fd, b"\x11")
        assert h.join(pid) == 0
        h.cli("stop", ref)
        h.cli("delete", ref)
    finally:
        ENV.clear()
        ENV.update(saved)
    print("PASS interactive bash prompt shows [name] prefix and updates live on rename", flush=True)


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
        # 1. Default quick replay (switch-limit = 64k) loads ~64 KiB on attach,
        # and pressing Ctrl+B e or F11 expands in-place to full burst-limit (512k).
        h.cli("settings", "set", "switch-limit", "64k")
        h.cli("settings", "set", "burst-limit", "512k")
        pid0, fd0 = h.spawn_tty("attach", ref)
        raw64 = wait_output(fd0, b"SNAP-END>", timeout=10)
        os.write(fd0, b"\x02e")
        expanded_ctrl_be = wait_output(fd0, b"SNAP-END>", timeout=10)
        os.write(fd0, b"\x02d")
        assert h.join(pid0) == 0

        pid0b, fd0b = h.spawn_tty("attach", ref)
        raw64b = wait_output(fd0b, b"SNAP-END>", timeout=10)
        os.write(fd0b, b"\x1b[23~")
        expanded_f11 = wait_output(fd0b, b"SNAP-END>", timeout=10)
        os.write(fd0b, b"\x11")
        assert h.join(pid0b) == 0

        # 2. --full attaches directly with burst-limit (128k vs 512k).
        h.cli("settings", "set", "burst-limit", "128k")
        pid1, fd1 = h.spawn_tty("attach", "--full", ref)
        raw128 = wait_output(fd1, b"SNAP-END>", timeout=10)
        os.write(fd1, b"\x11")
        assert h.join(pid1) == 0

        h.cli("settings", "set", "burst-limit", "512k")
        pid2, fd2 = h.spawn_tty("attach", "--full", ref)
        raw512 = wait_output(fd2, b"SNAP-END>", timeout=10)
        os.write(fd2, b"\x11")
        assert h.join(pid2) == 0
    finally:
        h.cli("settings", "set", "switch-limit", "64k")
        h.cli("settings", "set", "burst-limit", "512k")
        h.cli("stop", ref)
        h.cli("delete", ref)

    assert 48 * 1024 <= len(raw64) <= 84 * 1024, f"64k quick replay out of range: {len(raw64)}"
    assert 48 * 1024 <= len(raw64b) <= 84 * 1024, f"64k second quick replay out of range: {len(raw64b)}"
    assert 400 * 1024 <= len(expanded_ctrl_be) <= 540 * 1024, f"Ctrl+B e expand snapshot out of range: {len(expanded_ctrl_be)}"
    assert 400 * 1024 <= len(expanded_f11) <= 540 * 1024, f"F11 expand snapshot out of range: {len(expanded_f11)}"
    assert 96 * 1024 <= len(raw128) <= 150 * 1024, f"128k full snapshot out of range: {len(raw128)}"
    assert 400 * 1024 <= len(raw512) <= 540 * 1024, f"512k full snapshot out of range: {len(raw512)}"
    assert b"ROW-05000" in raw64 and b"ROW-02500" not in raw64
    assert b"ROW-02500" in expanded_ctrl_be and b"ROW-05000" in expanded_ctrl_be
    assert b"ROW-02500" in expanded_f11 and b"ROW-05000" in expanded_f11
    assert b"ROW-05000" in raw128 and b"ROW-05000" in raw512
    assert b"ROW-02500" in raw512 and b"ROW-02500" not in raw128
    print(f"PASS quick replay (64k->{len(raw64)//1024} KiB), Ctrl+B e/F11 expand (->{len(expanded_ctrl_be)//1024}/{len(expanded_f11)//1024} KiB), and --full (128k->{len(raw128)//1024} KiB, 512k->{len(raw512)//1024} KiB)", flush=True)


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


def check_tui_long_spinner_detach_resumes_without_scrollback_reload(h):
    # Simulate agy blinking an in-place spinner for >600 KiB (>512 KiB burst
    # limit) while detached in the TUI. Returning to the same session must update
    # only the viewport incrementally without \x1b[3J or replaying HIST-001.
    trigger = pathlib.Path(h.root) / "spinner-trigger"
    done_flag = pathlib.Path(h.root) / "spinner-done"
    script = "\n".join([
        "import os, sys, time",
        "for i in range(1, 121): sys.stdout.write(f'HIST-{i:03d} ' + 'x'*50 + '\\n')",
        "sys.stdout.write('SPINNER-INIT\\n● working 0')",
        "sys.stdout.flush()",
        f"trig = {str(trigger)!r}",
        f"done = {str(done_flag)!r}",
        "while not os.path.exists(trig): time.sleep(0.05)",
        "for batch in range(10):",
        "    out = []",
        "    for i in range(1800):",
        "        g = '●' if i % 2 == 0 else '○'",
        "        out.append(f'\\x1b[?25l\\r{g} working {batch}-{i}\\x1b[K\\x1b[?25h')",
        "    sys.stdout.write(''.join(out))",
        "    sys.stdout.flush()",
        "    time.sleep(0.05)",
        "sys.stdout.write('\\r● SPINNER-FINAL-OK\\x1b[K')",
        "sys.stdout.flush()",
        "open(done, 'w').write('ok')",
        "input()",
    ])
    ref = h.create("agy-spinner", sys.executable, "-c", script)
    until(lambda: b"SPINNER-INIT" in h.cli("logs", ref).stdout)

    tui_pid, tui_fd = h.spawn_tty()
    tui_term = Terminal()
    wait_view(tui_fd, tui_term, lambda s: "agy-spinner" in s and "Memory" in s)

    # First attach: loads initial scrollback + SPINNER-INIT.
    os.write(tui_fd, b"\r")
    first_raw = wait_output(tui_fd, b"working 0")
    tui_term.feed(first_raw)
    assert b"HIST-001" in first_raw
    os.write(tui_fd, b"\x11")
    wait_view(tui_fd, tui_term, lambda s: "agy-spinner" in s and "Memory" in s)

    # Trigger >650 KiB of in-place spinner redraws while detached in TUI.
    trigger.write_text("go")
    until(lambda: done_flag.exists(), seconds=15)
    time.sleep(0.15)

    # Re-enter agy-spinner: must resume incrementally without clearing scrollback
    # or replaying HIST-001, and with a compact wire payload (<32 KiB).
    os.write(tui_fd, b"\r")
    resume_raw = wait_output(tui_fd, b"SPINNER-FINAL-OK", timeout=10)
    tui_term.feed(resume_raw)
    after_tui = resume_raw.split(b"\x1b[?1049l", 1)[-1]
    assert b"\x1b[3J" not in after_tui and b"\x1b[2J" not in after_tui, after_tui[:200]
    assert b"HIST-001" not in resume_raw, "spinner resume unexpectedly replayed old scrollback"
    assert len(resume_raw) < 32 * 1024, f"expected compact incremental resume, got {len(resume_raw)} bytes"
    assert "SPINNER-FINAL-OK" in "\n".join(tui_term.main.display), tui_term.main.display

    os.write(tui_fd, b"\x11")
    wait_view(tui_fd, tui_term, lambda s: "agy-spinner" in s and "Memory" in s)
    os.write(tui_fd, b"q")
    assert h.join(tui_pid, on_output=tui_term.feed) == 0
    h.cli("stop", ref)
    h.cli("delete", ref)
    print(f"PASS TUI long spinner detach (>650 KiB) resumes incrementally ({len(resume_raw)} B) without scrollback reload", flush=True)


def check_tui_two_phase_viewport_first_and_backfill(h):
    # Emulate a ?2026-capable terminal (iTerm2/Ghostty/WezTerm/Kitty/VS Code)
    # replying to DECRQM ?2026$p + DA1: entering a session with long history must
    # bridge ?2026h across TUI ?1049l, deliver phase 1 (viewport closest to live
    # output) first, and silently backfill full scrollback in phase 2.
    script = (
        "import sys; "
        "[sys.stdout.write(f'HIST-{i:03d} ' + 'x'*50 + '\\n') for i in range(1, 161)]; "
        "sys.stdout.write('TWO-PHASE-PROMPT> '); sys.stdout.flush(); input()"
    )
    ref = h.create("two-phase-sess", sys.executable, "-c", script)
    until(lambda: b"TWO-PHASE-PROMPT>" in h.cli("logs", ref).stdout)

    tui_pid, tui_fd = h.spawn_tty()
    tui_term = Terminal()
    # Answer the startup DECRQM ?2026$p + DA1 probe immediately (without
    # wait_output's 50ms post-match drain) so slow CI runners never miss the
    # 80ms startup probe window.
    probe_raw = bytearray()
    probe_deadline = time.monotonic() + 5.0
    while b"\x1b[?2026$p\x1b[c" not in probe_raw:
        rem = probe_deadline - time.monotonic()
        assert rem > 0, f"timed out waiting for ?2026 probe: {bytes(probe_raw)!r}"
        rlist, _, _ = select.select([tui_fd], [], [], min(0.05, rem))
        if rlist:
            probe_raw += os.read(tui_fd, 4096)
    os.write(tui_fd, b"\x1b[?2026;2$y\x1b[?62;22c")
    tui_term.feed(bytes(probe_raw))
    wait_view(tui_fd, tui_term, lambda s: "two-phase-sess" in s and "Memory" in s)

    # Enter two-phase-sess: phase 1 (viewport closest to live output, ending in
    # ?2026l) must arrive BEFORE phase 2's banner + HIST-001..HIST-160 backfill
    # + second TWO-PHASE-PROMPT>.
    os.write(tui_fd, b"\r")
    raw = wait_output(tui_fd, b"HIST-001", timeout=5)
    idx_bridge = raw.find(b"\x1b[?2026h\x1b[?1049l")
    assert idx_bridge >= 0, f"missing ?2026 exit bridge in output: {raw[:200]!r}"
    p2_deadline = time.monotonic() + 5.0
    while raw[idx_bridge:].count(b"TWO-PHASE-PROMPT>") < 2 and time.monotonic() < p2_deadline:
        raw += drain(tui_fd, 0.05)
    assert raw[idx_bridge:].count(b"TWO-PHASE-PROMPT>") >= 2, (
        f"missing phase 2 prompt: count={raw[idx_bridge:].count(b'TWO-PHASE-PROMPT>')}"
    )

    idx_p1_prompt = raw.find(b"TWO-PHASE-PROMPT>", idx_bridge)
    idx_p1_end = raw.find(b"\x1b[?2026l", idx_p1_prompt)
    idx_p2_banner = raw.find(b"Ctrl+Q or F12 to detach", idx_p1_end)
    idx_hist001 = raw.find(b"HIST-001", idx_p2_banner)
    idx_p2_prompt = raw.find(b"TWO-PHASE-PROMPT>", idx_hist001)
    assert (
        idx_bridge >= 0
        and idx_bridge < idx_p1_prompt < idx_p1_end < idx_p2_banner < idx_hist001 < idx_p2_prompt
    ), (idx_bridge, idx_p1_prompt, idx_p1_end, idx_p2_banner, idx_hist001, idx_p2_prompt)
    assert b"HIST-001" not in raw[idx_bridge:idx_p1_end], "phase 1 unexpectedly included old scrollback"
    tui_term.feed(raw)
    assert "TWO-PHASE-PROMPT>" in "\n".join(tui_term.main.display)

    os.write(tui_fd, b"\x11")
    wait_view(tui_fd, tui_term, lambda s: "two-phase-sess" in s and "Memory" in s)
    os.write(tui_fd, b"q")
    assert h.join(tui_pid, on_output=tui_term.feed) == 0
    h.cli("stop", ref)
    h.cli("delete", ref)
    print("PASS ?2026 terminal bridges TUI exit cleanly, paints viewport first, and backfills full scrollback", flush=True)


def check_main_screen_reflow_on_widen(h):
    ascii_para = (
        "STREAMING-START "
        + " ".join(f"word{i:02d}" for i in range(1, 20))
        + " STREAMING-END"
    )
    cjk_para = "中文流式输出测试：这是一段在窄窗口下没有任何硬换行的长段落，窗口拉宽重新附着后应该完整展开到同一行，不能丢字也不能插入多余换行。"
    script = "\n".join([
        "import sys",
        f"ascii_para = {ascii_para!r}",
        f"cjk_para = {cjk_para!r}",
        "for i in range(1, 25): sys.stdout.write(f'PAD-{i:02d}\\n')",
        "sys.stdout.write(ascii_para + '\\n')",
        "sys.stdout.write(cjk_para + '\\n')",
        "sys.stdout.write('HARD-A\\nHARD-B\\n')",
        "sys.stdout.write('REFLOW-READY> ')",
        "sys.stdout.flush()",
        "input()",
    ])
    ref = h.create("reflow-agent", sys.executable, "-c", script)
    until(lambda: b"REFLOW-READY>" in h.cli("logs", ref).stdout)

    # First attach at narrow 80 cols (the session's creation width): verify the
    # replayed snapshot preserves soft-wrap (no hard CR/LF injected inside).
    p1, f1 = h.spawn_tty("attach", ref)
    raw_narrow = wait_output(f1, b"REFLOW-READY>")
    assert ascii_para.encode() in raw_narrow, raw_narrow
    assert cjk_para.encode("utf-8") in raw_narrow, raw_narrow
    os.write(f1, b"\x11")
    assert h.join(p1) == 0

    # Re-attach from a wider 180-col terminal: both paragraphs must render on
    # single unbroken lines while explicit hard newlines stay separate.
    p2, f2 = h.spawn_tty("attach", ref, size=(30, 180))
    t2 = Terminal(180, 30)
    raw_wide = wait_output(f2, b"REFLOW-READY>")
    t2.feed(raw_wide)
    assert ascii_para.encode() in raw_wide, raw_wide
    assert cjk_para.encode("utf-8") in raw_wide, raw_wide
    rows = [line.rstrip() for line in t2.display]
    assert any(ascii_para in row for row in rows), rows
    assert any(cjk_para in row for row in rows), rows
    hard_a_idx = next(i for i, row in enumerate(rows) if "HARD-A" in row)
    assert "HARD-B" in rows[hard_a_idx + 1], rows[hard_a_idx:hard_a_idx + 3]

    os.write(f2, b"\x11")
    assert h.join(p2) == 0
    h.cli("stop", ref)
    h.cli("delete", ref)
    print("PASS main-screen snapshots preserve soft wraps and reflow ASCII+CJK on widen", flush=True)


def check_browse_live_preview_without_resize(h):
    trigger = pathlib.Path(h.root) / "browse-trigger"
    script = "\n".join([
        "import fcntl, os, struct, sys, termios, time",
        "def sz():",
        "    r, c = struct.unpack('HHHH', fcntl.ioctl(1, termios.TIOCGWINSZ, b'\\x00'*8))[:2]",
        "    return f'{r}x{c}'",
        "sys.stdout.write(f'\\x1b[32mBROWSE-INIT-1\\x1b[0m INIT={sz()}\\n')",
        "sys.stdout.flush()",
        f"while not os.path.exists({str(trigger)!r}): time.sleep(0.02)",
        "sys.stdout.write(f'BROWSE-LIVE-2 SIZE={sz()}\\nPROMPT> ')",
        "sys.stdout.flush()",
        "input()",
    ])
    ref = h.create("browse-live", sys.executable, "-c", script)
    until(lambda: b"BROWSE-INIT-1" in h.cli("logs", ref).stdout)

    # Open TUI on a larger 40x100 terminal: Sessions tab shows golden-ratio preview directly without resizing the 24x80 task.
    pid, fd = h.spawn_tty(size=(40, 100))
    term = Terminal(100, 40)
    try:
        wait_view(fd, term, lambda s: "browse-live" in s and bool(re.search(r"━━ [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] browse-live [━·]", s)) and "BROWSE-INIT-1" in s)
        assert "read-only" not in "\n".join(term.display)

        # Verify Sessions uses golden-ratio lower split (divider sits near row ~18 of 40).
        div_row = next(i for i, line in enumerate(term.display) if re.search(r"━━ [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] browse-live [━·]", line))
        assert 14 <= div_row <= 22, f"unexpected golden-ratio divider row {div_row} in 40-row terminal"

        # Trigger new PTY output while staying on Sessions: live push appears immediately without resizing PTY.
        trigger.write_text("go")
        wait_view(fd, term, lambda s: "BROWSE-LIVE-2" in s and "SIZE=24x80" in s, timeout=3)

        # Enter attaches natively; Ctrl+Q returns straight back to Sessions with live preview.
        os.write(fd, b"\r")
        term.feed(wait_output(fd, b"PROMPT>"))
        os.write(fd, b"\x11")
        wait_view(fd, term, lambda s: "› Sessions" in s and "BROWSE-LIVE-2" in s)

        os.write(fd, b"q")
        assert h.join(pid) == 0
    finally:
        h.cli("stop", ref)
        h.cli("delete", ref)
    print("PASS Sessions tab streams live read-only preview in golden-ratio split with name-only divider and no PTY resize", flush=True)


def check_plugin_tab_live_preview_and_handoff(h):
    plugins_dir = h.state / "plugins"
    plugins_dir.mkdir(parents=True, exist_ok=True)
    plugins_dir.chmod(0o700)
    plugin_script = "\n".join([
        "import fcntl, os, struct, sys, termios, tty",
        "r, c = struct.unpack('HHHH', fcntl.ioctl(1, termios.TIOCGWINSZ, b'\\x00'*8))[:2]",
        "sys.stdout.write(f'\\x1b[?1049h\\x1b[H\\x1b[36mPLUGIN-OK {c}x{r}\\x1b[0m\\r\\n')",
        "sys.stdout.flush()",
        "tty.setraw(0)",
        "while True:",
        "    ch = os.read(0, 1)",
        "    if not ch: break",
        "    sys.stdout.write(f'KEY:{ch.decode(errors=\"ignore\")}\\r\\n')",
        "    sys.stdout.flush()",
    ])
    manifest = plugins_dir / "demo.json"
    manifest.write_text(json.dumps({
        "id": "demo",
        "title": "Monitor",
        "titles": {"en": "Monitor", "zh-CN": "性能"},
        "command": [sys.executable, "-c", plugin_script],
        "order": 10,
    }))
    manifest.chmod(0o600)
    try:
        pid, fd = h.spawn_tty(size=(30, 100))
        term = Terminal(100, 30)
        wait_view(fd, term, lambda s: "Sessions" in s and "Monitor" in s and "Settings" in s)
        os.write(fd, b"\t")  # Sessions -> Monitor (plugin)
        # Viewport height is 30 - 4 = 26 (no wasted empty status row), width = 100.
        wait_view(fd, term, lambda s: "› Monitor" in s and "PLUGIN-OK 100x26" in s, timeout=5)
        # Enter enables in-place control; keys go straight to the plugin; Esc exits control without restarting.
        os.write(fd, b"\r")
        wait_view(fd, term, lambda s: "Controlling plugin" in s, timeout=3)
        os.write(fd, b"k")
        wait_view(fd, term, lambda s: "KEY:k" in s, timeout=3)
        os.write(fd, b"\x1b")
        wait_view(fd, term, lambda s: "Enter control" in s and "KEY:k" in s, timeout=3)
        # Settings can disable the plugin and remove its tab.
        os.write(fd, b",")
        wait_view(fd, term, lambda s: "Plugin · Monitor" in s, timeout=3)
        os.write(fd, b"\x1b[B" * 8 + b"\x1b[C\r")
        wait_view(fd, term, lambda s: "Settings saved" in s and "Monitor" not in term.display[2], timeout=3)
        os.write(fd, b"q")
        assert h.join(pid) == 0
    finally:
        manifest.unlink(missing_ok=True)
        h.cli("settings", "set", "plugin:demo", "on")
    print("PASS Tab Plugin renders live full-width preview, controls in-place with Enter/Esc, and toggles in Settings", flush=True)


def check_auto_name_alert_preview_scroll_and_plugin_cli(h):
    """Auto-generated session names use session1/session2..., detached bell sets/clears alert_at,
    '[' / ']' scrolls the read-only preview pane, and 'tdock plugin add/ls/rm' works."""
    # 1. Auto-generated sequential session names (session1, session2, ...).
    r1 = json.loads(h.cli("new", "--json", "--", "/bin/sh", "-c", "sleep 30").stdout)
    r2 = json.loads(h.cli("new", "--json", "--", "/bin/sh", "-c", "sleep 30").stdout)
    try:
        name1, name2 = r1["spec"]["name"], r2["spec"]["name"]
        assert name1 == "session1", f"expected session1 auto-name, got {name1!r}"
        assert name2 == "session2", f"expected session2 auto-name, got {name2!r}"
    finally:
        h.cli("stop", r1["spec"]["id"])
        h.cli("stop", r2["spec"]["id"])
        h.cli("delete", r1["spec"]["id"])
        h.cli("delete", r2["spec"]["id"])

    # 2. Detached session emitting 40 lines + standalone BEL sets alert_at and scrolls in preview.
    alert_script = (
        "import sys, time\n"
        "for i in range(1, 41):\n"
        "    print(f'SCROLL-LINE-{i:02d}', flush=True)\n"
        "sys.stdout.write('\\a')\n"
        "sys.stdout.flush()\n"
        "time.sleep(30)\n"
    )
    h.cli("new", "-ds", "bell-scroll", "--", sys.executable, "-c", alert_script)
    try:
        until(
            lambda: any(
                item["spec"]["name"] == "bell-scroll"
                and item.get("runtime", {}).get("alert_at")
                and item.get("runtime", {}).get("last_output_at")
                for item in json.loads(h.cli("ls", "--json").stdout)
            ),
            5,
        )
        # Wide TUI shows ★ alert icon, Command/Dir columns (no Status column), divider metadata, and '[' / ']' scrolls preview.
        pid, fd = h.spawn_tty(size=(24, 140))
        term = Terminal(140, 24)
        wait_view(
            fd,
            term,
            lambda s: "★ bell-scroll" in s and "Command" in s and bool(re.search(r"━━ ★ bell-scroll [━·]", s)) and "SCROLL-LINE-40" in s,
            timeout=5,
        )
        os.write(fd, b"[")
        wait_view(fd, term, lambda s: bool(re.search(r"↑\d+", s)) and "SCROLL-LINE-40" not in s, timeout=3)
        os.write(fd, b"]")
        wait_view(fd, term, lambda s: not re.search(r"↑\d+", s) and "SCROLL-LINE-40" in s, timeout=3)
        # Esc on main Sessions list must NOT quit TaskDock.
        os.write(fd, b"\x1b")
        time.sleep(0.15)
        term.feed(drain(fd, 0.05))
        assert "bell-scroll" in "\n".join(term.display), "Esc unexpectedly quit TaskDock"
        os.write(fd, b"q")
        assert h.join(pid) == 0

        # Attaching clears alert_at.
        apid, afd = h.spawn_tty("attach", "bell-scroll", size=(24, 80))
        wait_output(afd, b"SCROLL-LINE-40", timeout=5)
        os.write(afd, b"\x11")
        assert h.join(apid) == 0
        items = [x for x in json.loads(h.cli("ls", "--json").stdout) if x["spec"]["name"] == "bell-scroll"]
        assert items and not items[0].get("runtime", {}).get("alert_at"), f"attach did not clear alert_at: {items}"
    finally:
        h.cli("stop", "bell-scroll")
        h.cli("delete", "bell-scroll")

    # 3. tdock plugin add / ls / rm CLI round-trip.
    add_res = h.cli("plugin", "add", "cli-demo", "--title", "Demo", "--zh", "演示", "--keep-alive", "--", "/bin/sh", "-c", "true")
    assert add_res.returncode == 0, add_res.stderr
    ls_json = json.loads(h.cli("plugin", "ls", "--json").stdout)
    assert any(p["id"] == "cli-demo" and p.get("keep_alive") and p.get("available") for p in ls_json), ls_json
    rm_res = h.cli("plugin", "rm", "cli-demo")
    assert rm_res.returncode == 0, rm_res.stderr
    print("PASS sessionN auto-names, bell alert badge, preview scroll '['/']', and plugin CLI", flush=True)


def check_agent_cli_screen_wait_and_contract(h):
    """Issues #6, #7, #8: tdock screen, logs --lines, send-input auto-pid, wait --exit/--idle,
    ls --state/--running/--resources, has-session --json, --if-exists, and bracketed error codes."""
    # 1. TUI / alt-screen app: tdock screen returns clean rendered screen (no redraw noise) + JSON metadata.
    tui_app = (
        "import sys, time\n"
        "sys.stdout.write('\\x1b[?1049h\\x1b[2J\\x1b[1;1H\\x1b[32mAGENT-HEADER\\x1b[0m')\n"
        "for i in range(6):\n"
        "    sys.stdout.write(f'\\x1b[2;1HWorking {i}\\r')\n"
        "    sys.stdout.flush()\n"
        "    time.sleep(0.03)\n"
        "sys.stdout.write('\\x1b[2;1HREADY-FOR-INPUT\\x1b[K\\x1b[4;1HSTATUS:OK')\n"
        "sys.stdout.flush()\n"
        "line = sys.stdin.readline().strip()\n"
        "sys.stdout.write(f'\\x1b[3;1HGOT:{line}\\x1b[K')\n"
        "sys.stdout.flush()\n"
        "time.sleep(0.2)\n"
        "sys.exit(7)\n"
    )
    tui_id = h.create("agent-tui", sys.executable, "-c", tui_app)
    try:
        # wait --idle waits until the spinner settles on READY-FOR-INPUT.
        idle_res = h.cli("wait", "agent-tui", "--idle", "0.4s", "--timeout", "10s", "--json")
        idle_doc = json.loads(idle_res.stdout)
        assert idle_doc["reason"] == "idle" and idle_doc["state"] == "running", idle_doc

        # tdock screen plain text vs --ansi vs --json.
        plain = h.cli("screen", "agent-tui").stdout.decode()
        assert "AGENT-HEADER" in plain and "READY-FOR-INPUT" in plain and "STATUS:OK" in plain, plain
        assert "\x1b[" not in plain, f"plain screen leaked ANSI: {plain!r}"
        styled = h.cli("screen", "agent-tui", "--ansi").stdout.decode()
        assert "\x1b[32m" in styled, f"styled screen dropped SGR: {styled!r}"
        sdoc = json.loads(h.cli("screen", "agent-tui", "--json").stdout)
        assert sdoc["alt_screen"] is True and sdoc["cols"] > 0 and sdoc["rows"] > 0 and sdoc.get("updated_at"), sdoc
        assert sdoc["cursor_y"] == 3 and sdoc["cursor_x"] == len("STATUS:OK"), sdoc

        # ls --json --resources --running includes foreground_command & foreground_pid > 0.
        ls_running = json.loads(h.cli("ls", "--json", "--running", "--resources").stdout)
        rec = next((r for r in ls_running if r["spec"]["id"] == tui_id), None)
        assert rec is not None and rec.get("resources"), ls_running
        assert rec["resources"].get("foreground_pid", 0) > 0 and rec["resources"].get("foreground_command"), rec["resources"]

        # has-session --json on live session returns exit 0 and running=True.
        has_live = h.cli("has-session", "agent-tui", "--json")
        assert json.loads(has_live.stdout)["running"] is True

        # wait --exit --timeout 0.2s times out with exit code 124 and [timeout].
        to_res = h.cli("wait", "agent-tui", "--exit", "--timeout", "0.2s", check=False)
        assert to_res.returncode == 124 and b"[timeout]" in to_res.stderr, (to_res.returncode, to_res.stderr)

        # send-input with wrong explicit --pid still rejects with [process_changed].
        bad_pid = subprocess.run(
            [str(h.binary), "--state-dir", str(h.state), "send-input", "agent-tui", "--pid", "999999", "--enter"],
            input=b"nope", env=ENV, capture_output=True, timeout=10,
        )
        assert bad_pid.returncode != 0 and b"[process_changed]" in bad_pid.stderr, (bad_pid.returncode, bad_pid.stderr)

        # send-input WITHOUT --pid delivers to current foreground, then wait --exit returns exit code 7.
        send_ok = subprocess.run(
            [str(h.binary), "--state-dir", str(h.state), "send-input", "agent-tui", "--enter"],
            input=b"hello-auto", env=ENV, capture_output=True, timeout=10,
        )
        assert send_ok.returncode == 0, send_ok.stderr
        wait_res = h.cli("wait", "agent-tui", "--exit", "--timeout", "10s", check=False)
        assert wait_res.returncode == 7, (wait_res.returncode, wait_res.stderr)

        # After exit: send-input and screen return clean [not_running], never raw dial unix error.
        ended_send = subprocess.run(
            [str(h.binary), "--state-dir", str(h.state), "send-input", "agent-tui", "--enter"],
            input=b"late", env=ENV, capture_output=True, timeout=10,
        )
        assert ended_send.returncode != 0 and b"[not_running]" in ended_send.stderr and b"dial unix" not in ended_send.stderr, ended_send.stderr
        ended_screen = h.cli("screen", "agent-tui", check=False)
        assert ended_screen.returncode != 0 and b"[not_running]" in ended_screen.stderr and b"dial unix" not in ended_screen.stderr, ended_screen.stderr

        # has-session --json distinguishes exited (with exit_code=7) vs missing (not_found).
        has_exited = h.cli("has-session", "agent-tui", "--json", check=False)
        exited_doc = json.loads(has_exited.stdout)
        assert has_exited.returncode == 1 and exited_doc["exists"] is True and exited_doc["state"] == "exited" and exited_doc["exit_code"] == 7, exited_doc
        has_missing = h.cli("has-session", "no-such-session", "--json", check=False)
        missing_doc = json.loads(has_missing.stdout)
        assert has_missing.returncode == 1 and missing_doc["exists"] is False and missing_doc["reason"] == "not_found", missing_doc

        # ls --state running vs --state exited filters cleanly.
        assert not any(r["spec"]["id"] == tui_id for r in json.loads(h.cli("ls", "--json", "--state", "running").stdout))
        assert any(r["spec"]["id"] == tui_id for r in json.loads(h.cli("ls", "--json", "--state", "exited").stdout))
    finally:
        h.cli("delete", tui_id, check=False)

    # 2. logs --lines N slices exact complete lines without breaking ANSI sequences.
    lines_id = h.create(
        "line-tail",
        sys.executable, "-c",
        "for i in range(1, 11): print(f'\\x1b[36mROW-{i:02d}\\x1b[0m', flush=True)",
    )
    try:
        assert h.cli("wait", lines_id, "--exit", "--timeout", "10s").returncode == 0
        tail3 = h.cli("logs", lines_id, "--lines", "3").stdout.decode().splitlines()
        assert tail3 == ["ROW-08", "ROW-09", "ROW-10"], tail3
        raw2 = h.cli("logs", lines_id, "--raw", "--lines", "2").stdout.decode()
        assert "\x1b[36mROW-09\x1b[0m" in raw2 and "\x1b[36mROW-10\x1b[0m" in raw2 and "ROW-08" not in raw2, raw2
    finally:
        h.cli("delete", lines_id, check=False)

    # 3. new --if-exists error vs reuse.
    u1 = h.cli("new", "-d", "-s", "idemp", "--if-exists", "error", "--", "/bin/sh", "-c", "sleep 20").stdout.decode().strip()
    try:
        dup_err = h.cli("new", "-d", "-s", "idemp", "--if-exists", "error", "--", "/bin/sh", "-c", "sleep 20", check=False)
        assert dup_err.returncode != 0 and b"[already_exists]" in dup_err.stderr, (dup_err.returncode, dup_err.stderr)
        u2 = h.cli("new", "-d", "-s", "idemp", "--if-exists", "reuse", "--", "/bin/sh", "-c", "sleep 20").stdout.decode().strip()
        assert u2 == u1, (u1, u2)
    finally:
        h.cli("stop", u1, check=False)
        h.cli("delete", u1, check=False)

    print("PASS agent CLI: screen, logs --lines, auto-pid send-input, wait --exit/--idle, ls filters/resources, has-session --json, --if-exists, error codes", flush=True)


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
            check_main_screen_reflow_on_widen(h)
            check_reconnect_snapshot_follows_burst_limit(h)
            check_tui_session_switch_and_delta_resume(h)
            check_tui_long_spinner_detach_resumes_without_scrollback_reload(h)
            check_tui_two_phase_viewport_first_and_backfill(h)
            check_browse_live_preview_without_resize(h)
            check_plugin_tab_live_preview_and_handoff(h)
            check_auto_name_alert_preview_scroll_and_plugin_cli(h)
            check_agent_cli_screen_wait_and_contract(h)
        finally:
            h.cleanup()


if __name__ == "__main__":
    main()
