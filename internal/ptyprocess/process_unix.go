//go:build linux || darwin

// Package ptyprocess is the only adapter that starts commands and owns a PTY.
package ptyprocess

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/raywcm/taskdock/internal/broker"
	"github.com/raywcm/taskdock/internal/task"
)

type Factory struct{}

var _ broker.Spawner = Factory{}

type Process struct {
	cmd    *exec.Cmd
	master *os.File
}

func (Factory) Start(opts broker.SpawnOptions) (broker.Process, error) {
	if err := opts.Spec.Validate(); err != nil {
		return nil, err
	}
	if err := opts.Size.Validate(); err != nil {
		return nil, err
	}
	if opts.Env == nil {
		return nil, errors.New("launch environment must be explicit")
	}
	// Deliberately not CommandContext: the command lifetime must not follow a client.
	env := sessionEnvironment(opts.Env, opts.Spec, opts.NameFile)
	argv, env := prepareShellPrompt(opts, env)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = opts.Spec.Dir
	cmd.Env = env
	// StartWithSize creates a new session and controlling terminal for the child.
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: opts.Size.Rows, Cols: opts.Size.Cols})
	if err != nil {
		return nil, err
	}
	// The macOS PTY library constructs os.File before setting O_NONBLOCK.
	// Re-wrap a duplicated, already nonblocking FD to register with Go's poller.
	// F_DUPFD_CLOEXEC avoids leaking this descriptor through concurrent execs.
	pollMaster, err := pollableMaster(master)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = master.Close()
		_ = cmd.Wait()
		return nil, err
	}
	_ = master.Close()
	return &Process{cmd: cmd, master: pollMaster}, nil
}

// StartCommand launches an arbitrary command in a fresh pollable PTY sized to
// size without injecting TaskDock session prompt shims. Used by ephemeral
// tab plugins for embedded previews and interactive handoff.
func StartCommand(argv []string, dir string, env []string, size task.Size) (*Process, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("command is required")
	}
	if err := size.Validate(); err != nil {
		return nil, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: size.Rows, Cols: size.Cols})
	if err != nil {
		return nil, err
	}
	pollMaster, err := pollableMaster(master)
	if err != nil {
		_ = SignalSession(cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		_ = master.Close()
		_ = cmd.Wait()
		return nil, err
	}
	_ = master.Close()
	return &Process{cmd: cmd, master: pollMaster}, nil
}

func sessionEnvironment(env []string, spec task.Spec, nameFile string) []string {
	result := make([]string, 0, len(env)+4)
	var terminal string
	colorConfigured := false
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "TDOCK_SESSION", "TDOCK_NAME", "TDOCK_NAME_FILE", "TDOCK_ORIG_ZDOTDIR", "COLUMNS", "LINES":
			continue
		case "TERM":
			_, value, _ := strings.Cut(entry, "=")
			terminal = value
		case "COLORTERM", "NO_COLOR", "FORCE_COLOR", "CLICOLOR", "CLICOLOR_FORCE":
			colorConfigured = true
		}
		result = append(result, entry)
	}
	// SSH commonly forwards TERM alone. Advertise RGB support when xterm-256color
	// is used and the caller did not configure color preferences explicitly.
	if terminal == "xterm-256color" && !colorConfigured {
		result = append(result, "COLORTERM=truecolor")
	}
	result = append(result, "TDOCK_NAME="+spec.Name, "TDOCK_SESSION="+string(spec.ID))
	if nameFile != "" {
		result = append(result, "TDOCK_NAME_FILE="+nameFile)
	}
	return result
}

func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return env[i][len(prefix):], true
		}
	}
	return "", false
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return append(out, prefix+value)
}

// Treat paths as bytes in both shells, including multibyte names. Keep the
// common case free of per-byte work and avoid spawning a process per prompt.
const osc7Shim = `__tdock_cwd() {
  local LC_ALL=C dir="$PWD" out="" c i byte
  case "$dir" in
    *[!a-zA-Z0-9._~/-]*)
      for ((i = 0; i < ${#dir}; i++)); do
        c="${dir:$i:1}"
        case "$c" in
          [a-zA-Z0-9._~/-]) ;;
          *)
            printf -v byte '%d' "'$c"
            printf -v c '%%%02X' "$((byte & 255))"
            ;;
        esac
        out="${out}${c}"
      done
      ;;
    *) out="$dir" ;;
  esac
  printf '\033]7;file://%s%s\007' "$1" "$out"
}
`

// prepareShellPrompt injects a non-intrusive "[<name>] " prompt prefix for
// plain interactive bash and zsh sessions while preserving the user's normal
// shell startup files. Set TDOCK_NO_PROMPT=1 to disable.
func prepareShellPrompt(opts broker.SpawnOptions, env []string) ([]string, []string) {
	argv := opts.Spec.Command
	if len(argv) != 1 || opts.ShellInitDir == "" {
		return argv, env
	}
	if v, ok := envLookup(env, "TDOCK_NO_PROMPT"); ok && v != "" && v != "0" {
		return argv, env
	}
	shell := filepath.Base(argv[0])
	switch shell {
	case "bash":
		if err := os.MkdirAll(opts.ShellInitDir, 0700); err != nil {
			return argv, env
		}
		rcPath := filepath.Join(opts.ShellInitDir, "bashrc")
		const bashShim = `if [ -r /etc/bash.bashrc ]; then . /etc/bash.bashrc; fi
if [ -r "$HOME/.bashrc" ]; then . "$HOME/.bashrc"; fi
` + osc7Shim + `__tdock_escape() {
  local s="$1" out="" c i
  for ((i = 0; i < ${#s}; i++)); do
    c="${s:i:1}"
    case "$c" in
      '\'|'$'|$'\140') out="${out}\\${c}" ;;
      *) out="${out}${c}" ;;
    esac
  done
  printf '%s' "$out"
}
__tdock_prompt() {
  local n="$TDOCK_NAME" e
  if [ -n "$TDOCK_NAME_FILE" ] && [ -r "$TDOCK_NAME_FILE" ]; then
    IFS= read -r n < "$TDOCK_NAME_FILE" || true
  fi
  [ -z "$n" ] && return
  e="$(__tdock_escape "$n")"
  if [ -n "${__TDOCK_PREFIX:-}" ]; then
    PS1="${PS1#"$__TDOCK_PREFIX"}"
  fi
  __TDOCK_PREFIX="[$e] "
  PS1="${__TDOCK_PREFIX}${PS1}"
  __tdock_cwd "${HOSTNAME:-localhost}"
}
if [ -z "${TDOCK_NO_PROMPT:-}" ]; then
  if [ -n "${PROMPT_COMMAND:-}" ]; then
    __tdock_pc="${PROMPT_COMMAND%"${PROMPT_COMMAND##*[![:space:]]}"}"
    __tdock_pc="${__tdock_pc%;}"
    PROMPT_COMMAND="${__tdock_pc:+$__tdock_pc;}__tdock_prompt"
    unset __tdock_pc
  else
    PROMPT_COMMAND="__tdock_prompt"
  fi
fi
`
		if err := os.WriteFile(rcPath, []byte(bashShim), 0600); err != nil {
			return argv, env
		}
		return []string{argv[0], "--rcfile", rcPath, "-i"}, env
	case "zsh":
		if err := os.MkdirAll(opts.ShellInitDir, 0700); err != nil {
			return argv, env
		}
		orig, hadOrig := envLookup(env, "ZDOTDIR")
		const zshenvShim = `if [ -n "${TDOCK_ORIG_ZDOTDIR:-}" ]; then
  [ -r "$TDOCK_ORIG_ZDOTDIR/.zshenv" ] && source "$TDOCK_ORIG_ZDOTDIR/.zshenv"
else
  [ -r "$HOME/.zshenv" ] && source "$HOME/.zshenv"
fi
`
		const zprofileShim = `if [ -n "${TDOCK_ORIG_ZDOTDIR:-}" ]; then
  [ -r "$TDOCK_ORIG_ZDOTDIR/.zprofile" ] && source "$TDOCK_ORIG_ZDOTDIR/.zprofile"
else
  [ -r "$HOME/.zprofile" ] && source "$HOME/.zprofile"
fi
`
		const zshrcShim = `if [ -n "${TDOCK_ORIG_ZDOTDIR+x}" ]; then
  export ZDOTDIR="$TDOCK_ORIG_ZDOTDIR"
  unset TDOCK_ORIG_ZDOTDIR
else
  unset ZDOTDIR
fi
[ -r "${ZDOTDIR:-$HOME}/.zshrc" ] && source "${ZDOTDIR:-$HOME}/.zshrc"
` + osc7Shim + `__tdock_escape() {
  local s="$1" out="" c i sub=0
  [[ -o promptsubst ]] && sub=1
  for ((i = 1; i <= ${#s}; i++)); do
    c="$s[$i]"
    if [ "$c" = '%' ]; then
      out="${out}%%"
    elif [ "$sub" = 1 ]; then
      case "$c" in
        '\'|'$'|$'\140') out="${out}\\${c}" ;;
        *) out="${out}${c}" ;;
      esac
    else
      out="${out}${c}"
    fi
  done
  printf '%s' "$out"
}
__tdock_precmd() {
  local n="$TDOCK_NAME" e
  if [ -n "$TDOCK_NAME_FILE" ] && [ -r "$TDOCK_NAME_FILE" ]; then
    IFS= read -r n < "$TDOCK_NAME_FILE" || true
  fi
  [ -z "$n" ] && return
  e="$(__tdock_escape "$n")"
  if [ -n "${__TDOCK_PREFIX:-}" ]; then
    PROMPT="${PROMPT#"$__TDOCK_PREFIX"}"
  fi
  __TDOCK_PREFIX="[$e] "
  PROMPT="${__TDOCK_PREFIX}${PROMPT}"
  __tdock_cwd "${HOST:-localhost}"
}
if [ -z "${TDOCK_NO_PROMPT:-}" ]; then
  autoload -Uz add-zsh-hook
  add-zsh-hook precmd __tdock_precmd
fi
`
		const zloginShim = `[ -r "${ZDOTDIR:-$HOME}/.zlogin" ] && source "${ZDOTDIR:-$HOME}/.zlogin"
`
		files := map[string]string{
			".zshenv":   zshenvShim,
			".zprofile": zprofileShim,
			".zshrc":    zshrcShim,
			".zlogin":   zloginShim,
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(opts.ShellInitDir, name), []byte(content), 0600); err != nil {
				return argv, env
			}
		}
		if hadOrig {
			env = setEnv(env, "TDOCK_ORIG_ZDOTDIR", orig)
		}
		env = setEnv(env, "ZDOTDIR", opts.ShellInitDir)
		return argv, env
	default:
		return argv, env
	}
}

func pollableMaster(master *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), master.Name()), nil
}

func (p *Process) PID() int { return p.cmd.Process.Pid }

func (p *Process) Read(buf []byte) (int, error) {
	n, err := p.master.Read(buf)
	// Linux PTY masters return EIO after the last slave closes; macOS returns EOF.
	if runtime.GOOS == "linux" && errors.Is(err, syscall.EIO) {
		err = io.EOF
	}
	return n, err
}

func (p *Process) Write(buf []byte) (int, error) {
	if err := p.master.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return 0, err
	}
	return p.master.Write(buf)
}
func (p *Process) Close() error { return p.master.Close() }

func (p *Process) Resize(size task.Size) error {
	if err := size.Validate(); err != nil {
		return err
	}
	sc, err := p.master.SyscallConn()
	if err != nil {
		return err
	}
	ws := &unix.Winsize{Row: size.Rows, Col: size.Cols}
	var ioctlErr error
	if err := sc.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws)
	}); err != nil {
		return err
	}
	return ioctlErr
}

func (p *Process) Wait() (broker.ExitStatus, error) {
	err := p.cmd.Wait()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return broker.ExitStatus{}, err
	}
	status := broker.ExitStatus{Code: p.cmd.ProcessState.ExitCode()}
	if ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		status.Code = 128 + int(ws.Signal())
		status.Signal = ws.Signal().String()
	}
	return status, nil // A non-zero child exit is a result, not a broker failure.
}
