#!/bin/sh
# Download and verify an official release, then replace the binary atomically.
set -eu

repo=https://github.com/raywcm/taskdock
prefix=
version=latest

usage() {
  cat <<'EOF'
Usage: install.sh [--version VERSION] [--prefix DIR]

Install the latest tdock release to ~/.local/bin.
  --version VERSION  Install a specific release, for example v0.6.0
  --prefix DIR       Install to DIR/bin without changing shell configuration
  -h, --help         Show this help
EOF
}

fail() { printf 'tdock: %s\n' "$*" >&2; exit 1; }

while [ "$#" -gt 0 ]; do
  case "$1" in
    --version|--prefix)
      [ "$#" -ge 2 ] && [ -n "$2" ] || fail "$1 needs a value"
      case "$1" in --version) version=$2 ;; --prefix) prefix=$2 ;; esac
      shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; fail "unknown argument: $1" ;;
  esac
done

if [ -z "$prefix" ]; then
  home=${HOME:?HOME is not set}
  while [ "$home" != "/" ] && [ "${home%/}" != "$home" ]; do
    home=${home%/}
  done
  prefix=${home%/}/.local
fi
while [ "$prefix" != "/" ] && [ "${prefix%/}" != "$prefix" ]; do
  prefix=${prefix%/}
done
case "$prefix" in /*) ;; *) prefix=$PWD/$prefix ;; esac
bin_dir=$prefix/bin
if [ "$prefix" = "/" ]; then
  bin_dir=/bin
fi
if [ -e "$bin_dir" ] && [ ! -d "$bin_dir" ]; then
  fail "$bin_dir is not a directory"
fi
if [ -d "$bin_dir/tdock" ]; then
  fail "install destination $bin_dir/tdock is a directory"
fi

case "$(uname -s)" in
  Linux) platform=linux ;;
  Darwin) platform=darwin ;;
  *) fail 'supported systems: Linux and macOS' ;;
esac
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) fail 'supported architectures: amd64 and arm64' ;;
esac

command -v curl >/dev/null 2>&1 || fail 'curl is required'
command -v tar >/dev/null 2>&1 || fail 'tar is required'
if command -v sha256sum >/dev/null 2>&1; then
  hash=sha256sum
elif command -v shasum >/dev/null 2>&1; then
  hash=shasum
else
  fail 'sha256sum or shasum is required'
fi

download() {
  curl --fail --silent --show-error --location --retry 3 \
    --connect-timeout 15 --max-time 600 --proto '=https' --proto-redir '=https' "$@"
}
if [ "$version" = latest ]; then
  url=$(download --output /dev/null --write-out '%{url_effective}' "$repo/releases/latest") || fail 'cannot find the latest release'
  case "$url" in
    "$repo/releases/tag/"*) version=${url##*/} ;;
    *) fail 'unexpected latest-release URL' ;;
  esac
fi
case "$version" in v*) ;; *) version=v$version ;; esac
# Keep the tag safe for URLs and paths; only version-shaped tags are accepted.
case "$version" in
  *[!a-zA-Z0-9.+-]*|v|v[!0-9]*) fail 'invalid release version' ;;
esac
case "$version" in v[0-9]*.[0-9]*.[0-9]*) ;; *) fail 'use a version such as v0.6.0' ;; esac

temp_root=${TMPDIR:-/tmp}
cleanup_stale_temp() {
  for stale in "$temp_root"/tdock-install.*; do
    if [ ! -d "$stale" ] || [ -L "$stale" ]; then
      continue
    fi
    rest=${stale##*/tdock-install.}
    pid=${rest%%.*}
    case "$pid" in ''|*[!0-9]*) continue ;; esac
    if [ "$pid" = "$$" ]; then
      continue
    fi
    if kill -0 "$pid" 2>/dev/null; then
      continue
    fi
    rm -rf "$stale" 2>/dev/null || true
  done
}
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
cleanup_stale_temp
temp=$(mktemp -d "$temp_root/tdock-install.$$.XXXXXX")
stage=
cleanup() {
  [ -z "$stage" ] || rm -f "$stage"
  rm -rf "$temp"
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

archive=tdock_${version#v}_${platform}_${arch}.tar.gz
printf 'Downloading tdock %s for %s/%s...\n' "$version" "$platform" "$arch"
download --output "$temp/$archive" "$repo/releases/download/$version/$archive" || fail 'archive download failed'
download --output "$temp/checksums.txt" "$repo/releases/download/$version/checksums.txt" || fail 'checksum download failed'
expected=$(awk -v name="$archive" '$2 == name { print $1; count++ } END { if (count != 1) exit 1 }' "$temp/checksums.txt") || fail 'archive checksum is missing or duplicated'
[ "${#expected}" -eq 64 ] || fail 'invalid SHA-256 checksum'
case "$expected" in *[!0-9a-fA-F]*) fail 'invalid SHA-256 checksum' ;; esac
if [ "$hash" = sha256sum ]; then
  actual=$(sha256sum "$temp/$archive")
else
  actual=$(shasum -a 256 "$temp/$archive")
fi
actual=${actual%% *}
[ "$actual" = "$expected" ] || fail 'SHA-256 verification failed; existing installation was not changed'
tar -xzf "$temp/$archive" -C "$temp" tdock || fail 'cannot extract tdock'
[ -f "$temp/tdock" ] && [ ! -L "$temp/tdock" ] || fail 'invalid binary in archive'
chmod 0755 "$temp/tdock"
"$temp/tdock" --version || fail 'the downloaded binary cannot run on this system'

mkdir -p "$bin_dir"
cleanup_stale_stage
if [ -d "$bin_dir/tdock" ]; then
  fail "install destination $bin_dir/tdock is a directory"
fi
stage=$(mktemp "$bin_dir/.tdock.$$.XXXXXX")
cp "$temp/tdock" "$stage"
chmod 0755 "$stage"
mv -f "$stage" "$bin_dir/tdock"
stage=
printf 'Installed %s\n' "$bin_dir/tdock"
case ":${PATH:-}:" in
  *":$bin_dir:"*) ;;
  *) printf 'Add %s to PATH, then run tdock.\n' "$bin_dir" ;;
esac
