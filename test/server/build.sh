#!/usr/bin/env bash
# Two builds of this checkout: one as it would be released today (no policy
# key), one that trusts a key made here.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p /tmp/built
openssl genpkey -algorithm ed25519 -out /tmp/built/policy-key.pem 2>/dev/null
key="$(openssl pkey -in /tmp/built/policy-key.pem -pubout -outform DER | tail -c 32 | openssl base64 -A)"
build() { CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$1 $2" -o "/tmp/built/updater-$1" ./cmd/payram-updater; }
build v8.0.0 ""
build v8.0.1 "-X github.com/payram/payram-updater/internal/policy.SigningPublicKey=$key"
