#!/bin/sh
# Build the tesea image (standalone; shared core in ./core).
# Usage: docker-build.sh [VERSION]
set -eu
APP=tesea
VERSION=${1:-dev}
cd "$(dirname "$0")/.."
STAGE=$(mktemp -d)
trap 'rm -rf "$STAGE"' EXIT INT TERM
cp -a . "$STAGE/$APP"
rm -rf "$STAGE/$APP/bin" "$STAGE/$APP/data" "$STAGE/$APP/pgdata" "$STAGE/$APP/docs"
docker build --build-arg VERSION="$VERSION" -t "$APP:$VERSION" \
  -f "$STAGE/$APP/Dockerfile" "$STAGE/$APP"
