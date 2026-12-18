#!/usr/bin/env bash
set -euo pipefail
TESTS=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$TESTS/../scripts/common.sh"

vt_init
HOST="$VT_TMP/host"
"$VT_ROOT/scripts/build-host.sh" "$HOST"
case "$(uname -s)" in
  Darwin)
    compiler=(xcrun --sdk macosx clang)
    system_libs=()
    ;;
  Linux)
    compiler=("${CC:-clang}")
    system_libs=(-lm -ldl)
    ;;
  *) exit 2 ;;
esac
python3 -B "$TESTS/recorded-fixture.py" "$VT_ROOT/../../spec/fixtures/terminal/recorded.json" \
  "$VT_TMP/recorded-fixture.inc"
printf 'terminal-vt-test: C wrapper with ASan and UBSan\n'
"${compiler[@]}" -std=c11 -g -O1 -Wall -Wextra -Werror -pthread -fsanitize=address,undefined \
  -fno-sanitize-recover=all -fno-omit-frame-pointer -I"$VT_ROOT/c" -I"$VT_SOURCE/include" -I"$VT_TMP" \
  "$TESTS/test_persona_terminal_vt.c" "$VT_ROOT/c/persona_terminal_vt.c" "$HOST/libpersona_terminal_vt.a" \
  ${system_libs[@]+"${system_libs[@]}"} -o "$VT_TMP/c-tests"
"$VT_TMP/c-tests"
