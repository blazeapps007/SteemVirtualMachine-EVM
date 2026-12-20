#!/usr/bin/env bash
#
# update.sh — keep a validator on the network's software, the cosmovisor way.
#
# Usage: ./update.sh [branch-or-tag] [--stage vX.Y.Z] [--resync [--yes]]
#                    [--docker | --bare-metal]
#
#   (no arguments)  The normal update. Never resets, never re-syncs:
#                     1. pulls this checkout (scripts, compose file, docs);
#                     2. asks the chain whether a software upgrade is
#                        scheduled, and if so stages that exact version's
#                        binary into cosmovisor's upgrade slot. The node keeps
#                        running; at the upgrade height cosmovisor switches to
#                        the staged binary by itself;
#                     3. if the node already halted at an upgrade height
#                        without the binary, stages it, points cosmovisor at it
#                        and restarts the node once;
#                     4. moves the oracle (the go/python/js container that runs
#                        here, in either mode) to this release's image right
#                        away (it is not consensus, so it does not wait for the
#                        upgrade height), then checks it stays up;
#                     5. Docker: refreshes the node image only when it is a
#                        rebuild of the version the node already runs.
#   branch-or-tag   check this git ref out first (e.g. release/v0.0.9).
#   --stage vX.Y.Z  stage this version now, before its upgrade proposal has
#                   passed (the chain has no plan yet). Safe: cosmovisor only
#                   switches to it when a plan of exactly that name reaches its
#                   height.
#   --resync        ONLY for a broken node (corrupt data, AppHash mismatch,
#                   too far behind to catch up from peers): wipes chain data
#                   (keys are never touched) and state-syncs from a live node,
#                   on the binary the chain runs today. Docker only. Asks first
#                   unless --yes. --reset is the old name and still works.
#   --docker / --bare-metal
#                   how the node runs. Detected when not given: a running
#                   '$CONTAINER' container -> Docker; cosmovisor/steemvmd
#                   running directly on the host (or no docker) -> bare metal;
#                   anything else is refused, never guessed.
#
# Where binaries come from:
#   Docker      the published image <repo>:<plan name>, e.g.
#               steemblazer/steemvmd:v0.0.9, always pulled fresh (a cached
#               older build can report the same version). It is copied into
#               the node's own home through a throwaway container that shares
#               the node container's volumes, then executed in the node's
#               image to prove it runs there. If the pull fails and this
#               checkout is that exact version, it is built locally instead.
#   Bare metal  built from source with `make install` into a scratch GOBIN
#               (the running binary is never overwritten). If the checkout is
#               another version, the tag vX.Y.Z (or branch release/vX.Y.Z) is
#               checked out first. Without cosmovisor it prepares the binary
#               and prints the steps for swapping it in at the height.
#
# Overridable via env: COMPOSE, CONTAINER, BIN, HOME_DIR, STEEMVM_HOME,
# STEEMVM_IMAGE_REPO (default: the repo of docker-compose.yml's node image),
# CHAIN_ID, KEYRING, GAS_PRICES, VALIDATOR_KEY, ORACLE_PROFILE (go|python|js),
# DAEMON_HOME (bare metal), and for --resync: NODE_IPS, STATESYNC_RPCS,
# P2P_PORT, RPC_PORT, START_TIMEOUT.

if [ -z "${BASH_VERSION:-}" ]; then
  if command -v bash >/dev/null 2>&1; then
    exec bash "$0" "$@"
  else
    echo "ERROR: this script requires bash." >&2
    exit 1
  fi
fi

set -euo pipefail
# The single-quoted scripts below run in a container's sh, which expands them.
# shellcheck disable=SC2016

COMPOSE="${COMPOSE:-docker compose}"
CONTAINER="${CONTAINER:-steemvm-node}"
BIN="${BIN:-/root/go/bin/steemvmd}"
HOME_DIR="${HOME_DIR:-/root/.steemvm}"
STEEMVM_HOME_FROM_ENV="${STEEMVM_HOME:-}"
STEEMVM_HOME="${STEEMVM_HOME:-$HOME/.steemvm}"
export STEEMVM_HOME
CHAIN_ID="${CHAIN_ID:-SteemVM-Manaslu-81630}"
KEYRING="${KEYRING:-}"
GAS_PRICES="${GAS_PRICES:-1000000000asteem}"
VALIDATOR_KEY="${VALIDATOR_KEY:-}"
ORACLE_PROFILE="${ORACLE_PROFILE:-}"
# Average block time in tenths of a second (mainnet measured 6.58-6.61 s,
# December 2026). Only used for the printed ETA.
BLOCK_TENTHS=66

NODE_IPS="${NODE_IPS:-57.131.13.43 45.151.123.214 62.169.19.142}"
STATESYNC_RPCS="${STATESYNC_RPCS:-https://rpc.steemvmscan.com:443}"
P2P_PORT="${P2P_PORT:-26656}"
RPC_PORT="${RPC_PORT:-26657}"
export NODE_IPS P2P_PORT RPC_PORT
MIN_STATESYNC_HEIGHT=1500
START_TIMEOUT="${START_TIMEOUT:-1800}"

log()  { printf '\033[1;36m==>\033[0m %s\n' "$*"; }
ok()   { printf '\033[1;32m✔\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m!\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31mERROR:\033[0m %s\n' "$*" >&2; exit 1; }

# ── args ──────────────────────────────────────────────────────────────────────
TARGET_REF="" STAGE_REQ="" RESYNC=0 YES=0 MODE=auto
while [ $# -gt 0 ]; do
  case "$1" in
    --stage)          [ $# -ge 2 ] || die "--stage needs a version, e.g. --stage v0.0.9"; STAGE_REQ="$2"; shift ;;
    --stage=*)        STAGE_REQ="${1#--stage=}" ;;
    --resync|--reset) RESYNC=1 ;;
    --yes|-y)         YES=1 ;;
    --docker)         MODE=docker ;;
    --bare-metal)     MODE=bare-metal ;;
    -h|--help)        sed -n '2,/^$/p' "$0"; exit 0 ;;
    -*)               die "unknown flag: $1 (see ./update.sh --help)" ;;
    *)                [ -z "$TARGET_REF" ] || die "only one branch-or-tag may be given"; TARGET_REF="$1" ;;
  esac
  shift
done
if [ -n "$STAGE_REQ" ]; then
  case "$STAGE_REQ" in v*) ;; *) STAGE_REQ="v$STAGE_REQ" ;; esac
fi

# An upgrade plan name is the cosmovisor directory name AND the image tag, and
# its binary must report the same version without the "v".
valid_name() { printf '%s' "$1" | grep -qE '^v[0-9]+\.[0-9]+\.[0-9]+$'; }
[ -z "$STAGE_REQ" ] || valid_name "$STAGE_REQ" || die "--stage expects a version like v0.0.9, got '$STAGE_REQ'"

[ -d .git ] || die "not a git checkout — run this from the repository root."
[ -f docker-compose.yml ] || die "run this from the repository root."

makefile_version() { sed -n 's/^[[:space:]]*VERSION[[:space:]]*:=[[:space:]]*\([0-9][^[:space:]]*\).*/\1/p' Makefile | head -1; }

# JSON field extraction without jq (bare metal may not have it).
json_str() { sed -n "s/.*\"$1\": *\"\([^\"]*\)\".*/\1/p" | head -1; }

# Node processes running directly on THIS host (processes inside containers
# are visible too, so they are excluded by their cgroup).
on_host() { [ -r "/proc/$1/cgroup" ] && ! grep -qiE 'docker|containerd|kubepods|libpod|lxc' "/proc/$1/cgroup"; }
host_cosmovisor_pid() { local p; for p in $(pgrep -x cosmovisor 2>/dev/null); do on_host "$p" && { echo "$p"; return 0; }; done; return 1; }
host_steemvmd_pid()   { local p; for p in $(pgrep -f 'steemvmd start' 2>/dev/null); do on_host "$p" && { echo "$p"; return 0; }; done; return 1; }

# ── Docker or bare metal? — decided before anything changes ─────────────────
if [ "$MODE" = "auto" ]; then
  if ! command -v docker >/dev/null 2>&1; then
    MODE=bare-metal
  elif docker ps --format '{{.Names}}' 2>/dev/null | grep -qx "$CONTAINER"; then
    MODE=docker
  elif host_cosmovisor_pid >/dev/null || host_steemvmd_pid >/dev/null; then
    MODE=bare-metal
  elif docker ps -a --format '{{.Names}}' 2>/dev/null | grep -qx "$CONTAINER"; then
    MODE=docker   # exists but not running: typically halted at an upgrade height and restart-looping
    warn "the '$CONTAINER' container exists but isn't running — treating this as a Docker node (use --bare-metal if it isn't)."
  else
    die "can't tell how this node runs: docker is installed, there is no '$CONTAINER' container, and no cosmovisor/steemvmd process runs on this host. Re-run with --docker or --bare-metal. Nothing was changed."
  fi
  log "Detected a $MODE node."
fi
[ "$MODE" = "bare-metal" ] && [ "$RESYNC" = "1" ] && die "--resync is Docker-only. On bare metal: stop the node, 'steemvmd comet unsafe-reset-all --home <home> --keep-addr-book', enable [statesync] in config.toml (Instructions/README.md), start it. Nothing was changed."

# ── 1. git: refresh this checkout ────────────────────────────────────────────
# Tracked files only: untracked ones (local notes, oracle/.env) never block.
if [ -n "$(git status --porcelain --untracked-files=no)" ]; then
  [ -z "$TARGET_REF" ] || die "this checkout has local changes to tracked files — can't check out $TARGET_REF. Commit, stash or discard them first. Nothing was changed."
  warn "this checkout has local changes to tracked files — not pulling; continuing with it as it is."
else
  log "Fetching…"
  # Not --tags: the repo has a moving "latest" tag that a plain --tags fetch
  # refuses to clobber.
  git fetch origin || die "git fetch failed (see above). Nothing was changed."
  if [ -n "$TARGET_REF" ]; then
    if ! git rev-parse -q --verify "$TARGET_REF^{commit}" >/dev/null \
       && ! git rev-parse -q --verify "origin/$TARGET_REF^{commit}" >/dev/null; then
      git fetch origin "+refs/tags/$TARGET_REF:refs/tags/$TARGET_REF" 2>/dev/null \
        || die "'$TARGET_REF' is neither a branch nor a tag on origin. Nothing was changed."
    fi
    log "Checking out $TARGET_REF…"
    git checkout -q "$TARGET_REF"
  fi
  if git symbolic-ref -q HEAD >/dev/null; then
    git pull -q --ff-only || die "git pull --ff-only failed (the branch has diverged from origin). Nothing else was changed."
  fi
fi
ok "Checkout at $(git rev-parse --short HEAD) ($(git describe --tags --always 2>/dev/null)), release $(makefile_version)."

# "<chain_id> (genesis <genesis_time>)" of a genesis file, no jq needed.
genesis_of() {
  local id t
  id="$(tr -d '\r' < "$1" 2>/dev/null | sed -n 's/^ *"chain_id": *"\([^"]*\)".*/\1/p' | head -1)"
  t="$(tr -d '\r' < "$1" 2>/dev/null | sed -n 's/^ *"genesis_time": *"\([^"]*\)".*/\1/p' | head -1)"
  [ -n "$id" ] && printf '%s (genesis %s)' "$id" "$t"
}
TARGET_CHAIN="$(genesis_of Instructions/genesis.json || true)"

# eta <blocks>: rough wall-clock time for that many blocks.
eta() { local s=$(( $1 * BLOCK_TENTHS / 10 )); printf '~%dh%02dm' $(( s / 3600 )) $(( s % 3600 / 60 )); }

# Prints the upgrade schedule from a `query upgrade plan -o json` answer and
# the latest height; sets PLAN_NAME / PLAN_HEIGHT.
PLAN_NAME="" PLAN_HEIGHT=""
read_plan() { # $1 = plan json (or error text), $2 = latest height
  PLAN_NAME="$(printf '%s' "$1" | json_str name || true)"
  PLAN_HEIGHT="$(printf '%s' "$1" | json_str height || true)"
  if [ -n "$PLAN_NAME" ]; then
    valid_name "$PLAN_NAME" || die "the chain schedules an upgrade named '$PLAN_NAME', which is not of the form vX.Y.Z — stage it by hand (cosmovisor/upgrades/$PLAN_NAME/bin/steemvmd). Nothing was changed."
    if [ -n "$2" ] && [ -n "$PLAN_HEIGHT" ] && [ "$PLAN_HEIGHT" -gt "$2" ] 2>/dev/null; then
      log "Upgrade scheduled on chain: $PLAN_NAME at height $PLAN_HEIGHT ($(( PLAN_HEIGHT - $2 )) blocks, $(eta $(( PLAN_HEIGHT - $2 ))) from height $2)."
    else
      log "Upgrade scheduled on chain: $PLAN_NAME at height ${PLAN_HEIGHT:-?}."
    fi
  fi
}

# ── oracle (both modes) ───────────────────────────────────────────────────────
# The oracle is an off-chain client, not consensus: it moves to this release's
# image right away, whatever the upgrade height (releases keep each oracle
# compatible with the chain version before and after its upgrade).
#
# This release's images are docker-compose.yml's defaults; an image pin in the
# repo-root .env would override them, so the pins are commented out.
use_release_images() {
  local v d
  for v in STEEMVM_IMAGE ORACLE_GO_IMAGE ORACLE_PYTHON_IMAGE ORACLE_JS_IMAGE; do
    d="$(sed -n "s/.*\${$v:-\([^}]*\)}.*/\1/p" docker-compose.yml | head -1)"
    [ -z "${!v:-}" ] && [ -n "$d" ] && export "$v=$d"
  done
  ./unpin_images.sh
}

# Which oracle runs here: running or restart-looping first; a stopped one is
# only reported (it may have been stopped on purpose, and two oracles must
# never run at once).
ORACLE_STOPPED=""
detect_oracle() {
  [ -z "$ORACLE_PROFILE" ] || return 0
  local p st
  ORACLE_STOPPED=""
  for p in go python js; do
    st="$(docker inspect -f '{{.State.Status}}' "steemvm-oracle-$p" 2>/dev/null || true)"
    case "$st" in
      running|restarting) ORACLE_PROFILE=$p; return 0 ;;
      exited|created|paused|dead) ORACLE_STOPPED="${ORACLE_STOPPED:+$ORACLE_STOPPED }$p" ;;
    esac
  done
}

# Moves the oracle to this release's image and checks it came back healthy.
# --no-deps: never touches the node. compose recreates the container only if
# its image or config changed. Never fatal: a node update must not fail
# because of the oracle.
update_oracle() {
  detect_oracle
  if [ -z "$ORACLE_PROFILE" ]; then
    if [ -n "$ORACLE_STOPPED" ]; then
      warn "the $ORACLE_STOPPED oracle container is stopped — not updated or started. A validator must run exactly one: ORACLE_PROFILE=<go|python|js> ./update.sh updates and starts it."
    else
      warn "no oracle container found — none updated. A validator must run one: $COMPOSE --profile go up -d (or python / js)."
    fi
    return 0
  fi
  local svc="oracle-$ORACLE_PROFILE" ctr="steemvm-oracle-$ORACLE_PROFILE" var img before after st
  var="ORACLE_$(printf '%s' "$ORACLE_PROFILE" | tr '[:lower:]' '[:upper:]')_IMAGE"
  img="${!var:-}"
  before="$(docker inspect -f '{{.Image}}' "$ctr" 2>/dev/null || true)"
  log "Updating the $ORACLE_PROFILE oracle to ${img:-the release image}…"
  if $COMPOSE --profile "$ORACLE_PROFILE" pull -q "$svc"; then
    $COMPOSE --profile "$ORACLE_PROFILE" up -d --no-deps "$svc" \
      || { warn "could not (re)start $svc — fix it, then: $COMPOSE --profile $ORACLE_PROFILE up -d --no-deps $svc"; return 0; }
  else
    warn "could not pull ${img:-the $svc image} — building it from this checkout ($(git rev-parse --short HEAD)) instead."
    $COMPOSE --profile "$ORACLE_PROFILE" up -d --no-deps --build "$svc" \
      || { warn "could not build/start $svc — the old oracle may still be running: docker ps; $COMPOSE --profile $ORACLE_PROFILE logs $svc"; return 0; }
  fi
  after="$(docker inspect -f '{{.Image}}' "$ctr" 2>/dev/null || true)"
  # A client that can't start (bad oracle/.env, unreachable node) exits within
  # seconds and restart-loops: it must stay up, without restarting, for 20s.
  local rc0 rc1
  rc0="$(docker inspect -f '{{.RestartCount}}' "$ctr" 2>/dev/null || echo 0)"
  sleep 20
  st="$(docker inspect -f '{{.State.Status}}' "$ctr" 2>/dev/null || echo missing)"
  rc1="$(docker inspect -f '{{.RestartCount}}' "$ctr" 2>/dev/null || echo 0)"
  if [ "$st" != "running" ] || [ "$rc1" -gt "$rc0" ]; then
    st="$st, $(( rc1 - rc0 )) restarts in 20s"
    warn "the $ORACLE_PROFILE oracle is not healthy after the update ($st). Its last log lines:"
    docker logs --tail 15 "$ctr" 2>&1 | sed 's/^/     /' >&2
    warn "fix oracle/.env or the Steem RPC (./fix-oracle.sh), then: $COMPOSE --profile $ORACLE_PROFILE up -d --no-deps $svc"
  elif [ -n "$before" ] && [ "$before" = "$after" ]; then
    ok "Oracle $svc already runs this release's image ($(docker inspect -f '{{.Config.Image}}' "$ctr")) and is healthy."
  else
    ok "Oracle $svc updated to $(docker inspect -f '{{.Config.Image}}' "$ctr") and is healthy."
  fi
}

# ══ Bare metal ══════════════════════════════════════════════════════════════
if [ "$MODE" = "bare-metal" ]; then
  command -v go   >/dev/null 2>&1 || die "go not found on PATH."
  command -v make >/dev/null 2>&1 || die "make not found on PATH."

  # Read how the RUNNING node runs instead of guessing from $HOME.
  DIRECT=0 SDPID="" CVPID=""
  if CVPID="$(host_cosmovisor_pid)" && [ -z "${DAEMON_HOME:-}" ]; then
    DAEMON_HOME="$(tr '\0' '\n' < "/proc/$CVPID/environ" 2>/dev/null | sed -n 's/^DAEMON_HOME=//p' | head -1 || true)"
    [ -n "$DAEMON_HOME" ] && log "Node home (from the running cosmovisor, pid $CVPID): $DAEMON_HOME" \
      || warn "cosmovisor runs (pid $CVPID) but its DAEMON_HOME can't be read (run as root, or set DAEMON_HOME) — assuming $HOME/.steemvm."
  fi
  DAEMON_HOME="${DAEMON_HOME:-$HOME/.steemvm}"
  CV="$DAEMON_HOME/cosmovisor"

  # The oracle often runs in Docker even when the node doesn't.
  bare_metal_oracle() {
    if command -v docker >/dev/null 2>&1 && $COMPOSE version >/dev/null 2>&1 \
       && docker ps -a --format '{{.Names}}' 2>/dev/null | grep -q '^steemvm-oracle-'; then
      use_release_images
      update_oracle
    else
      warn "no oracle container here. If you run the oracle without Docker, update it too: rebuild and restart it from this checkout's oracle/<go|python|js> (oracle/README.md)."
    fi
  }

  NODE_CHAIN="$(genesis_of "$DAEMON_HOME/config/genesis.json" || true)"
  if [ -n "$TARGET_CHAIN" ] && [ -n "$NODE_CHAIN" ] && [ "$NODE_CHAIN" != "$TARGET_CHAIN" ]; then
    die "this release moves the network from $NODE_CHAIN to $TARGET_CHAIN — a new chain, not an upgrade: re-sync the node on the new chain (Instructions/README.md, 'Already ran a node on an earlier SteemVM chain'). Nothing was changed."
  fi

  if [ ! -e "$CV/current/bin/steemvmd" ]; then
    if SDPID="$(host_steemvmd_pid)" && [ -z "$CVPID" ]; then
      DIRECT=1
    else
      die "$CV/current/bin/steemvmd not found, and no steemvmd runs on this host — DAEMON_HOME is probably wrong (set it to the node's --home). Nothing was changed."
    fi
  fi

  if [ "$DIRECT" = "1" ]; then
    LIVE_BIN="$(readlink -f "/proc/$SDPID/exe" 2>/dev/null || true)"
    [ -n "$LIVE_BIN" ] || die "steemvmd runs (pid $SDPID) but its binary path can't be read — run this as root. Nothing was changed."
    NODE_HOME="$(tr '\0' '\n' < "/proc/$SDPID/cmdline" | awk 'p=="--home"{print; exit} /^--home=/{sub(/^--home=/,""); print; exit} {p=$0}')"
    NODE_HOME="${NODE_HOME:-$HOME/.steemvm}"
    QBIN="$LIVE_BIN" QHOME="$NODE_HOME"
  else
    QBIN="$CV/current/bin/steemvmd" QHOME="$DAEMON_HOME"
    # cosmovisor must restart the node by itself after switching.
    if [ -n "$CVPID" ] && [ -r "/proc/$CVPID/environ" ]; then
      ENVS="$(tr '\0' '\n' < "/proc/$CVPID/environ")"
      printf '%s\n' "$ENVS" | grep -qx 'DAEMON_RESTART_AFTER_UPGRADE=true' \
        || warn "the running cosmovisor lacks DAEMON_RESTART_AFTER_UPGRADE=true: at the upgrade height it will switch binaries and then STOP. Add it to its environment and restart it before the height."
      printf '%s\n' "$ENVS" | grep -qx 'UNSAFE_SKIP_BACKUP=true' \
        || warn "the running cosmovisor lacks UNSAFE_SKIP_BACKUP=true: at the upgrade height it first copies the whole data directory (many GB), keeping the node down meanwhile."
    fi
  fi
  RUNNING_VER="$("$QBIN" version 2>/dev/null || echo unknown)"
  log "The node runs steemvmd $RUNNING_VER."

  # Which version to stage: halted at a height > scheduled plan > --stage.
  HALT_NAME="$(json_str name 2>/dev/null < "$QHOME/data/upgrade-info.json" || true)"
  HALTED=0
  if [ "$DIRECT" = "0" ] && [ -n "$HALT_NAME" ] && valid_name "$HALT_NAME" \
     && [ "$(readlink -f "$CV/current")" != "$(readlink -f "$CV/upgrades/$HALT_NAME" 2>/dev/null || echo none)" ]; then
    HALTED=1
    warn "the node HALTED at the $HALT_NAME upgrade height (data/upgrade-info.json) and is not on $HALT_NAME yet."
  fi
  STATUS="$("$QBIN" status --home "$QHOME" 2>/dev/null || true)"
  LATEST="$(printf '%s' "$STATUS" | json_str latest_block_height || true)"
  read_plan "$("$QBIN" query upgrade plan --home "$QHOME" -o json 2>&1 || true)" "$LATEST"

  NAMES=()
  [ "$HALTED" = "1" ] && NAMES+=("$HALT_NAME")
  [ -n "$PLAN_NAME" ] && NAMES+=("$PLAN_NAME")
  [ -n "$STAGE_REQ" ] && NAMES+=("$STAGE_REQ")
  mapfile -t NAMES < <(printf '%s\n' "${NAMES[@]+"${NAMES[@]}"}" | grep . | sort -uV || true)

  if [ "${#NAMES[@]}" -eq 0 ]; then
    ok "No upgrade is scheduled and the node runs $RUNNING_VER — nothing to stage."
    bare_metal_oracle
    exit 0
  fi

  BUILD_DIR="$(mktemp -d)"
  trap 'rm -rf "$BUILD_DIR"' EXIT
  ORIG_REF="$(git symbolic-ref -q --short HEAD || git rev-parse HEAD)"

  # source_commit vX.Y.Z: the commit build_version would build (empty if unknown).
  source_commit() {
    local name="$1"
    if [ "$(makefile_version)" = "${name#v}" ]; then git rev-parse HEAD
    else git rev-parse -q --verify "$name^{commit}" 2>/dev/null \
      || git rev-parse -q --verify "origin/release/$name^{commit}" 2>/dev/null || true; fi
  }
  # Every build of a release reports the same `version`, so a staged binary is
  # identified by the commit `make install` stamps into it.
  staged_commit() { "$1" version --long 2>/dev/null | sed -n 's/^commit: *//p' | head -1; }

  # build_version vX.Y.Z -> $BUILD_DIR/<name>/steemvmd, from the matching source.
  build_version() {
    local name="$1" ver="${1#v}"
    if [ "$(makefile_version)" = "$ver" ]; then
      # The stamped commit would not show local edits to the source.
      [ -z "$(git status --porcelain --untracked-files=no -- '*.go' go.mod go.sum Makefile proto)" ] \
        || die "this checkout has local changes to the Go source — building $name from it would not be the release. Stash them and re-run."
    else
      [ -z "$(git status --porcelain --untracked-files=no)" ] || die "building $name needs its source, but this checkout ($(makefile_version)) has local changes. Stash them and re-run."
      log "Checking out the $name source…"
      git fetch -q origin "+refs/tags/$name:refs/tags/$name" 2>/dev/null || true
      if git rev-parse -q --verify "$name^{commit}" >/dev/null; then git checkout -q "$name"
      elif git rev-parse -q --verify "origin/release/$name^{commit}" >/dev/null; then git checkout -q -B "release/$name" "origin/release/$name"
      else die "no tag $name or branch release/$name on origin — can't build $name."; fi
      [ "$(makefile_version)" = "$ver" ] || die "the $name source says VERSION $(makefile_version), not $ver."
    fi
    log "Building $name (make install into a scratch GOBIN — the running binary is never touched)…"
    mkdir -p "$BUILD_DIR/$name"
    GOBIN="$BUILD_DIR/$name" make install
    [ "$("$BUILD_DIR/$name/steemvmd" version)" = "$ver" ] || die "the build of $name reports '$("$BUILD_DIR/$name/steemvmd" version)', not $ver."
  }

  for name in "${NAMES[@]}"; do
    ver="${name#v}"
    if [ "$DIRECT" = "1" ]; then
      [ "$RUNNING_VER" = "$ver" ] && { ok "already runs $ver."; continue; }
      build_version "$name"
      OUT_DIR="$HOME/steemvmd-$name"
      mkdir -p "$OUT_DIR" && cp "$BUILD_DIR/$name/steemvmd" "$OUT_DIR/steemvmd.new" && mv -f "$OUT_DIR/steemvmd.new" "$OUT_DIR/steemvmd"
      ok "Built $name -> $OUT_DIR/steemvmd (your running $LIVE_BIN is untouched)."
      warn "steemvmd runs directly, NOT under cosmovisor, so YOU must switch binaries at the upgrade height${PLAN_HEIGHT:+ ($PLAN_HEIGHT)}:"
      echo "   when its log says UPGRADE \"$name\" NEEDED: stop it, cp $OUT_DIR/steemvmd $LIVE_BIN, start it the same way."
      echo "   Better: move the node under cosmovisor now (Instructions/README.md, 'Run under cosmovisor'), then re-run ./update.sh."
      continue
    fi
    DEST="$CV/upgrades/$name/bin"
    want_commit="$(source_commit "$name")"
    if [ -x "$DEST/steemvmd" ] && [ "$("$DEST/steemvmd" version 2>/dev/null)" = "$ver" ] && [ "$name" != "$STAGE_REQ" ] \
       && [ -n "$want_commit" ] && [ "$(staged_commit "$DEST/steemvmd")" = "$want_commit" ]; then
      ok "$name is already staged from ${want_commit:0:7} ($DEST/steemvmd). Re-run with --stage $name to rebuild it."
    else
      build_version "$name"
      mkdir -p "$DEST"
      cp "$BUILD_DIR/$name/steemvmd" "$DEST/.steemvmd.new" && chmod +x "$DEST/.steemvmd.new" && mv -f "$DEST/.steemvmd.new" "$DEST/steemvmd"
      [ "$("$DEST/steemvmd" version)" = "$ver" ] || die "the staged binary does not report $ver — do not rely on this stage."
      ok "Staged $name -> $DEST/steemvmd"
    fi
    if [ "$HALTED" = "1" ] && [ "$name" = "$HALT_NAME" ]; then
      cp "$QHOME/data/upgrade-info.json" "$CV/upgrades/$name/upgrade-info.json"
      ln -sfn "upgrades/$name" "$CV/current"
      warn "pointed cosmovisor at $name. Restart the node now (e.g. systemctl restart <service>) — it starts $name — then unjail if it was jailed."
    fi
  done
  if [ "$(git symbolic-ref -q --short HEAD || git rev-parse HEAD)" != "$ORIG_REF" ]; then
    git checkout -q "$ORIG_REF" && log "Checkout returned to $ORIG_REF."
  fi
  [ "$HALTED" = "1" ] || [ "$DIRECT" = "1" ] || ok "Done. Leave the node running: at the upgrade height cosmovisor switches to the staged binary by itself."
  bare_metal_oracle
  exit 0
fi

# ══ Docker ═════════════════════════════════════════════════════════════════
command -v docker >/dev/null || die "docker not found on PATH (for a node that runs steemvmd directly, use --bare-metal)."
$COMPOSE version >/dev/null 2>&1 || die "'$COMPOSE' not available (set COMPOSE=docker-compose ?)"

use_release_images
IMAGE_REPO="${STEEMVM_IMAGE_REPO:-${STEEMVM_IMAGE%:*}}"

CONTAINER_EXISTS=0 CONTAINER_UP=0
docker inspect "$CONTAINER" >/dev/null 2>&1 && CONTAINER_EXISTS=1
[ "$(docker inspect -f '{{.State.Running}}' "$CONTAINER" 2>/dev/null)" = "true" ] && \
  [ "$(docker inspect -f '{{.State.Restarting}}' "$CONTAINER" 2>/dev/null)" != "true" ] && CONTAINER_UP=1

# The node home the container actually mounts (not a guess from $HOME).
if [ "$CONTAINER_EXISTS" = "1" ]; then
  LIVE_HOME="$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "'"$HOME_DIR"'"}}{{.Source}}{{end}}{{end}}' "$CONTAINER" 2>/dev/null || true)"
  if [ -n "$LIVE_HOME" ]; then
    [ -z "$STEEMVM_HOME_FROM_ENV" ] || [ "$STEEMVM_HOME_FROM_ENV" = "$LIVE_HOME" ] \
      || die "STEEMVM_HOME=$STEEMVM_HOME_FROM_ENV, but '$CONTAINER' uses $LIVE_HOME. Unset STEEMVM_HOME (or fix it). Nothing was changed."
    STEEMVM_HOME="$LIVE_HOME"; export STEEMVM_HOME
  fi
  NODE_IMAGE="$(docker inspect -f '{{.Config.Image}}' "$CONTAINER")"
else
  NODE_IMAGE="$STEEMVM_IMAGE"
fi

# home_sh <image> <script> [args…]: run a shell script in a throwaway container
# of <image> that sees the node's home at $HOME_DIR — through the node
# container's own volumes when it exists, so the right home is used however it
# is mounted, even while the node is halted or restart-looping.
home_sh() {
  local img="$1" script="$2"; shift 2
  if [ "$CONTAINER_EXISTS" = "1" ]; then
    docker run --rm --volumes-from "$CONTAINER" --entrypoint sh "$img" -c "$script" sh "$@"
  else
    docker run --rm -v "$STEEMVM_HOME:$HOME_DIR" --entrypoint sh "$img" -c "$script" sh "$@"
  fi
}

# A release that moves the network to a new chain is a reset, not an update.
NODE_CHAIN="$(genesis_of "$STEEMVM_HOME/config/genesis.json" 2>/dev/null || true)"
if [ -z "$NODE_CHAIN" ] && [ "$CONTAINER_EXISTS" = "1" ]; then
  NODE_CHAIN="$(home_sh "$NODE_IMAGE" 'cat "$1/config/genesis.json"' "$HOME_DIR" 2>/dev/null > "${TMPDIR:-/tmp}/.svm-genesis.$$" && genesis_of "${TMPDIR:-/tmp}/.svm-genesis.$$" || true)"
  rm -f "${TMPDIR:-/tmp}/.svm-genesis.$$"
fi
if [ -n "$TARGET_CHAIN" ] && [ -n "$NODE_CHAIN" ] && [ "$NODE_CHAIN" != "$TARGET_CHAIN" ]; then
  log "This release moves the network from $NODE_CHAIN to $TARGET_CHAIN — handing over to reset.sh…"
  exec bash ./reset.sh
fi

# ── 2. read the node's cosmovisor state (works even if the node is halted) ───
NODE_STATE="$(home_sh "$NODE_IMAGE" '
  H="$1"; CV="$H/cosmovisor"
  echo "CURRENT=$(readlink "$CV/current" 2>/dev/null)"
  echo "CURRENT_VERSION=$("$CV/current/bin/steemvmd" version 2>/dev/null)"
  echo "CURRENT_SHA=$(sha256sum < "$CV/current/bin/steemvmd" 2>/dev/null | cut -d" " -f1)"
  echo "SLOTS=$(ls "$CV/upgrades" 2>/dev/null | tr "\n" " ")"
  [ -f "$H/data/upgrade-info.json" ] && echo "HALT_INFO=$(tr -d "\n" < "$H/data/upgrade-info.json")"
  [ -f "$H/config/priv_validator_key.json" ] && echo "HAS_KEY=1"
  true' "$HOME_DIR" 2>/dev/null)" || die "could not read the node home through '$CONTAINER' — is the container healthy? Nothing was changed."
state() { printf '%s\n' "$NODE_STATE" | sed -n "s/^$1=//p" | head -1; }
# cosmovisor writes `current` as an absolute link (<home>/cosmovisor/upgrades/X),
# scripts as a relative one (upgrades/X): compare as "genesis" / "upgrades/X".
CURRENT="$(state CURRENT)"; CURRENT="${CURRENT%/}"; CURRENT="${CURRENT##*/cosmovisor/}"
RUNNING_VER="$(state CURRENT_VERSION)"
[ "$(state HAS_KEY)" = "1" ] || die "the node home has no priv_validator_key.json — this isn't an existing validator. Use new-validator.sh. Nothing was changed."
log "cosmovisor runs ${CURRENT:-?} (steemvmd ${RUNNING_VER:-?}); node container: $([ "$CONTAINER_UP" = 1 ] && echo running || echo NOT running)."

# cosmovisor must restart the node by itself after switching, without first
# copying the whole data directory.
if [ "$CONTAINER_EXISTS" = "1" ]; then
  CENV="$(docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$CONTAINER")"
  printf '%s\n' "$CENV" | grep -qx 'DAEMON_RESTART_AFTER_UPGRADE=true' \
    || warn "'$CONTAINER' lacks DAEMON_RESTART_AFTER_UPGRADE=true (docker-compose.yml sets it): recreate it with this release's compose file before the upgrade height."
  printf '%s\n' "$CENV" | grep -qx 'UNSAFE_SKIP_BACKUP=true' \
    || warn "'$CONTAINER' lacks UNSAFE_SKIP_BACKUP=true: at the upgrade height cosmovisor would first copy the whole data directory, keeping the node down meanwhile."
fi

HALT_NAME="$(state HALT_INFO | json_str name || true)"
HALTED=0
if [ -n "$HALT_NAME" ] && valid_name "$HALT_NAME" && [ "$CURRENT" != "upgrades/$HALT_NAME" ]; then
  HALTED=1
  warn "the node HALTED at the $HALT_NAME upgrade height and is not on $HALT_NAME yet."
fi

LATEST=""
if [ "$CONTAINER_UP" = "1" ]; then
  QBIN="$HOME_DIR/cosmovisor/current/bin/steemvmd"
  LATEST="$(docker exec "$CONTAINER" "$QBIN" status --home "$HOME_DIR" 2>/dev/null | json_str latest_block_height || true)"
  read_plan "$(docker exec "$CONTAINER" "$QBIN" query upgrade plan --home "$HOME_DIR" -o json 2>&1 || true)" "$LATEST"
fi

# ── 3. stage ─────────────────────────────────────────────────────────────────
# stage_docker vX.Y.Z: the published image's binary into
# cosmovisor/upgrades/vX.Y.Z/bin, then proven to run in the node's own image.
stage_docker() {
  local name="$1" ver="${1#v}" img="$IMAGE_REPO:$1"
  log "Staging $name from $img…"
  if ! docker pull -q "$img" >/dev/null; then
    if [ "$(makefile_version)" = "$ver" ]; then
      warn "could not pull $img — building it from this checkout ($ver) instead. The published image is preferred: re-run update.sh once it is reachable."
      img="steemvmd-local:$name"
      docker build -t "$img" . || die "the local build of $name failed — nothing was staged."
    else
      die "could not pull $img, and this checkout is $(makefile_version), not $ver, so it can't be built here. Check your connection to Docker Hub (or check out release/$name). Nothing was staged."
    fi
  fi
  home_sh "$img" '
    set -eu
    want="$1"; d="$2/cosmovisor/upgrades/$3/bin"
    ver="$(/root/go/bin/steemvmd version)"
    [ "$ver" = "$want" ] || { echo "refusing to stage: the image reports version $ver, expected $want" >&2; exit 1; }
    mkdir -p "$d"
    if [ -f "$d/steemvmd" ] && [ "$(sha256sum < "$d/steemvmd")" = "$(sha256sum < /root/go/bin/steemvmd)" ]; then
      echo "already staged (identical binary)"
    else
      # copy, then rename over: a running binary cannot be overwritten in place
      [ -f "$d/steemvmd" ] && echo "replacing a different build (sha256 $(sha256sum < "$d/steemvmd" | cut -c1-12)…)"
      cp /root/go/bin/steemvmd "$d/.steemvmd.new" && chmod +x "$d/.steemvmd.new" && mv -f "$d/.steemvmd.new" "$d/steemvmd"
      echo "staged"
    fi
    echo "sha256 $(sha256sum < "$d/steemvmd" | cut -d" " -f1)"' "$ver" "$HOME_DIR" "$name" || die "staging $name failed — nothing else was touched."
  # Run it where it will run: in the node's own image (same OS and libraries).
  local got
  got="$(home_sh "$NODE_IMAGE" '"$1/cosmovisor/upgrades/$2/bin/steemvmd" version' "$HOME_DIR" "$name" 2>&1 || true)"
  [ "$got" = "$ver" ] || die "the staged $name binary does not run in the node's image $NODE_IMAGE (it said: $got). Do NOT rely on this stage — report it."
  ok "Staged $name -> cosmovisor/upgrades/$name/bin (verified in $NODE_IMAGE)."
}

# point_current <name>: what cosmovisor does at the height, for a node that
# halted there without the binary (a halted old binary dies during startup,
# so cosmovisor can no longer switch by itself).
point_current() {
  home_sh "$NODE_IMAGE" '
    set -eu
    H="$1"; N="$2"; CV="$H/cosmovisor"
    [ -x "$CV/upgrades/$N/bin/steemvmd" ]
    cp "$H/data/upgrade-info.json" "$CV/upgrades/$N/upgrade-info.json"
    ln -sfn "upgrades/$N" "$CV/current"' "$HOME_DIR" "$1" || die "could not point cosmovisor at $1."
}

# Which oracle runs here — read now: --resync's `compose down` removes it.
detect_oracle

if [ "$RESYNC" != "1" ]; then
  NAMES=()
  [ "$HALTED" = "1" ] && NAMES+=("$HALT_NAME")
  [ -n "$PLAN_NAME" ] && NAMES+=("$PLAN_NAME")
  [ -n "$STAGE_REQ" ] && NAMES+=("$STAGE_REQ")
  mapfile -t NAMES < <(printf '%s\n' "${NAMES[@]+"${NAMES[@]}"}" | grep . | sort -uV || true)

  for name in "${NAMES[@]+"${NAMES[@]}"}"; do
    if [ "$CURRENT" = "upgrades/$name" ] && [ "$name" != "$STAGE_REQ" ]; then
      ok "cosmovisor already runs $name."
      continue
    fi
    stage_docker "$name"
  done

  # A slot staged earlier for a version newer than the running one (e.g. with
  # --stage before the proposal passed) may hold an older build of that
  # version: every build reports the same `version`. Re-check it against the
  # published image now, before the chain has a plan. Not fatal.
  for name in $(state SLOTS); do
    valid_name "$name" || continue
    [ -n "$RUNNING_VER" ] && [ "${name#v}" != "$RUNNING_VER" ] || continue
    [ "$(printf '%s\n%s\n' "$RUNNING_VER" "${name#v}" | sort -V | tail -1)" = "${name#v}" ] || continue
    [ "$CURRENT" != "upgrades/$name" ] || continue
    printf '%s\n' "${NAMES[@]+"${NAMES[@]}"}" | grep -qx "$name" && continue
    log "Found an earlier stage of $name (no plan for it on chain yet) — checking it against the published build."
    ( stage_docker "$name" ) || warn "could not re-check the staged $name — run ./update.sh again once the proposal passes."
    NAMES+=("$name")
  done

  # The binary cosmovisor runs from an upgrade slot must be the published build
  # of that version. A different build that took over at the upgrade height
  # computes a different state (AppHash mismatch) and must be resynced.
  if [ "$HALTED" = "0" ] && [ "${CURRENT#upgrades/}" != "$CURRENT" ] && valid_name "${CURRENT#upgrades/}"; then
    cur_img="$IMAGE_REPO:${CURRENT#upgrades/}"
    if docker pull -q "$cur_img" >/dev/null 2>&1; then
      pub_sha="$(docker run --rm --entrypoint sh "$cur_img" -c 'sha256sum < /root/go/bin/steemvmd | cut -d" " -f1' 2>/dev/null || true)"
      if [ -n "$pub_sha" ] && [ "$pub_sha" != "$(state CURRENT_SHA)" ]; then
        warn "cosmovisor runs a build of ${CURRENT#upgrades/} (sha256 $(state CURRENT_SHA | cut -c1-12)…) that is not the published one ($cur_img, sha256 ${pub_sha:0:12}…)."
        warn "if the node stopped with an AppHash / 'wrong Block.Header' error, run: ./update.sh --resync"
      fi
    fi
  fi

  if [ "$HALTED" = "1" ]; then
    point_current "$HALT_NAME"
    warn "pointed cosmovisor at $HALT_NAME (the node had halted at its height)."
    docker restart "$CONTAINER" >/dev/null && ok "Restarted $CONTAINER on $HALT_NAME."
    echo "   Watch it catch up: $COMPOSE logs -f steemvm — then unjail if it was jailed (Instructions/README.md, Troubleshooting)."
  elif [ "${#NAMES[@]}" -eq 0 ]; then
    if [ "$CONTAINER_UP" = "1" ]; then
      ok "No upgrade is scheduled on chain and the node runs ${RUNNING_VER:-?} — nothing to stage."
    else
      warn "the node isn't running, so the chain's upgrade plan could not be read. Start it ($COMPOSE up -d steemvm) and re-run, or stage a known version with --stage vX.Y.Z."
    fi
  else
    ok "Leave the node running: at the upgrade height cosmovisor switches to the staged binary by itself."
    echo "   Do not change the node image or run 'docker compose pull && up' for the node before then."
  fi

  # Node image refresh: only a rebuild of the version the node already runs.
  # A NEWER version must arrive through an upgrade plan (running it early makes
  # x/upgrade halt it); an OLDER image is harmless, cosmovisor keeps the
  # upgraded binary (the image only provides cosmovisor and the launcher).
  if [ "$HALTED" = "0" ] && [ "$CONTAINER_EXISTS" = "1" ] && [ -n "$RUNNING_VER" ]; then
    if docker pull -q "$STEEMVM_IMAGE" >/dev/null 2>&1; then
      want_id="$(docker image inspect -f '{{.Id}}' "$STEEMVM_IMAGE")"
      have_id="$(docker inspect -f '{{.Image}}' "$CONTAINER")"
      if [ "$want_id" != "$have_id" ]; then
        img_ver="$(docker run --rm --entrypoint "$BIN" "$STEEMVM_IMAGE" version 2>/dev/null || true)"
        if [ "$img_ver" = "$RUNNING_VER" ]; then
          log "$STEEMVM_IMAGE is a newer build of $RUNNING_VER — recreating the node container on it (a few seconds of downtime)…"
          $COMPOSE up -d --no-deps steemvm && ok "Node container recreated on $STEEMVM_IMAGE."
        elif [ "$CURRENT" = "genesis" ]; then
          warn "this release's node image ($STEEMVM_IMAGE) is version ${img_ver:-?}, the node runs $RUNNING_VER from cosmovisor's genesis slot: not switching. A new version reaches the node through an upgrade plan (staged above), never by swapping the image early."
        else
          log "The node runs $RUNNING_VER from cosmovisor's upgrade slot; the compose image ($STEEMVM_IMAGE, ${img_ver:-?}) only launches cosmovisor — left as it is."
        fi
      fi
    else
      warn "could not pull $STEEMVM_IMAGE to check for a rebuild — skipped."
    fi
  fi

  update_oracle
  exit 0
fi

# ══ --resync: wipe chain data (keys kept) and state-sync ═══════════════════════
command -v curl >/dev/null 2>&1 || die "curl is required for --resync."
command -v jq   >/dev/null 2>&1 || die "jq is required for --resync."
[ -f update_peers.sh ] || die "update_peers.sh not found next to this script."
CONFIG_TOML="$STEEMVM_HOME/config/config.toml"
[ -f "$CONFIG_TOML" ] || die "$CONFIG_TOML not found."
if [ -z "$KEYRING" ]; then
  KEYRING="$(sed -n 's/^keyring-backend = "\(.*\)"/\1/p' "$STEEMVM_HOME/config/client.toml" 2>/dev/null | head -1)"
  KEYRING="${KEYRING:-os}"
fi
node()  { docker exec "$CONTAINER" "$HOME_DIR/cosmovisor/current/bin/steemvmd" "$@"; }
node_i() { docker exec -it "$CONTAINER" "$HOME_DIR/cosmovisor/current/bin/steemvmd" "$@"; }
kf()   { node "$@" --keyring-backend "$KEYRING" --home "$HOME_DIR"; }
kf_i() { node_i "$@" --keyring-backend "$KEYRING" --home "$HOME_DIR"; }

# Trust anchor AND the version the chain runs today, before touching anything:
# without both there is no way back.
TRUST_HEIGHT="" TRUST_HASH="" TRUST_SEED="" CHAIN_VER=""
for rpc in $STATESYNC_RPCS $(for ip in $NODE_IPS; do printf 'http://%s:%s ' "$ip" "$RPC_PORT"; done); do
  latest="$(curl -fsS --max-time 10 "${rpc%/}/status" 2>/dev/null | jq -r '.result.sync_info.latest_block_height // empty' 2>/dev/null)"
  [ -n "$latest" ] && [ "$latest" -ge "$MIN_STATESYNC_HEIGHT" ] || continue
  h=$((latest - 1000)); [ "$h" -lt 1 ] && h=1
  hash="$(curl -fsS --max-time 10 "${rpc%/}/commit?height=$h" 2>/dev/null | jq -r '.result.signed_header.commit.block_id.hash // empty' 2>/dev/null)"
  # ?t=: CometBFT marks abci_info cacheable for a day, so a proxy can keep
  # answering with the version from before an upgrade.
  ver="$(curl -fsS --max-time 10 "${rpc%/}/abci_info?t=$(date +%s)" 2>/dev/null | jq -r '.result.response.version // empty' 2>/dev/null)"
  [ -n "$hash" ] && [ -n "$ver" ] || continue
  TRUST_HEIGHT="$h" TRUST_HASH="$hash" TRUST_SEED="${rpc%/}" CHAIN_VER="$ver"
  break
done
[ -n "$TRUST_SEED" ] || die "no state-sync trust anchor from any of: $STATESYNC_RPCS $NODE_IPS — refusing to wipe chain data that could not be resynced. Nothing was touched."
ok "State-sync trust anchor from $TRUST_SEED: height $TRUST_HEIGHT; the chain runs steemvmd $CHAIN_VER."

# After the wipe the node has no application.db, so docker-entrypoint.sh
# refreshes cosmovisor's genesis slot from the node image. If that image IS the
# chain's version, run from genesis; otherwise run the chain's version from its
# own upgrade slot (which the entrypoint never touches).
docker pull -q "$STEEMVM_IMAGE" >/dev/null 2>&1 || warn "could not pull $STEEMVM_IMAGE — using the cached image."
IMAGE_VER="$(docker run --rm --entrypoint "$BIN" "$STEEMVM_IMAGE" version 2>/dev/null || true)"
if [ "$CHAIN_VER" = "$IMAGE_VER" ]; then
  CURRENT_TARGET="genesis"
else
  valid_name "v$CHAIN_VER" || die "the chain reports version '$CHAIN_VER' — can't map it to a binary. Nothing was touched."
  stage_docker "v$CHAIN_VER"
  CURRENT_TARGET="upgrades/v$CHAIN_VER"
fi

echo
warn "--resync WIPES this node's chain data (keys and config are kept) and state-syncs it from $TRUST_SEED."
warn "Only do this for a broken node: a healthy node catches up by itself, even after days offline."
if [ "$YES" != "1" ]; then
  [ -t 0 ] || die "--resync needs confirmation: run it in a terminal, or add --yes. Nothing was touched."
  read -r -p "Type RESYNC to continue: " answer
  [ "$answer" = "RESYNC" ] || die "not confirmed. Nothing was touched."
fi

log "Stopping the node (and oracle, if running)…"
$COMPOSE down
log "Resetting chain data (keys are never touched)…"
$COMPOSE run --rm -T --entrypoint "$BIN" steemvm comet unsafe-reset-all --home "$HOME_DIR" --keep-addr-book
[ -f "$STEEMVM_HOME/config/priv_validator_key.json" ] || die "priv_validator_key.json is gone after the reset — STOP and investigate before starting the node."
ok "Chain data reset; priv_validator_key.json still present."

log "Pointing cosmovisor at $CURRENT_TARGET (the binary the chain runs today)…"
$COMPOSE run --rm -T --entrypoint sh steemvm -c "
  set -e
  C=$HOME_DIR/cosmovisor
  mkdir -p \"\$C\"
  [ '$CURRENT_TARGET' = genesis ] || [ -x \"\$C/$CURRENT_TARGET/bin/steemvmd\" ] || { echo \"missing \$C/$CURRENT_TARGET/bin/steemvmd\" >&2; exit 1; }
  ln -sfn '$CURRENT_TARGET' \"\$C/current\"
" || die "could not point cosmovisor at $CURRENT_TARGET."

log "Refreshing persistent_peers…"
./update_peers.sh --no-restart-hint
sed -i.bak \
  -e '/^\[statesync\]/,/^\[/{s/^enable = false/enable = true/}' \
  -e "/^\[statesync\]/,/^\[/{s|^rpc_servers = .*|rpc_servers = \"$TRUST_SEED,$TRUST_SEED\"|}" \
  -e "/^\[statesync\]/,/^\[/{s/^trust_height = .*/trust_height = $TRUST_HEIGHT/}" \
  -e "/^\[statesync\]/,/^\[/{s/^trust_hash = .*/trust_hash = \"$TRUST_HASH\"/}" \
  "$CONFIG_TOML"
rm -f "$CONFIG_TOML.bak"
ok "State-sync enabled in $CONFIG_TOML."

log "Starting the node…"
$COMPOSE up -d steemvm
wait_synced() {
  local deadline=$(( $(date +%s) + START_TIMEOUT )) cu h
  while :; do
    cu="$(node status 2>/dev/null | jq -r '.sync_info.catching_up' 2>/dev/null || true)"
    h="$(node status 2>/dev/null | jq -r '.sync_info.latest_block_height // empty' 2>/dev/null || true)"
    log "sync: height=${h:-0} catching_up=${cu:-?}"
    [ "$cu" = "false" ] && [ "${h:-0}" -ge 1 ] 2>/dev/null && return 0
    [ "$(date +%s)" -ge "$deadline" ] && die "the node did not finish syncing within ${START_TIMEOUT}s. Check: $COMPOSE logs -f steemvm"
    sleep 10
  done
}
wait_synced
# The EVM JSON-RPC indexer gives up for good if it starts during state-sync;
# one restart once synced makes it start at the synced height.
log "Restarting the node once so its EVM indexer starts at the synced height…"
docker restart "$CONTAINER" >/dev/null
wait_synced
ok "Node is synced."

# Unjail if needed (key name: the moniker's keyring entry, else the only one).
if [ -z "$VALIDATOR_KEY" ]; then
  case "$KEYRING" in test) KDIR="$STEEMVM_HOME/keyring-test" ;; file) KDIR="$STEEMVM_HOME/keyring-file" ;; *) KDIR="$STEEMVM_HOME" ;; esac
  KEY_NAMES="$(find "$KDIR" -maxdepth 1 -name '*.info' -printf '%f\n' 2>/dev/null | sed 's/\.info$//' || true)"
  MONIKER="$(sed -n 's/^moniker = "\(.*\)"/\1/p' "$CONFIG_TOML" 2>/dev/null | head -1)"
  if [ -n "$MONIKER" ] && printf '%s\n' "$KEY_NAMES" | grep -qxF "$MONIKER"; then VALIDATOR_KEY="$MONIKER"
  elif [ "$(printf '%s\n' "$KEY_NAMES" | grep -c .)" = "1" ]; then VALIDATOR_KEY="$KEY_NAMES"; fi
fi
if [ -n "$VALIDATOR_KEY" ]; then
  CONS_KEY="$(node comet show-validator --home "$HOME_DIR" 2>/dev/null | jq -r '.key // empty' 2>/dev/null || true)"
  VALOPER="$( [ -n "$CONS_KEY" ] && kf query staking validators --limit 1000 --output json 2>/dev/null \
    | jq -r --arg k "$CONS_KEY" '.validators[]? | select(.consensus_pubkey.value == $k) | .operator_address' 2>/dev/null | head -1 || true)"
  if [ -n "$VALOPER" ] && [ "$(kf query staking validator "$VALOPER" --output json 2>/dev/null | jq -r '.jailed // empty')" = "true" ]; then
    log "$VALOPER is jailed — unjailing…"
    kf_i tx slashing unjail --from "$VALIDATOR_KEY" --chain-id "$CHAIN_ID" --gas auto --gas-adjustment 1.5 --gas-prices "$GAS_PRICES" -y \
      && ok "Unjail tx broadcast." || warn "unjail failed — see Instructions/README.md, Troubleshooting."
  elif [ -n "$VALOPER" ]; then
    ok "$VALOPER is not jailed."
  fi
else
  warn "could not auto-detect your validator's keyring key — set VALIDATOR_KEY=<name> for the automatic unjail check."
fi

update_oracle
ok "Resync complete. Check: $COMPOSE logs -f steemvm"
