#!/bin/sh
set -eu
prefix=
if [ "${1:-}" = "--prefix" ]; then
  [ "$#" -ge 3 ] && [ -n "$2" ] || { echo 'usage: install.sh [--prefix DIR] BINARY' >&2; exit 2; }
  prefix=$2
  shift 2
fi
[ -n "$prefix" ] || prefix="${HOME:?HOME is not set}/.local"
[ "$#" -eq 1 ] || { echo 'usage: install.sh [--prefix DIR] BINARY' >&2; exit 2; }
binary=$1
case "$binary" in
  */*) ;;
  *) binary="./$binary" ;;
esac
[ -f "$binary" ] && [ -x "$binary" ] || { echo 'binary must be an executable file' >&2; exit 2; }
"$binary" --version
mkdir -p "$prefix/bin"
stage=$(mktemp "$prefix/bin/.tdock.XXXXXX")
trap 'test ! -f "$stage" || rm -f "$stage"' EXIT
trap 'exit 1' HUP INT TERM
cp "$binary" "$stage"
chmod 0755 "$stage"
mv -f "$stage" "$prefix/bin/tdock"
printf 'Installed %s\n' "$prefix/bin/tdock"
