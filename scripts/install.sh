#!/bin/sh
set -eu
prefix=
if [ "${1:-}" = "--prefix" ]; then
  [ "$#" -ge 3 ] && [ -n "$2" ] || { echo 'usage: install.sh [--prefix DIR] BINARY' >&2; exit 2; }
  prefix=$2
  shift 2
fi
[ -n "$prefix" ] || {
  home=${HOME:?HOME is not set}
  while [ "$home" != "/" ] && [ "${home%/}" != "$home" ]; do
    home=${home%/}
  done
  prefix=${home%/}/.local
}
while [ "$prefix" != "/" ] && [ "${prefix%/}" != "$prefix" ]; do
  prefix=${prefix%/}
done
case "$prefix" in /*) ;; *) prefix=$PWD/$prefix ;; esac
bin_dir=$prefix/bin
if [ "$prefix" = "/" ]; then
  bin_dir=/bin
fi
[ "$#" -eq 1 ] || { echo 'usage: install.sh [--prefix DIR] BINARY' >&2; exit 2; }
binary=$1
case "$binary" in
  */*) ;;
  *) binary="./$binary" ;;
esac
[ -f "$binary" ] && [ -x "$binary" ] || { echo 'binary must be an executable file' >&2; exit 2; }
if [ -e "$bin_dir" ] && [ ! -d "$bin_dir" ]; then
  echo "install path $bin_dir is not a directory" >&2
  exit 2
fi
if [ -d "$bin_dir/tdock" ]; then
  echo "install destination $bin_dir/tdock is a directory" >&2
  exit 2
fi
"$binary" --version
mkdir -p "$bin_dir"
cleanup_stale_stage() {
  for stale in "$bin_dir"/.tdock.*; do
    if [ ! -e "$stale" ] && [ ! -L "$stale" ]; then
      continue
    fi
    rest=${stale##*/.tdock.}
    pid=${rest%%.*}
    case "$pid" in ''|*[!0-9]*) continue ;; esac
    if [ "$pid" = "$$" ]; then
      continue
    fi
    if kill -0 "$pid" 2>/dev/null; then
      continue
    fi
    rm -f "$stale" 2>/dev/null || true
  done
}
cleanup_stale_stage
stage=
cleanup() {
  [ -z "$stage" ] || rm -f "$stage"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
stage=$(mktemp "$bin_dir/.tdock.$$.XXXXXX")
cp "$binary" "$stage"
chmod 0755 "$stage"
mv -f "$stage" "$bin_dir/tdock"
stage=
printf 'Installed %s\n' "$bin_dir/tdock"
