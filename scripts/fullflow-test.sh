#!/bin/sh
# Isolated full-flow tests (A组第2项): two-stage archive chain +
# unlock gates + check-in, fakes only — no upstream, no real
# account, no points. See internal/archiveexec/fullflow_test.go.
#
# Usage: scripts/fullflow-test.sh [extra go test args...]
#   GO=/path/to/go scripts/fullflow-test.sh -v
# Default also runs the neighbouring packages' unit tests that the
# flow串联 (archive monitor, unlock, checkin) — DB-backed tests
# skip without TESEA_TEST_DATABASE_URL (use scripts/test-pg.sh
# for the full PG suite).
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"

# Find a working Go: $GO, PATH, then the dev-VM toolchains.
# (~/workspace/.tools/go is a broken overlay on the dev VM;
#  ~/workspace/.tools/gotc/go is the working go1.27.5.)
if [ -z "${GO:-}" ]; then
  if command -v go >/dev/null 2>&1; then
    GO=go
  elif [ -x "$HOME/workspace/.tools/gotc/go/bin/go" ]; then
    GO="$HOME/workspace/.tools/gotc/go/bin/go"
    # Keep build cache/module cache in the pre-warmed dev dirs.
    : "${GOPATH:=$HOME/workspace/.tools/gopath}"
    : "${GOCACHE:=$HOME/workspace/.tools/gocache}"
    export GOPATH GOCACHE
  else
    echo "fullflow-test: no go toolchain found (set GO=...)" >&2
    exit 2
  fi
fi
echo "fullflow-test: using $($GO version)"

"$GO" test ./internal/archiveexec/ -run 'TestFullFlow' -count=1 "$@"
"$GO" test ./internal/archive/ ./internal/unlock/ ./internal/checkin/ \
  -count=1 "$@"
echo "fullflow-test: OK"
