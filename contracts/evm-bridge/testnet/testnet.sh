#!/usr/bin/env bash
# Bridge testnet: a copy of mainnet state with five new validators, bridged to a local anvil chain or to
# Sepolia. Keys live outside the repo, in $BASE. Nothing here connects to mainnet or to Steem.
#
#   ./testnet.sh build            compile the testnet node, the oracle and the tool
#   ./testnet.sh create           keys, then the chain from the snapshot volume (snapshot.sh makes that)
#   ./testnet.sh up | down        start or stop the five nodes
#   ./testnet.sh deploy <run>     deploy the bridge, start the oracles ("local", "sepolia" or "bsctest")
#   ./testnet.sh tool <run> ...   run bridgetool (out, back, gas, stake, attack, show)
#   ./testnet.sh cli <run> <n> …  run an operator command as validator n
#   ./testnet.sh oracles <run>    (re)start the oracles; ./testnet.sh logs <n> [lines]
#   ./testnet.sh destroy          delete this testnet's containers and volumes (the keys stay)
set -euo pipefail
export MSYS_NO_PATHCONV=1
HERE=$(cd "$(dirname "$0")" && pwd)
win() { if command -v cygpath >/dev/null; then cygpath -m "$1"; else echo "$1"; fi; }
REPO=$(win "$(cd "$HERE/../../.." && pwd)")
BASE=$(win "${TESTNET_DIR:-$HOME/steemvm-bridge-testnet}")
DEPLOYER_ENV=$(win "${TESTNET_DEPLOYER_ENV:-$HOME/steemvm-bridge-testnet.env}")
CHAIN=SteemVM-Testnet-81631
IMG=steemblazer/steemvmd:v0.0.9
GOIMG=golang:1.26.11-trixie
SNAPSHOT=svm-bridge-testnet-snapshot
BIN=svm-bridge-testnet-bin
P=svm-bridge-testnet
cd "$HERE"

# A run whose .env names a Steem node uses the whole oracle, price votes included; the others only the bridge.
dc() {
  local cmd="bridge run"; ! grep -qs '^ORACLE_STEEM_RPC=' "$HERE/${RUN_NAME:-local}.env" || cmd=""
  KEYS="$BASE" RUN="$BASE/${RUN_NAME:-local}" ORACLE_CMD="$cmd" docker compose "$@"
}
box() { docker run --rm -v $BIN:/bin-testnet:ro "$@"; }
tool() { # tool <run> args…
  local run=$1 cmd=$2; shift 2
  box --network ${P}_default --env-file "$DEPLOYER_ENV" -v "$BASE:/base" -v "$REPO/contracts/evm-bridge/out:/out:ro" \
    --entrypoint /bin-testnet/bridgetool $IMG "$cmd" "/base/$run" "$@"
}
height() { docker run --rm --network ${P}_default --entrypoint curl $IMG -fsS "http://node${1:-1}:26657/status" 2>/dev/null | sed -n 's/.*"latest_block_height":"\([0-9]*\)".*/\1/p'; }

case "${1:-help}" in
build)
  docker volume create $BIN >/dev/null
  docker run --rm -v "$REPO:/src" -w /src -v svm-gomod:/go/pkg/mod -v svm-gobuild:/root/.cache/go-build -v $BIN:/out $GOIMG sh -c '
    go build -tags bridgetestnet -ldflags "-X github.com/cosmos/cosmos-sdk/version.Name=steemvm -X github.com/cosmos/cosmos-sdk/version.AppName=steemvmd -X github.com/cosmos/cosmos-sdk/version.Version=0.0.9-bridge-testnet" -o /out/steemvmd ./cmd/steemvmd &
    go build -o /out/steem-oracle-go ./oracle/go & go build -o /out/bridgetool ./contracts/evm-bridge/tool & wait; ls -la /out'
  ;;
create)
  mkdir -p "$BASE/local"
  cp -n "$HERE/local.json" "$BASE/local/config.json" || true
  [ -f "$BASE/keys.json" ] || {
    cp "$HERE/local.json" "$BASE/config.json"
    box --env-file "$DEPLOYER_ENV" -v "$BASE:/base" --entrypoint /bin-testnet/bridgetool $IMG keys /base
  }
  dc create node1 node2 node3 node4 node5 >/dev/null
  cat > "$BASE/init.sh" <<'I'
set -eu
N=$1; H=/h
[ ! -e $H/data/application.db ] || { echo "node$N exists"; exit 0; }
cp -r ${2}/. $H/
rm -rf $H/data/cs.wal $H/data/snapshots $H/config/addrbook.json $H/config/write-file-atomic*
cp /base/node$N/priv_validator_key.json /base/node$N/node_key.json $H/config/
[ "$2" = /snap ] || cp /base/node$N/priv_validator_state.json $H/data/
[ "$N" != 1 ] || cp /base/node1/priv_validator_state.json $H/data/
C=$H/config/config.toml; A=$H/config/app.toml
PEERS=$(tr ',' '\n' < /base/peers | grep -v "@node$N:" | paste -sd, -)
sed -i -e "s|^persistent_peers = .*|persistent_peers = \"$PEERS\"|" -e 's|^seeds = .*|seeds = ""|' -e 's|^pex = .*|pex = false|' \
  -e 's|^addr_book_strict = .*|addr_book_strict = false|' -e "s|^moniker = .*|moniker = \"bridgeval$N\"|" -e 's|^external_address = .*|external_address = ""|' \
  -e '/^\[statesync\]/,/^\[/{s/^enable = .*/enable = false/}' $C
sed -i -e 's|evm-chain-id = .*|evm-chain-id = 81631|' -e '/^\[json-rpc\]/,/^\[/{s/^\( *\)enable = .*/\1enable = true/}' -e 's|snapshot-interval = .*|snapshot-interval = 0|' $A
I
  docker run --rm -v $SNAPSHOT:/snap:ro -v ${P}_node1:/h -v "$BASE:/base:ro" --entrypoint sh $IMG /base/init.sh 1 /snap
  # One validator signs alone until the other four bond, which stops the chain: two blocks are enough.
  VALOPER=$(cat "$BASE/valoper1")
  docker rm -f ${P}-boot >/dev/null 2>&1 || true
  docker run -d --name ${P}-boot -v $BIN:/bin-testnet:ro -v ${P}_node1:/root/.steemvm -v "$BASE:/base:ro" --entrypoint /bin-testnet/steemvmd $IMG \
    in-place-testnet $CHAIN "$VALOPER" --testnet-plan /base/plan.json --skip-confirmation --mempool.max-txs -1 --home /root/.steemvm >/dev/null
  last=""
  for _ in $(seq 8); do
    sleep 3
    docker inspect -f '{{.State.Running}}' ${P}-boot | grep -q true || { docker logs --tail 40 ${P}-boot; echo "the first node stopped"; exit 1; }
    now=$(docker exec ${P}-boot sh -c "curl -fsS localhost:26657/status | jq -r .result.sync_info.latest_block_height" 2>/dev/null || true)
    [ -z "$now" ] || { echo "height $now"; [ "$now" != "$last" ] || [ "$now" = 0 ] || break; last=$now; }
    sleep 6
  done
  docker logs --tail 15 ${P}-boot
  docker stop -t 30 ${P}-boot >/dev/null; docker rm ${P}-boot >/dev/null
  for n in 2 3 4 5; do
    docker run --rm -v ${P}_node1:/first:ro -v ${P}_node$n:/h -v "$BASE:/base:ro" --entrypoint sh $IMG /base/init.sh $n /first
  done
  for n in 1 2 3 4 5; do box -v ${P}_node$n:/h --entrypoint /bin-testnet/bridgetool $IMG rename /h; done
  ;;
up) dc up -d node1 node2 node3 node4 node5; sleep 15; a=$(height); sleep 15; echo "height $a -> $(height)" ;;
down) dc --profile oracles --profile local stop ;;
deploy)
  RUN_NAME=${2:?run name}; R="$BASE/$RUN_NAME"; mkdir -p "$R"
  [ -f "$R/config.json" ] || cp "$HERE/$RUN_NAME.json" "$R/config.json"
  cp "$BASE/keys.json" "$R/keys.json"
  [ "$RUN_NAME" != local ] || { dc --profile local up -d anvil; sleep 4; . "$DEPLOYER_ENV"
    docker exec ${P}-anvil-1 cast rpc anvil_setBalance "$TESTNET_DEPLOYER_ADDRESS" 0x8ac7230489e80000 >/dev/null; }
  [ -f "$R/deploy.json" ] || tool "$RUN_NAME" deploy
  HUB=$(jq -r .hub "$R/deploy.json" 2>/dev/null || node -p "require('$R/deploy.json').hub")
  { echo "ORACLE_BRIDGE_ENABLED=true"; echo "ORACLE_BRIDGE_HUB=$HUB"; cat "$HERE/$RUN_NAME.env"; } > "$R/oracle.env"
  for n in 1 2 3 4 5; do [ -f "$R/oracle$n.extra.env" ] || echo "ORACLE_RELAYER_ENABLED=false" > "$R/oracle$n.extra.env"; done
  dc --profile oracles up -d oracle1 oracle2 oracle3 oracle4 oracle5
  echo "waiting for the validators to register their bridge keys"; sleep 25
  tool "$RUN_NAME" minter
  ;;
oracles) RUN_NAME=${2:?run name}; shift 2; dc --profile oracles up -d --force-recreate ${@:-oracle1 oracle2 oracle3 oracle4 oracle5} ;;
tool) shift; tool "$@" ;;
cli)
  RUN_NAME=${2:?run name}; N=${3:?validator number}; shift 3; R="$BASE/$RUN_NAME"
  box --network ${P}_default --env-file "$BASE/oracle$N.env" --env-file "$R/oracle.env" -v "$R/state$N:/oracle-data" \
    --entrypoint /bin-testnet/steem-oracle-go $IMG bridge "$@"
  ;;
logs) docker logs --tail "${3:-30}" ${P}-oracle${2:?number}-1 ;;
destroy) RUN_NAME=local dc --profile oracles --profile local down -v ;;
*) sed -n '2,16p' "$0" ;;
esac
