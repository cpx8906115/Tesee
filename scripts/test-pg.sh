#!/bin/sh
# Run the full test suite against a throwaway local PostgreSQL.
#
# This is the testcontainers alternative for machines without Docker:
# it initdb's a temporary cluster, points TESEA_TEST_DATABASE_URL at
# it, runs `go test ./...` (each DB test creates/drops its own
# database), then stops and deletes the cluster.
#
# PostgreSQL binaries are found via, in order:
#   $PG_BIN_DIR, PATH, ~/workspace/.tools/postgres/bin
# On the dev VM they live in .tools (zonky embedded-postgres binaries,
# PostgreSQL 17.6) because there is no Docker and no system package.
#
# Usage: scripts/test-pg.sh [extra go test args...]
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"

if [ -n "${PG_BIN_DIR:-}" ]; then
  BIN=$PG_BIN_DIR
elif command -v initdb >/dev/null 2>&1; then
  BIN=$(dirname "$(command -v initdb)")
elif [ -x "$HOME/workspace/.tools/postgres/bin/initdb" ]; then
  BIN=$HOME/workspace/.tools/postgres/bin
else
  echo "test-pg: no PostgreSQL binaries found (set PG_BIN_DIR)" >&2
  exit 1
fi

# PostgreSQL refuses to run as root; drop to nobody in that case.
RUN=""
if [ "$(id -u)" = "0" ]; then
  RUN="runuser -u nobody --"
fi

WORK=$(mktemp -d /tmp/tesea-test-pg.XXXXXX)
PORT=$((55432 + $$ % 1000))
cleanup() {
  $RUN env HOME="$WORK" "$BIN/pg_ctl" -D "$WORK/data" -m immediate stop >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT INT TERM

if [ -n "$RUN" ]; then
  chown nobody:nogroup "$WORK"
  # nobody may not be able to traverse $HOME to reach the binaries;
  # stage a copy inside the work dir when needed.
  if ! $RUN test -x "$BIN/initdb" 2>/dev/null; then
    cp -a "$BIN/.." "$WORK/pg"
    chown -R nobody:nogroup "$WORK/pg"
    BIN=$WORK/pg/bin
  fi
fi
$RUN env HOME="$WORK" "$BIN/initdb" -D "$WORK/data" -U tesea --auth=trust --encoding=UTF8 --locale=C.UTF-8 --no-instructions >/dev/null
$RUN env HOME="$WORK" "$BIN/pg_ctl" -D "$WORK/data" -l "$WORK/pg.log" -w \
  -o "-p $PORT -k $WORK -c listen_addresses=127.0.0.1" start >/dev/null

TESEO_CORE_REQUIRE_TEST_DB=1 TESEA_TEST_DATABASE_URL="postgres://tesea@127.0.0.1:$PORT/postgres?sslmode=disable" \
  "${GO:-go}" test ./... "$@"
