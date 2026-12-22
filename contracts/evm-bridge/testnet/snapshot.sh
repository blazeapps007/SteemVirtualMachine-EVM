#!/bin/sh
# Runs INSIDE a steemvmd v0.0.9 container. State-syncs a new, separate node home from the latest
# mainnet snapshot, follows a few blocks and stops. It only reads from mainnet: the node has a fresh
# key, isn't a validator and holds no funds. testnet.sh then turns the copy into the test chain.
set -eu
H=/root/.steemvm
RPCS="${SNAPSHOT_RPCS:-http://host.docker.internal:26657,https://rpc.steemvmscan.com:443}"
PEERS="${SNAPSHOT_PEERS:?id@host:port of a node that serves snapshots}"
SEED="${RPCS%%,*}"
[ ! -e "$H/data/application.db" ] || { echo "home already has chain data; nothing to do"; exit 0; }

steemvmd init snapshot --chain-id SteemVM-Manaslu-81630 --home "$H" --overwrite >/dev/null 2>&1
cp /repo/Instructions/genesis.json "$H/config/genesis.json"
cp /repo/Instructions/app.toml.example "$H/config/app.toml"
cp /repo/Instructions/config.toml.example "$H/config/config.toml"

LATEST=$(curl -fsS "$SEED/status" | jq -r .result.sync_info.latest_block_height)
TRUST=$(( (LATEST / 1000) * 1000 - 1000 ))
HASH=$(curl -fsS "$SEED/block?height=$TRUST" | jq -r .result.block_id.hash)
echo "mainnet height $LATEST, trust height $TRUST ($HASH)"
C="$H/config/config.toml"
sed -i -e "s|^persistent_peers = .*|persistent_peers = \"$PEERS\"|" \
  -e "/^\[statesync\]/,/^\[/{s/^enable = .*/enable = true/;s|^rpc_servers = .*|rpc_servers = \"$RPCS\"|;s/^trust_height = .*/trust_height = $TRUST/;s/^trust_hash = .*/trust_hash = \"$HASH\"/}" "$C"

steemvmd start --home "$H" >/tmp/node.log 2>&1 &
PID=$!
i=0
while [ $i -lt 180 ]; do
  sleep 5; i=$((i + 1))
  kill -0 $PID 2>/dev/null || { tail -40 /tmp/node.log; echo "node exited"; exit 1; }
  S=$(curl -fsS localhost:26657/status 2>/dev/null) || continue
  B=$(echo "$S" | jq -r .result.sync_info.latest_block_height); U=$(echo "$S" | jq -r .result.sync_info.catching_up)
  E=$(echo "$S" | jq -r .result.sync_info.earliest_block_height)
  [ $((i % 6)) -ne 0 ] || echo "height $B (earliest $E, catching up: $U)"
  if [ "$U" = false ] && [ "$B" -gt $((E + 20)) ]; then
    echo "synced at $B"; kill -TERM $PID; wait $PID || true; exit 0
  fi
done
tail -40 /tmp/node.log; kill -TERM $PID; exit 1
