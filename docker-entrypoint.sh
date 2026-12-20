#!/bin/sh
# Entrypoint for the pre-built steemvmd image (see Dockerfile). Runs under
# cosmovisor so the node auto-swaps to a staged upgrade binary exactly at a
# future governance upgrade height. Assumes /workspace is the repo checkout
# (docker-compose.yml bind-mounts it) and /root/.steemvm is the node home.
set -eu

# app.toml/config.toml are per-validator (gitignored). Seed the tracked
# *.example templates into Instructions/ first (moniker/persistent_peers live
# in config.toml — new-validator.sh edits this copy before we ever get here).
[ -f /workspace/Instructions/app.toml ]    || cp /workspace/Instructions/app.toml.example   /workspace/Instructions/app.toml
[ -f /workspace/Instructions/config.toml ] || cp /workspace/Instructions/config.toml.example /workspace/Instructions/config.toml

# Only bootstraps a brand-new identity if the bind-mounted home is genuinely
# empty. An already-bootstrapped validator's real keys/config are never
# touched or regenerated.
FRESH_HOME=0
if [ ! -f /root/.steemvm/config/priv_validator_key.json ]; then
  FRESH_HOME=1
  # `init` always (re)writes its OWN app.toml/config.toml/genesis.json as a
  # side effect of generating priv_validator_key.json on an empty home —
  # config.toml unconditionally regardless of --overwrite, app.toml via the
  # PreRun hook the first time any command touches this home. Left alone,
  # THOSE placeholders silently win over this repo's own Instructions/
  # templates. If a caller (e.g. new-validator.sh, which fetches the live
  # network genesis before this container ever starts) already staged a real
  # genesis.json here, preserve it across the init call (which needs
  # --overwrite so it doesn't choke on a pre-staged file) instead of letting
  # init's own default clobber it.
  [ -f /root/.steemvm/config/genesis.json ] && mv /root/.steemvm/config/genesis.json /root/.steemvm/config/genesis.json.staged
  # The chain-id comes from the network's own genesis, so it can never drift
  # from the genesis.json copied in below.
  CHAIN_ID="$(sed -n 's/^ *"chain_id": *"\([^"]*\)".*/\1/p' /workspace/Instructions/genesis.json | head -1)"
  /root/go/bin/steemvmd init node --chain-id "${CHAIN_ID:-SteemVM-Manaslu-81630}" --home /root/.steemvm --overwrite
  if [ -f /root/.steemvm/config/genesis.json.staged ]; then
    mv /root/.steemvm/config/genesis.json.staged /root/.steemvm/config/genesis.json
  else
    cp /workspace/Instructions/genesis.json /root/.steemvm/config/genesis.json
  fi
  cp /workspace/Instructions/app.toml    /root/.steemvm/config/app.toml
  cp /workspace/Instructions/config.toml /root/.steemvm/config/config.toml
  cp /workspace/Instructions/client.toml /root/.steemvm/config/client.toml
fi

# cosmovisor layout: the launch binary lives in genesis/bin and runs from
# block 1. Refresh genesis/bin on EVERY start, not just when missing, as long
# as cosmovisor hasn't already moved past it via a real coordinated
# software-upgrade governance proposal (checked via the `current` symlink's
# target). Without this, an ad-hoc rebuild-and-restart for a plain bug fix
# (not a version bump — this repo's VERSION string is fixed in the Makefile
# and doesn't change per-commit) would silently keep running whatever binary
# was staged on the node's very first-ever boot, forever, no matter how many
# times the image gets rebuilt — cosmovisor itself never re-checks genesis/bin
# once `current` exists. `current` not existing yet (first-ever boot, before
# cosmovisor has run once) also refreshes, since cosmovisor creates it
# pointing at genesis on its first run.
mkdir -p /root/.steemvm/cosmovisor/genesis/bin
CURRENT_LINK=/root/.steemvm/cosmovisor/current
GENESIS_DIR=/root/.steemvm/cosmovisor/genesis
#
# One exception: a node that HAS chain state and runs a DIFFERENT version from
# genesis/bin keeps it. That is a node whose image was moved to the next
# release before the upgrade height: running the new binary early would make
# x/upgrade halt it ("BINARY UPDATED BEFORE TRIGGER"). Its new binary is only
# staged below, and cosmovisor switches to it at the height. A wiped home
# (reset.sh, update.sh --resync: state-sync to the tip) or a fresh one has no
# application.db and takes the image's binary as before.
VER="$(/root/go/bin/steemvmd version 2>/dev/null || true)"
GENESIS_BIN=/root/.steemvm/cosmovisor/genesis/bin/steemvmd
if [ ! -e "$CURRENT_LINK" ] || [ "$(readlink -f "$CURRENT_LINK" 2>/dev/null)" = "$(readlink -f "$GENESIS_DIR" 2>/dev/null)" ]; then
  GENESIS_VER="$("$GENESIS_BIN" version 2>/dev/null || true)"
  if [ -n "$GENESIS_VER" ] && [ -n "$VER" ] && [ "$GENESIS_VER" != "$VER" ] \
     && [ -d /root/.steemvm/data/application.db ]; then
    echo "entrypoint: this image is steemvmd $VER, the node runs $GENESIS_VER (cosmovisor genesis) — keeping $GENESIS_VER." >&2
    echo "entrypoint: $VER is staged in cosmovisor/upgrades/v$VER and runs when the chain's v$VER upgrade height is reached." >&2
  else
    cp /root/go/bin/steemvmd "$GENESIS_BIN.new" && mv -f "$GENESIS_BIN.new" "$GENESIS_BIN"
  fi
fi
# Stage this image's binary under its own stamped version name too.
# cosmovisor swaps to it only when an on-chain plan of that exact name
# reaches its height, so a mismatched build can't be mis-staged.
if [ -n "$VER" ]; then
  mkdir -p "/root/.steemvm/cosmovisor/upgrades/v$VER/bin"
  cp /root/go/bin/steemvmd "/root/.steemvm/cosmovisor/upgrades/v$VER/bin/steemvmd"
fi

# Refresh persistent_peers from the live network (update_peers.sh leaves out this
# node and nodes behind NAT). Best effort: a failure or timeout keeps the current
# list and never keeps the node from starting. Skipped with UPDATE_PEERS=0, and
# with pex = false: such a node (a validator behind sentries) has a peer list its
# operator chose.
NODE_CONFIG=/root/.steemvm/config/config.toml
if [ "${UPDATE_PEERS:-1}" = 0 ]; then
  echo "entrypoint: UPDATE_PEERS=0 — keeping persistent_peers as it is." >&2
elif grep -q '^pex = false' "$NODE_CONFIG" 2>/dev/null; then
  echo "entrypoint: pex = false — keeping persistent_peers as it is." >&2
elif [ -f /workspace/update_peers.sh ] && command -v curl >/dev/null 2>&1 && command -v jq >/dev/null 2>&1; then
  echo "entrypoint: refreshing persistent_peers (update_peers.sh)…" >&2
  ( cd /workspace && STEEMVM_HOME=/root/.steemvm P2P_TRIES=2 P2P_TIMEOUT=3 \
      timeout 40 bash ./update_peers.sh --no-restart-hint ) >&2 \
    || echo "entrypoint: could not refresh persistent_peers — starting with the current list." >&2
fi

# Explicit 0.0.0.0 bindings on every server regardless of what's baked into
# app.toml/config.toml (CLI flags always win) — this is what makes the ports
# published by docker-compose.yml actually reachable from outside the
# container, matching Instructions/app.toml.example's own bindings.
exec /root/go/bin/cosmovisor run start \
  --home /root/.steemvm \
  --rpc.laddr tcp://0.0.0.0:26657 \
  --grpc.enable --grpc.address 0.0.0.0:9090 \
  --grpc-web.enable \
  --api.enable \
  --json-rpc.enable \
  --json-rpc.address "0.0.0.0:8545" \
  --json-rpc.ws-address "0.0.0.0:8546" \
  --json-rpc.allow-insecure-unlock=false \
  --json-rpc.api "eth,net,web3,txpool,debug" \
  --json-rpc.enable-indexer
