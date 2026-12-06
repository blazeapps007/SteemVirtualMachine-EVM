#!/bin/sh
set -eu
H=/root/.steemvm
BIN=/root/go/bin/steemvmd
PEERS="11c8b6936ea5ba2f9f102a8dc62c80b731252fc9@57.131.13.43:26656,69992c6fb7310fe8002b33b06bc8e9f4914dec09@45.151.123.214:26656,89af45e442585a00b8a2836680a9f8892497a70d@62.169.19.142:26656,634bbfb9ddb43becaf3d8a24e54da12a72496f36@146.0.73.247:26656,4cd501b882d119ec37a229bfda493acf01d79cd5@161.97.101.15:26656,5b8c75d9ddd1277c4a60264552d007300eaea3af@95.216.27.123:26656,e95eba12a1164be18d527f201e33a183c6ea5685@34.231.253.206:26656,3817e46df58dfab1611bb90b9d21e788af304fe6@178.18.250.117:26656,3590939ebcea7613dee5839ed5f40fe43097db0d@142.44.160.3:26656"

# Refuse to serve RPC if an account keyring ever appears in this home.
for d in "$H"/keyring-*; do
  [ -e "$d" ] && { echo "REFUSING TO START: $d holds keys; this is a public RPC node." >&2; exit 1; }
done

if [ ! -f "$H/config/genesis.json" ]; then
  "$BIN" init steemvm-rpc --chain-id SteemVM-Manaslu-81630 --home "$H" >/dev/null 2>&1
  cp /instructions/genesis.json "$H/config/genesis.json"
fi
# Settings are re-applied from the templates on every start.
tr -d '\r' < /instructions/app.toml.example    > "$H/config/app.toml"
tr -d '\r' < /instructions/config.toml.example > "$H/config/config.toml"
sed -i 's/allow-insecure-unlock = true/allow-insecure-unlock = false/; s/^pruning = .*/pruning = "nothing"/' "$H/config/app.toml"
sed -i "s|^persistent_peers = .*|persistent_peers = \"$PEERS\"|" "$H/config/config.toml"
sed -i 's/^moniker = .*/moniker = "steemvm-rpc"/' "$H/config/config.toml"
printf 'chain-id ="SteemVM-Manaslu-81630"\nkeyring-backend = "memory"\noutput = "text"\nnode = "tcp://localhost:26657"\nbroadcast-mode = "sync"\n' > "$H/config/client.toml"

exec "$BIN" start --home "$H" --log_level "${LOG_LEVEL:-warn}" \
  --pruning nothing \
  --rpc.laddr tcp://0.0.0.0:26657 \
  --grpc.enable --grpc.address 0.0.0.0:9090 --grpc-web.enable \
  --api.enable \
  --json-rpc.enable \
  --json-rpc.address 0.0.0.0:8545 \
  --json-rpc.ws-address 0.0.0.0:8546 \
  --json-rpc.api eth,net,web3,txpool,debug \
  --json-rpc.enable-indexer \
  --json-rpc.ws-origins "*" \
  --json-rpc.allow-insecure-unlock=false
