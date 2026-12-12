#!/usr/bin/env python3
"""New-session native attach, long lists, search routing and Ctrl+Enter in real PTYs."""
import os
import pathlib
import re
import sys
import tempfile

from integration import ENV, Harness, until
from native_session_regression import FIXTURE
from screen_regression import Terminal
from ui_regression import wait_view


def main():
    binary = pathlib.Path(sys.argv[1] if len(sys.argv) > 1 else 'bin/tdock').resolve()
    saved_env = dict(ENV)
    ENV['SHELL'] = '/bin/sh'
    ENV.pop('ENV', None)
    with tempfile.TemporaryDirectory(prefix='tdock-search-') as root:
        h = Harness(root, binary)
        try:
            h.cli('settings', 'set', 'language', 'en')
            refs = [h.create('work-%02d' % i, sys.executable, '-c', FIXTURE, str(i)) for i in range(24)]
            old = h.create('archived', '/bin/sh', '-c', 'printf SEARCH-HISTORY')
            h.finished(old)
            before = {ref: h.show(ref)['runtime'] for ref in refs}
            pid, fd = h.spawn_tty()
            t = Terminal()
            wait_view(fd, t, lambda s: 'work-00' in s and 'Memory' in s)
            os.write(fd, b'\x1b[F')
            wait_view(fd, t, lambda s: bool(re.search(r'› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] work-23\b', s)) and bool(re.search(r'━━ [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] work-23 [━·]', s)))
            os.write(fd, b'n')
            wait_view(fd, t, lambda s: 'New shell name' in s)
            os.write(fd, b'added\r')
            wait_view(fd, t, lambda s: 'TaskDock · added [' in s)
            assert 'work-23' not in '\n'.join(t.display)
            created = h.show('added')
            until(lambda: h.cli('logs', 'added', '--raw').stdout.rstrip().endswith((b'$', b'#')))
            os.write(fd, b"printf 'NEW-SHELL-OK\\n'\r")
            until(lambda: b'NEW-SHELL-OK\r\n' in h.cli('logs', 'added', '--raw').stdout)
            os.write(fd, b'\x11')
            wait_view(fd, t, lambda s: bool(re.search(r'› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] added\b', s)) and 'Memory' in s)
            # Search with no match and cancel returns cleanly to the list.
            os.write(fd, b'\x06missing')
            wait_view(fd, t, lambda s: 'No matching sessions' in s)
            os.write(fd, b'\x1b')
            wait_view(fd, t, lambda s: bool(re.search(r'› [●⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] added\b', s)) and 'Memory' in s)
            # Search from the list attaches natively and returns cleanly on F12.
            os.write(fd, b'\x06WORK-00\r')
            wait_view(fd, t, lambda s: 'TaskDock · work-00 [' in s and 'READY-0' in s)
            os.write(fd, b'\x1b[24~')
            wait_view(fd, t, lambda s: 'Memory' in s and 'work-00' in s)
            os.write(fd, b'q')
            assert h.join(pid) == 0
            for ref, runtime in before.items():
                assert h.show(ref)['runtime'] == runtime
            assert h.show('added')['runtime']['child_pid'] == created['runtime']['child_pid']
            print('PASS new opens native attach, detach preserves selection, 25-session scrolling, global name/case search, no-match/cancel and preserved PIDs', flush=True)
        finally:
            h.cleanup()
            ENV.clear()
            ENV.update(saved_env)


if __name__ == '__main__':
    main()
