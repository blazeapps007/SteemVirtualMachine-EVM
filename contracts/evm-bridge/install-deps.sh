#!/usr/bin/env bash
# Fetches the two pinned dependencies into lib/ (not committed). Each is checked against its commit.
set -euo pipefail
cd "$(dirname "$0")"
get() { # name repo tag commit
  if [ ! -d "lib/$1" ]; then git clone -q -c advice.detachedHead=false --depth 1 --branch "$3" "$2" "lib/$1"; fi
  local have; have="$(git -C "lib/$1" rev-parse HEAD)"
  if [ "$have" != "$4" ]; then echo "lib/$1 is at $have, expected $4 ($3)" >&2; exit 1; fi
  echo "lib/$1 $3 $have"
}
mkdir -p lib
get openzeppelin-contracts https://github.com/OpenZeppelin/openzeppelin-contracts.git v5.4.0 "${OZ_COMMIT:-c64a1edb67b6e3f4a15cca8909c9482ad33a02b0}"
get forge-std https://github.com/foundry-rs/forge-std.git v1.11.0 "${FS_COMMIT:-8e40513d678f392f398620b3ef2b418648b33e89}"
