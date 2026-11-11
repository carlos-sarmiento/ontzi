#!/usr/bin/env bash
# Builds the release archive and its checksum file into dist/.
set -euo pipefail
cd "$(dirname "$0")/.."

version=$(python3 scripts/release.py version)
rm -rf dist
mkdir -p dist
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
	-ldflags "-s -w -X main.version=${version}" -o "$stage/ontzi" ./cmd/ontzi
cp README.md VERSION docs/examples/config.yaml "$stage/"
tar -czf "dist/ontzi_${version}_linux_amd64.tar.gz" -C "$stage" ontzi README.md VERSION config.yaml
cd dist
sha256sum "ontzi_${version}_linux_amd64.tar.gz" > SHA256SUMS
