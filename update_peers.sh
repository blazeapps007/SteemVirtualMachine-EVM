#!/usr/bin/env bash
#
# update_peers.sh — rebuild persistent_peers for a running node from the
# network's live node list, leaving this node itself out.
#
# Candidates come from:
#   1. PEERS_RPC (the public SteemVM-Manaslu-81630 RPC): its own node (/status) and every
#      node it is connected to (/net_info) — so validators that join later are
#      picked up without editing this script;
#   2. the nodes this node is connected to now (its own /net_info) and, only if
#      PEERS_RPC is down, the entries config.toml already has, so an outage
#      doesn't shrink a good list to the standing one;
#   3. NODE_IPS + KNOWN_PEERS, the standing list (used even when PEERS_RPC is
#      down). Each IP's node ID comes from, in order: that IP's own RPC (only
#      if public), this node's /net_info, the entry config.toml already has
#      for it (node IDs survive resets — node_key.json is kept), KNOWN_PEERS.
# A candidate is kept only if its p2p port answers from here (3 tries): a node behind
# NAT (a home connection, a local-only machine) can't be dialled, so it is left
# out. Skipped too: this node (by node ID, also while it is stopped, and by IP),
# private addresses, EXCLUDE_IPS, and duplicates (by node ID and by IP).
#
# Patches $STEEMVM_HOME/config/config.toml (and the Instructions/config.toml
# cache). Run by docker-entrypoint.sh on every start of the node container
# (UPDATE_PEERS=0 turns that off) and by update.sh --resync; standalone, add
# --restart to restart the node so the new list takes effect.
#
# Usage: ./update_peers.sh [--restart | --no-restart-hint]
#
# Overridable via env:
#   PEERS_RPC   public CometBFT RPC listing the network (default:
#               https://rpc.steemvmscan.com; empty = standing list only)
#   NODE_IPS    space-separated standing validator IPs
#   KNOWN_PEERS space-separated id@ip:port entries used when nothing else
#               knows an IP's node ID
#   EXCLUDE_IPS space-separated IPs never to add
#   SELF_IP     skip self-detection and use this IP as "self" instead
#   P2P_PORT    p2p port appended to each peer entry (default: 26656)
#   RPC_PORT    RPC port queried for each IP's node ID (default: 26657)
#   LOCAL_RPC   this node's own RPC (default: http://127.0.0.1:$RPC_PORT)
#   STEEMVM_HOME  node home to patch (default: the running node's mount,
#                 else $HOME/.steemvm)
#   CONTAINER   the node container (default: steemvm-node)
#   CHAIN_ID    the network PEERS_RPC and the standing list belong to (default:
#               SteemVM-Manaslu-81630); a node on another chain is left alone
#   P2P_TRIES, P2P_TIMEOUT  tries per p2p port (3) and seconds per try (5)

if [ -z "${BASH_VERSION:-}" ]; then
  if command -v bash >/dev/null 2>&1; then
    exec bash "$0" "$@"
  else
    echo "ERROR: this script requires bash." >&2
    exit 1
  fi
fi

set -euo pipefail

PEERS_RPC="${PEERS_RPC-https://rpc.steemvmscan.com}"
NODE_IPS="${NODE_IPS:-57.131.13.43 45.151.123.214 62.169.19.142}"
KNOWN_PEERS="${KNOWN_PEERS:-11c8b6936ea5ba2f9f102a8dc62c80b731252fc9@57.131.13.43:26656 69992c6fb7310fe8002b33b06bc8e9f4914dec09@45.151.123.214:26656 89af45e442585a00b8a2836680a9f8892497a70d@62.169.19.142:26656}"
EXCLUDE_IPS="${EXCLUDE_IPS:-}"
P2P_PORT="${P2P_PORT:-26656}"
RPC_PORT="${RPC_PORT:-26657}"
LOCAL_RPC="${LOCAL_RPC:-http://127.0.0.1:${RPC_PORT}}"
CONTAINER="${CONTAINER:-steemvm-node}"
CHAIN_ID="${CHAIN_ID:-SteemVM-Manaslu-81630}"
P2P_TRIES="${P2P_TRIES:-3}"
P2P_TIMEOUT="${P2P_TIMEOUT:-5}"

log()  { printf '\033[1;36m==>\033[0m %s\n' "$*"; }
ok()   { printf '\033[1;32m✔\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m!\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31mERROR:\033[0m %s\n' "$*" >&2; exit 1; }

command -v curl >/dev/null 2>&1 || die "curl is required."
command -v jq   >/dev/null 2>&1 || die "jq is required."

RESTART=0 RESTART_HINT=1
case "${1:-}" in
  --restart)         RESTART=1 ;;
  --no-restart-hint) RESTART_HINT=0 ;;
  "") ;;
  *) die "unknown argument: $1 (see the script header for usage)" ;;
esac

# The home the running node mounts wins over a guess from $HOME (sudo).
if [ -z "${STEEMVM_HOME:-}" ]; then
  STEEMVM_HOME="$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/root/.steemvm"}}{{.Source}}{{end}}{{end}}' "$CONTAINER" 2>/dev/null || true)"
  STEEMVM_HOME="${STEEMVM_HOME:-$HOME/.steemvm}"
fi

# A testnet or local chain must not get this network's peers.
NODE_CHAIN="$(jq -r '.chain_id // empty' "$STEEMVM_HOME/config/genesis.json" 2>/dev/null || true)"
if [ -n "$NODE_CHAIN" ] && [ "$NODE_CHAIN" != "$CHAIN_ID" ]; then
  warn "this node runs $NODE_CHAIN, the peer list is for $CHAIN_ID — nothing changed (set CHAIN_ID, PEERS_RPC, NODE_IPS and KNOWN_PEERS for that network)."
  exit 0
fi

# detect_self_ip: prefer matching a known IP against this host's own network
# interfaces (works directly on a VPS/bare-metal box with the public IP
# bound to an interface, no external call needed); fall back to asking a
# public IP-echo service if none of the known IPs are locally bound (e.g.
# behind NAT). SELF_IP env always wins over both.
detect_self_ip() {
  SELF_IP="${SELF_IP:-}"
  [ -n "$SELF_IP" ] && return 0

  local local_ips ip
  local_ips="$( (ip -4 addr show 2>/dev/null || ifconfig 2>/dev/null) | grep -oE '([0-9]{1,3}\.){3}[0-9]{1,3}' || true)"
  for ip in $NODE_IPS; do
    if printf '%s\n' "$local_ips" | grep -qx "$ip"; then
      SELF_IP="$ip"
      return 0
    fi
  done

  SELF_IP="$(curl -fsS --max-time 5 https://api.ipify.org 2>/dev/null || true)"
  [ -n "$SELF_IP" ]
}

fetch_node_id() {
  local ip="$1" resp id
  resp="$(curl -fsS --max-time 5 "http://${ip}:${RPC_PORT}/status" 2>/dev/null)" || return 1
  id="$(printf '%s' "$resp" | jq -r '.result.node_info.id // empty' 2>/dev/null)"
  [ -n "$id" ] || return 1
  printf '%s' "$id"
}

LOCAL_NET_INFO="$(curl -fsS --max-time 5 "${LOCAL_RPC%/}/net_info" 2>/dev/null || true)"
id_from_net_info() {
  local id
  [ -n "$LOCAL_NET_INFO" ] || return 1
  id="$(printf '%s' "$LOCAL_NET_INFO" | jq -r --arg ip "$1" '[.result.peers[]? | select(.remote_ip == $ip) | .node_info.id][0] // empty' 2>/dev/null)"
  [ -n "$id" ] || return 1
  printf '%s' "$id"
}

EXISTING_PEERS="$(cat "$STEEMVM_HOME/config/config.toml" Instructions/config.toml 2>/dev/null | sed -n 's/^persistent_peers = "\(.*\)"/\1/p' | tr ',' '\n' | tr -d ' ' || true)"
id_from_config() {
  local id
  id="$(printf '%s\n' "$EXISTING_PEERS" | awk -F@ -v ip="$1" '{ split($2, a, ":") } a[1] == ip { print $1; exit }')"
  [ -n "$id" ] || return 1
  printf '%s' "$id"
}

id_from_known() {
  local id
  # shellcheck disable=SC2086 # word-split the list on purpose
  id="$(printf '%s\n' $KNOWN_PEERS | awk -F@ -v ip="$1" '{ split($2, a, ":") } a[1] == ip { print $1; exit }')"
  [ -n "$id" ] || return 1
  printf '%s' "$id"
}

# private_ip: an address no other validator can dial.
private_ip() {
  case "$1" in
    10.*|127.*|0.*|192.168.*|169.254.*|172.1[6-9].*|172.2[0-9].*|172.3[01].*) return 0 ;;
    100.6[4-9].*|100.[7-9][0-9].*|100.1[01][0-9].*|100.12[0-7].*) return 0 ;;   # carrier-grade NAT
  esac
  return 1
}

# p2p_open <ip> <port>: the p2p port accepts a TCP connection from here. Several
# tries, so one lost connection doesn't drop a good peer.
# (A subshell, so a timed-out attempt doesn't print "Terminated".)
p2p_open() {
  local try=1
  while :; do
    ( timeout "$P2P_TIMEOUT" bash -c "exec 3<>/dev/tcp/$1/$2" ) 2>/dev/null && return 0
    [ "$try" -ge "$P2P_TRIES" ] && return 1
    try=$((try + 1)); sleep 1
  done
}

# self_id_from_key: this node's ID from its node_key.json (the first 20 bytes
# of the SHA-256 of its public key), so it is known while the node is stopped.
self_id_from_key() {
  local f="$STEEMVM_HOME/config/node_key.json" id
  [ -r "$f" ] || return 1
  id="$(jq -r '.priv_key.value // empty' "$f" 2>/dev/null | base64 -d 2>/dev/null | tail -c 32 | sha256sum | cut -c1-40)"
  # The hash of nothing: the key could not be read.
  [ "$id" != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4" ] || return 1
  printf '%s' "$id"
}

# public_addr <listen_addr> <remote_ip>: a node advertising 0.0.0.0 (or a
# private address) is dialled at the address it connects from.
public_addr() {
  local a="${1#tcp://}" ip port
  ip="${a%:*}" port="${a##*:}"
  [ "$port" = "$a" ] && port="$P2P_PORT"
  case "$ip" in ""|0.0.0.0|"[::]") ip="$2" ;; esac
  if private_ip "$ip" && [ -n "$2" ]; then ip="$2"; fi
  printf '%s:%s' "$ip" "${port:-$P2P_PORT}"
}

if detect_self_ip; then
  ok "This host's IP: $SELF_IP (excluded from its own persistent_peers)"
else
  warn "could not determine this host's own IP — relying on the node ID to exclude this node. Set SELF_IP to override."
  SELF_IP=""
fi
SELF_ID="$(curl -fsS --max-time 5 "${LOCAL_RPC%/}/status" 2>/dev/null | jq -r '.result.node_info.id // empty' 2>/dev/null || true)"
[ -n "$SELF_ID" ] || SELF_ID="$(self_id_from_key || true)"
[ -n "$SELF_ID" ] && ok "This node's ID: $SELF_ID (excluded too)"

# ── candidates: "id ip:port source" lines ───────────────────────────────────
CANDIDATES=""
add_candidate() { CANDIDATES="${CANDIDATES}$1 $2 $3"$'\n'; }

# add_net_info <net_info JSON> <source>
add_net_info() {
  local pid plisten pip
  while read -r pid plisten pip; do
    [ -n "$pid" ] || continue
    add_candidate "$pid" "$(public_addr "$plisten" "$pip")" "$2"
  done < <(printf '%s' "$1" | jq -r '.result.peers[]? | "\(.node_info.id) \(.node_info.listen_addr) \(.remote_ip)"' 2>/dev/null || true)
}

PEERS_RPC_OK=0
if [ -n "$PEERS_RPC" ]; then
  if STATUS="$(curl -fsS --max-time 10 "${PEERS_RPC%/}/status" 2>/dev/null)"; then
    sid="$(printf '%s' "$STATUS" | jq -r '.result.node_info.id // empty')"
    shost="$(printf '%s' "$PEERS_RPC" | sed -E 's#^[a-zA-Z]+://##; s#[:/].*##')"
    saddr="$(public_addr "$(printf '%s' "$STATUS" | jq -r '.result.node_info.listen_addr // empty')" "$shost")"
    [ -n "$sid" ] && add_candidate "$sid" "$saddr" "$PEERS_RPC"
    if NET_INFO="$(curl -fsS --max-time 10 "${PEERS_RPC%/}/net_info" 2>/dev/null)"; then
      PEERS_RPC_OK=1
      add_net_info "$NET_INFO" "$PEERS_RPC/net_info"
    fi
  fi
  [ "$PEERS_RPC_OK" = "1" ] || warn "$PEERS_RPC is unreachable — using this node's own peers, config.toml and the standing list."
  add_net_info "$LOCAL_NET_INFO" "connected to this node now"
fi

for ip in $NODE_IPS; do
  case "$CANDIDATES" in *" $ip:$P2P_PORT "*) continue ;; esac   # listed by a live node above
  if id="$(fetch_node_id "$ip")"; then src="its RPC"
  elif id="$(id_from_net_info "$ip")"; then src="connected to this node now"
  elif id="$(id_from_config "$ip")"; then src="kept from config.toml"
  elif id="$(id_from_known "$ip")"; then src="KNOWN_PEERS"
  else
    warn "$ip -> node ID unknown (RPC private, not connected, not in config.toml), skipping"
    continue
  fi
  add_candidate "$id" "${ip}:${P2P_PORT}" "$src"
done

if [ -n "$PEERS_RPC" ] && [ "$PEERS_RPC_OK" = "0" ]; then
  while IFS=@ read -r id addr; do
    [ -n "$id" ] && [ -n "$addr" ] || continue
    add_candidate "$id" "$addr" "kept from config.toml"
  done <<< "$EXISTING_PEERS"
fi

# ── probe every address at once (a dead one costs the full timeout) ──────────
PROBE_DIR="$(mktemp -d)"
trap 'rm -rf "$PROBE_DIR"' EXIT
while read -r addr; do
  ip="${addr%:*}"
  [ -n "$ip" ] && [ "$ip" != "$SELF_IP" ] && ! private_ip "$ip" || continue
  ( p2p_open "$ip" "${addr##*:}" && : > "$PROBE_DIR/$addr" ) < /dev/null &
done < <(printf '%s' "$CANDIDATES" | awk 'NF { print $2 }' | sort -u)
wait

# ── filter ───────────────────────────────────────────────────────────────────
PEER_LIST="" SEEN_IDS=" " SEEN_IPS=" " SEEN_ADDRS=" "
while read -r id addr src; do
  [ -n "$id" ] || continue
  ip="${addr%:*}"
  # Listed already, or this exact address was tried. Another address of a node
  # that didn't answer is still tried.
  case "$SEEN_IDS" in *" $id "*) continue ;; esac
  case "$SEEN_ADDRS" in *" $id@$addr "*) continue ;; esac
  SEEN_ADDRS="$SEEN_ADDRS$id@$addr "
  if [ "$id" = "$SELF_ID" ] || { [ -n "$SELF_IP" ] && [ "$ip" = "$SELF_IP" ]; }; then
    log "skipping $id@$addr (this node)"; continue
  fi
  case " $EXCLUDE_IPS " in *" $ip "*) log "skipping $id@$addr (EXCLUDE_IPS)"; continue ;; esac
  private_ip "$ip" && { log "skipping $id@$addr (private address)"; continue; }
  case "$SEEN_IPS" in *" $ip "*) log "skipping $id@$addr (another node ID already listed for $ip)"; continue ;; esac
  if [ ! -e "$PROBE_DIR/$addr" ]; then
    warn "skipping $id@$addr ($src): its p2p port doesn't answer from here (behind NAT, or down)"
    continue
  fi
  SEEN_IPS="$SEEN_IPS$ip " SEEN_IDS="$SEEN_IDS$id "
  ok "$id@$addr ($src)"
  PEER_LIST="${PEER_LIST:+$PEER_LIST,}${id}@${addr}"
done <<< "$CANDIDATES"

[ -n "$PEER_LIST" ] || die "no reachable peers found (PEERS_RPC: ${PEERS_RPC:-none}; NODE_IPS: $NODE_IPS)."

log "persistent_peers = \"$PEER_LIST\""

patch_peers() {
  local f="$1"
  [ -f "$f" ] || return 1
  sed -i.bak "s|^persistent_peers = .*|persistent_peers = \"$PEER_LIST\"|" "$f"
  rm -f "$f.bak"
  return 0
}

PATCHED=0
if patch_peers "$STEEMVM_HOME/config/config.toml"; then
  ok "Patched $STEEMVM_HOME/config/config.toml"
  PATCHED=1
fi
# Also keep the local (gitignored) cache in sync, since a genuinely fresh
# node home is seeded from Instructions/config.toml, not from the running
# node's own config.
if patch_peers "Instructions/config.toml"; then
  ok "Patched Instructions/config.toml"
  PATCHED=1
fi

[ "$PATCHED" = "1" ] || warn "found no config.toml to patch (neither \$STEEMVM_HOME/config/config.toml nor Instructions/config.toml exists)."

if [ "$RESTART" = "1" ]; then
  if docker ps --format '{{.Names}}' 2>/dev/null | grep -qx "$CONTAINER"; then
    log "Restarting $CONTAINER so the new peers take effect…"
    docker restart "$CONTAINER" >/dev/null
    ok "Restarted $CONTAINER."
  else
    warn "$CONTAINER isn't running — the new peers apply on its next start."
  fi
elif [ "$RESTART_HINT" = "1" ]; then
  warn "config.toml changes only take effect on restart: ./update_peers.sh --restart (or docker restart $CONTAINER)"
fi
