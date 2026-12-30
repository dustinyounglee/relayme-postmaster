#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
case $(docker info --format '{{.Architecture}}') in
  arm64|aarch64) arch=arm64;; x86_64|amd64) arch=amd64;; *) exit 1;;
esac
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -o "$work/v2" ./cmd/postmaster
cp tests/faults.py "$work/"
docker run --rm --network none --memory 1g --tmpfs /data:size=400m -v "$work:/test:ro" "${TEST_IMAGE:-python:3.13-bookworm}" python3 /test/faults.py
