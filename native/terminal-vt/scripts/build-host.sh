#!/usr/bin/env bash
# Build the host C static archive.
set -euo pipefail

SCRIPTS=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$SCRIPTS/common.sh"

fail() { printf 'persona-terminal-vt-host: FAIL %s\n' "$*" >&2; exit 1; }
[[ $# -le 1 ]] || fail "usage: $0 [output_dir]"
case $(uname -m) in
  arm64|aarch64) arch=aarch64 ;;
  x86_64|amd64) arch=x86_64 ;;
  *) fail "unsupported architecture $(uname -m)" ;;
esac

case $(uname -s) in
  Darwin)
    target=$arch-macos
    compiler=(xcrun --sdk macosx clang)
    ;;
  Linux)
    target=$arch-linux-gnu
    compiler=("${CC:-clang}")
    ;;
  MINGW*|MSYS*)
    # Git Bash on Windows, which has no C compiler to rely on: the pinned Zig's clang (zig cc, set below) builds a DLL
    # for the GNU ABI that the JVM loads like any other.
    target=$arch-windows-gnu
    compiler=()
    jni_platform=win32
    jni_library=persona_terminal_vt.dll
    jni_flags=(-shared)
    system_libs=()
    ;;
  *) fail "unsupported host $(uname -s)" ;;
esac

vt_init
OUTPUT=${1:-"$VT_BUILD_DIR/host"}
archive=$(vt_build "$target")
printf 'persona-terminal-vt-host: building C (%s)\n' "$target"

common=(-std=c11 -Wall -Wextra -Werror -Os -fPIC -fvisibility=hidden -pthread -I"$VT_ROOT/c")
if [[ $jni_platform == win32 ]]; then
  compiler=("$VT_ZIG" cc -target "$target")
  # Ghostty's header otherwise declares its API __declspec(dllimport) on Windows; the archive is linked in statically.
  common+=(-DGHOSTTY_STATIC)
  JDK=$(cygpath -m "$JDK")
fi
object="$VT_TMP/persona_terminal_vt.o"
static="$VT_TMP/libpersona_terminal_vt.a"
"${compiler[@]}" "${common[@]}" -I"$VT_SOURCE/include" -c "$VT_ROOT/c/persona_terminal_vt.c" -o "$object"
if [[ $(uname -s) == Darwin ]]; then
  xcrun --sdk macosx libtool -static -D -o "$static" "$object" "$archive"
else
  cp "$archive" "$static"
  "$VT_ZIG" ar rcsD "$static" "$object"
fi

mkdir -p "$OUTPUT"
cp "$static" "$OUTPUT/"
printf 'persona-terminal-vt-host: PASS (%s/libpersona_terminal_vt.a)\n' "$OUTPUT"
