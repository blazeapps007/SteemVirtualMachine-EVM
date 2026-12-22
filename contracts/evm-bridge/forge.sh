#!/usr/bin/env bash
# Runs forge in the pinned Foundry image, so nothing needs installing. Example: ./forge.sh test
set -euo pipefail
cd "$(dirname "$0")"
IMAGE="${FOUNDRY_IMAGE:-ghcr.io/foundry-rs/foundry@sha256:043752653d5be351c71709091b3db97c4421c907eb40ea294195e7f532aadf46}"
ROOT="$(cd ../.. && (pwd -W 2>/dev/null || pwd))"
MSYS_NO_PATHCONV=1 exec docker run --rm -u root -e HOME=/home/foundry \
  -v "$ROOT:/repo" -v svm-bridge-foundry:/home/foundry/.svm \
  -w /repo/contracts/evm-bridge --entrypoint forge "$IMAGE" "$@"
