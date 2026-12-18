#!/usr/bin/env bash
# The shared Rust core (native/app-core, docs/plans/plan-rust-core.md): formatting, lints, unit tests, the shared
# fixtures it implements, the generated Swift codecs and the release library.
# No private config, SDKs or devices.
set -euo pipefail
source "$(dirname "$0")/common.sh"
ci_rust_toolchain
cd "$CI_ROOT/native/app-core"
ci_run 'Rust formatting' 300 cargo fmt --all --check
ci_run 'Rust lints' 1200 cargo clippy --locked --all-targets -- -D warnings
ci_run 'Sync driver fixtures and negative checks' 300 cargo test --locked -p persona-core --test sync_driver
ci_run 'Rust tests and shared fixtures' 1200 cargo test --locked
ci_run 'Generated codecs up to date' 900 cargo run --locked --quiet -p persona-core-typegen -- --check
ci_run 'Release library' 1200 cargo build --locked --release -p persona-core-ffi
ci_run 'Independent C ABI client' 300 bash scripts/test-c-abi.sh
