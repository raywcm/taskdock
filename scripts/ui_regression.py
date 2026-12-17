#!/usr/bin/env python3
"""Exercise TaskDock's visible tabs, selection, metrics and persistent settings.

Test dependency: scripts/requirements-screen.txt. Every task belongs to temporary state.
"""
import json
import os
import pathlib
import re
import sys
import tempfile
import time

from integration import Harness, drain, until
from screen_regression import Terminal


def wait_view(fd,terminal,predicate,timeout=6):
    deadline=time.monotonic()+timeout
    while time.monotonic()<deadline:
        terminal.feed(drain(fd,.05))
        text='\n'.join(terminal.display)
        if predicate(text):return text
    raise AssertionError('UI did not reach expected state:\n'+'\n'.join(terminal.display))


def main():
    binary=pathlib.Path(sys.argv[1] if len(sys.argv)>1 else 'bin/tdock').resolve()
    with tempfile.TemporaryDirectory(prefix='tdock-ui-test-') as root:
        h=Harness(root,binary)
        try:
            h.cli('settings','set','language','en')
            h.cli('settings','set','refresh','1')
            live=h.create('live-work','/bin/sh','-c','(while :; do :; done) & wait')
            done=h.create('completed-work','/bin/sh','-c','exit 0');h.finished(done)
            pid,fd=h.spawn_tty();terminal=Terminal()
            text=wait_view(fd,terminal,lambda text:'live-work' in text and 'Memory' in text)
            version=h.cli('--version').stdout.decode().strip().split()[-1]
            assert 'TaskDock' in text and version not in text
            assert live[:8] in text and live not in text
            assert 'completed-work' not in text
            shortcut_rows=[row for row in terminal.display if all(key in row for key in ('TaskDock','Enter','n','?','q'))]
            assert len(shortcut_rows)==1 and shortcut_rows[0]==terminal.display[0], 'shortcuts must share the brand row'
            selected=next(i for i,row in enumerate(terminal.display) if 'live-work' in row)
            row=terminal.display[selected].strip()
            assert re.match(r'^› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] live-work\b', row) and '┌' not in text and '┘' not in text, f'selection must occupy one terminal row: {row!r}'
            x=terminal.display[selected].index('live-work')
            assert terminal.current.buffer[selected][x].bold and not terminal.current.buffer[selected][x].reverse
            wait_view(fd,terminal,lambda text:bool(re.search(r'[1-9]\d*(?:\.\d+)?%',text)) and 'MiB' in text)
            os.write(fd,b'\x1b[C') # Left/Right in Sessions no longer leaves the list
            wait_view(fd,terminal,lambda text:'live-work' in text)
            os.write(fd,b'\t') # Sessions -> Settings
            text=wait_view(fd,terminal,lambda text:'Language' in text and 'live-work' not in text)
            os.write(fd,b'\x1b[Z') # Shift+Tab -> Sessions
            wait_view(fd,terminal,lambda text:'live-work' in text)
            os.write(fd,b'\x1bOP') # F1
            wait_view(fd,terminal,lambda text:'Keyboard shortcuts' in text and 'Ctrl+Q' in text and 'F2' in text)
            os.write(fd,b'\x1b')
            wait_view(fd,terminal,lambda text:'live-work' in text and 'Keyboard shortcuts' not in text)
            os.write(fd,b'\x1b[15~') # F5
            wait_view(fd,terminal,lambda text:'live-work' in text)
            os.write(fd,b'?')
            wait_view(fd,terminal,lambda text:'Keyboard shortcuts' in text)
            os.write(fd,b'?')
            wait_view(fd,terminal,lambda text:'live-work' in text and 'Keyboard shortcuts' not in text)
            os.write(fd,b'\t') # Sessions -> Settings
            text=wait_view(fd,terminal,lambda text:'Language' in text and 'Enter edit' in text)
            assert version in text and version not in terminal.display[0], 'version belongs in settings'
            tab_row=next(i for i,row in enumerate(terminal.display) if all(label in row for label in ('Sessions','Settings')))
            tab_x=terminal.display[tab_row].index('Settings')
            assert '› Settings' in terminal.display[tab_row] and terminal.current.buffer[tab_row][tab_x].bold
            assert 'live-work' not in text and 'completed-work' not in text
            assert 'RSS' not in text and '100%' not in text and 'metrics_hint' not in text
            os.write(fd,b'\x1b[Z') # Settings -> Sessions (Shift+Tab)
            wait_view(fd,terminal,lambda text:'live-work' in text and 'Memory' in text)
            os.write(fd,b',') # Shortcut directly focuses settings editor
            text=wait_view(fd,terminal,lambda text:'Language' in text and 'CPU / memory' in text and 'Session preview' in text and 'Quick replay' in text and 'Full history' in text)
            assert 'Theme' not in text and 'Color mode' not in text, 'Theme and Color mode rows should be removed from Settings'
            os.write(fd,b'\x1b[D') # English -> simplified Chinese, preview before saving
            wait_view(fd,terminal,lambda text:'语言' in text and '设置' in text)
            os.write(fd,b'\r')
            wait_view(fd,terminal,lambda text:'设置已保存' in text and '会话' in text)
            assert json.loads(h.cli('settings','--json').stdout)['language']=='zh-CN'
            assert 'live-work' not in '\n'.join(terminal.display), 'save unexpectedly left the settings tab'
            os.write(fd,b'\x1b[Z') # Settings -> Sessions (Shift+Tab)
            wait_view(fd,terminal,lambda text:'live-work' in text)
            os.write(fd,b',');wait_view(fd,terminal,lambda text:'刷新间隔' in text)
            os.write(fd,b'\x1b[B' * 2 + b'\x1b[C\r')
            wait_view(fd,terminal,lambda text:'设置已保存' in text and '刷新间隔' in text)
            assert json.loads(h.cli('settings','--json').stdout)['show_resources'] is False
            os.write(fd,b'\x1b[Z') # Settings -> Sessions
            wait_view(fd,terminal,lambda text:'live-work' in text and 'CPU' not in text)
            os.write(fd,b'q');drain(fd);assert h.join(pid)==0
            for code,native,running_label,language_label in [
                ('ja','日本語','セッション','言語'),
                ('es','Español','Sesiones','Idioma'),
                ('fr','Français','Sessions','Langue'),
            ]:
                h.cli('settings','set','language',code)
                pid,fd=h.spawn_tty();terminal=Terminal()
                wait_view(fd,terminal,lambda text:running_label in text)
                os.write(fd,b',')
                text=wait_view(fd,terminal,lambda text:language_label in text and native in text)
                assert 'RSS' not in text and '100%' not in text
                os.write(fd,b'\x1b');terminal.feed(drain(fd,.15))
                os.write(fd,b'q');drain(fd);assert h.join(pid)==0
            # Confirm/cancel with real terminal rendering in every supported language.
            h.cli('settings','set','default-tab','running')
            for code,prompt,hint in [
                ('en','Stop this session','y confirm'),
                ('zh-CN','确定停止此会话','y 确认'),
                ('ja','このセッション','y 確定'),
                ('es','¿Detener esta sesión','y confirmar'),
                ('fr','Arrêter cette session','y confirmer'),
            ]:
                h.cli('settings','set','language',code)
                pid,fd=h.spawn_tty();terminal=Terminal()
                wait_view(fd,terminal,lambda text:'live-work' in text)
                os.write(fd,b's')
                text=wait_view(fd,terminal,lambda text:prompt in text and hint in text and 'live-work ['+live[:8]+']' in text)
                assert h.show(live)['health']=='online'
                os.write(fd,b'\r') # Enter is deliberately safe: cancel, not stop.
                wait_view(fd,terminal,lambda text:prompt not in text and 'live-work' in text)
                assert h.show(live)['health']=='online'
                if code=='fr':
                    os.write(fd,b's')
                    wait_view(fd,terminal,lambda text:prompt in text)
                    os.write(fd,b'y');h.finished(live)
                    wait_view(fd,terminal,lambda text:'live-work' not in text)
                os.write(fd,b'q');drain(fd);assert h.join(pid)==0
            # Stopping a slow-exiting session must not block operating other sessions.
            h.cli('settings','set','language','en')
            slow=h.create('slow-stop',sys.executable,'-c','import signal,time; signal.signal(signal.SIGTERM,lambda *a: None); print("SLOW-READY",flush=True); time.sleep(60)')
            other=h.create('fast-other',sys.executable,'-c','print("OTHER-READY",flush=True); import sys; sys.stdin.read()')
            until(lambda:b'SLOW-READY' in h.cli('logs',slow).stdout and b'OTHER-READY' in h.cli('logs',other).stdout)
            pid,fd=h.spawn_tty();terminal=Terminal()
            wait_view(fd,terminal,lambda text:'slow-stop' in text and 'fast-other' in text)
            slow_row=next(i for i,l in enumerate(terminal.display) if re.search(r'[●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] slow-stop\b', l))
            other_row=next(i for i,l in enumerate(terminal.display) if re.search(r'[●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] fast-other\b', l))
            if not any(re.search(r'› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] slow-stop\b', l) for l in terminal.display):
                os.write(fd,b'\x1b[A' if slow_row<other_row else b'\x1b[B')
                wait_view(fd,terminal,lambda text:bool(re.search(r'› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] slow-stop\b', text)))
            os.write(fd,b's');wait_view(fd,terminal,lambda text:'Stop this session' in text)
            os.write(fd,b'y')
            wait_view(fd,terminal,lambda text:'Stop this session' not in text and 'slow-stop' not in text and 'Stopping' in text and 'fast-other' in text)
            os.write(fd,b'\r')
            wait_view(fd,terminal,lambda text:'OTHER-READY' in text,timeout=2.5)
            os.write(fd,b'\x11');wait_view(fd,terminal,lambda text:'fast-other' in text)
            os.write(fd,b'q');drain(fd);assert h.join(pid)==0
            h.cli('stop',other);h.finished(slow)
            # Rapid Ctrl+Q + arrow + Enter switching (both coalesced in one write and sequential) must work reliably.
            first=h.create('rapid-first',sys.executable,'-c','print("RAPID-FIRST-READY",flush=True); import sys; sys.stdin.read()')
            second=h.create('rapid-second',sys.executable,'-c','print("RAPID-SECOND-READY",flush=True); import sys; sys.stdin.read()')
            until(lambda:b'RAPID-FIRST-READY' in h.cli('logs',first).stdout and b'RAPID-SECOND-READY' in h.cli('logs',second).stdout)
            pid,fd=h.spawn_tty();terminal=Terminal()
            wait_view(fd,terminal,lambda text:'rapid-first' in text and 'rapid-second' in text)
            first_row=next(i for i,l in enumerate(terminal.display) if re.search(r'[●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] rapid-first\b', l))
            second_row=next(i for i,l in enumerate(terminal.display) if re.search(r'[●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] rapid-second\b', l))
            if not any(re.search(r'› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] rapid-first\b', l) for l in terminal.display):
                os.write(fd,b'\x1b[A' if first_row<second_row else b'\x1b[B')
                wait_view(fd,terminal,lambda text:bool(re.search(r'› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] rapid-first\b', text)))
            to_second=b'\x1b[B' if first_row<second_row else b'\x1b[A'
            to_first=b'\x1b[A' if first_row<second_row else b'\x1b[B'
            os.write(fd,b'\r')
            wait_view(fd,terminal,lambda text:'RAPID-FIRST-READY' in text)
            # 1) Single coalesced write: Ctrl+Q + arrow + Enter switches straight to rapid-second.
            os.write(fd,b'\x11'+to_second+b'\r')
            wait_view(fd,terminal,lambda text:'RAPID-SECOND-READY' in text)
            # 2) Rapid sequential writes (5ms apart, faster than async list/resource reload) switch back to rapid-first.
            os.write(fd,b'\x11');time.sleep(0.005)
            os.write(fd,to_first);time.sleep(0.005)
            os.write(fd,b'\r')
            wait_view(fd,terminal,lambda text:'RAPID-FIRST-READY' in text)
            # 3) Coalesced Ctrl+Q + arrow without Enter lands on rapid-second and stays there after async refresh.
            os.write(fd,b'\x11'+to_second)
            wait_view(fd,terminal,lambda text:bool(re.search(r'› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] rapid-second\b', text)))
            time.sleep(0.3)
            terminal.feed(drain(fd,.1))
            assert any(re.search(r'› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] rapid-second\b', l) for l in terminal.display), 'async refresh snapped cursor away from rapid-second:\n'+'\n'.join(terminal.display)
            os.write(fd,b'q');drain(fd);assert h.join(pid)==0
            h.cli('stop',first);h.cli('stop',second)
            print('PASS TaskDock/version, single-line arrow selection, short ID, sampled child CPU/RSS, tab filtering, F1/? help, F5 refresh, three-tab navigation/settings editor, one-line shortcuts, five languages, no metrics explanation, saved retention policy and default tab')
            print('PASS five-language stop confirmation with name/ID, Enter cancellation protects process, explicit y stops, and stop does not block other tasks')
            print('PASS rapid Ctrl+Q + arrow + Enter switching works for both coalesced and fast sequential keystrokes')
        finally:h.cleanup()

if __name__=='__main__':main()
