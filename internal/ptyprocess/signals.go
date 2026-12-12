package ptyprocess

import (
	"errors"
	"golang.org/x/sys/unix"
	"syscall"
)

// SignalSession covers shell job-control groups as well as the session leader.
// Escaped/daemonized processes are outside the managed terminal session.
func SignalSession(session int, sig syscall.Signal) error {
	if session <= 0 {
		return nil
	}
	pids, err := sessionCandidates()
	if err != nil {
		return err
	}
	var result error
	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		sid, err := unix.Getsid(pid)
		if err != nil || sid != session {
			continue
		}
		if err := unix.Kill(pid, sig); err != nil && !errors.Is(err, unix.ESRCH) {
			result = errors.Join(result, err)
		}
	}
	return result
}
func (p *Process) tiocgpgrp() (int, error) {
	sc, err := p.master.SyscallConn()
	if err != nil {
		return 0, err
	}
	var group int
	var ioctlErr error
	if err := sc.Control(func(fd uintptr) {
		group, ioctlErr = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP)
	}); err != nil {
		return 0, err
	}
	return group, ioctlErr
}

func (p *Process) Redraw() error {
	group, err := p.tiocgpgrp()
	if err != nil {
		return err
	}
	if group <= 0 {
		return nil
	}
	return unix.Kill(-group, unix.SIGWINCH)
}

// ForegroundPID prevents automation from typing into a shell after its program exits.
func (p *Process) ForegroundPID(pid int) bool {
	if pid <= 0 {
		return false
	}
	session, err := unix.Getsid(pid)
	if err != nil || session != p.cmd.Process.Pid {
		return false
	}
	group, err := unix.Getpgid(pid)
	if err != nil {
		return false
	}
	foreground, err := p.tiocgpgrp()
	return err == nil && foreground == group
}
