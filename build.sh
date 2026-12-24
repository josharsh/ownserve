#!/bin/sh
# Builds ownserve for this machine, plus the Linux builds that `ownserve relay setup`
# installs on a server.
set -e
cd "$(dirname "$0")"

# Build for the machine's own processor even when the Go toolchain is an emulated one.
case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) arch=$(go env GOARCH) ;;
esac

GOARCH=$arch go build -o ownserve.tmp ./cmd/ownserve && mv ownserve.tmp ownserve
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ownserve-linux-amd64 ./cmd/ownserve
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ownserve-linux-arm64 ./cmd/ownserve
