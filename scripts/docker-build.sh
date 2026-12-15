#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
docker build --build-arg VERSION="${1:-dev}" -t tesea:${1:-dev} .
