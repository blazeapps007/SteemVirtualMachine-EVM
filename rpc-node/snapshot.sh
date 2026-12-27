#!/usr/bin/env bash
# Local snapshots of the RPC node's whole chain history (rpc-node/snapshots/, ignored by git and Docker).
#
#   ./rpc-node/snapshot.sh take             save the chain data. The node pauses for a few seconds
#   ./rpc-node/snapshot.sh list             the snapshots here
#   ./rpc-node/snapshot.sh restore <file>   put one back and start the node; it then catches up by itself.
#                                           Also works when the container and the volume are gone
#
# A snapshot has no keys and no settings: start.sh makes those. It needs an image of the version the chain ran at
# that block, or newer up to the next upgrade. After a restore the data from before stays in the volume, in
# .before-restore, until you delete it.
set -euo pipefail
export MSYS_NO_PATHCONV=1
HERE=$(cd "$(dirname "$0")" && pwd)
win() { if command -v cygpath >/dev/null; then cygpath -m "$1"; else echo "$1"; fi; }
DIR="$HERE/snapshots"; VOL=steemvm-rpc-home; NAME=steemvm-rpc; TOOL=alpine:3
mkdir -p "$DIR"
compose() { docker compose -f "$(win "$HERE/docker-compose.yml")" "$@"; }
box() { docker run --rm -v "$VOL:/h" -v "$(win "$DIR"):/s" "$TOOL" sh -euc "$@"; }
status() { curl -s -m 5 http://127.0.0.1:26657/status | grep -oE "\"$1\":\"?[a-z0-9]*" | grep -oE '[a-z0-9]+$'; }
wait_up() {
  for _ in $(seq 1 60); do
    sleep 3
    h=$(status latest_block_height || true)
    [ -n "$h" ] && [ "$h" != 0 ] && { echo "the node runs, at block $h"; return 0; }
  done
  echo "the node didn't answer within 3 minutes: docker logs $NAME" >&2; return 1
}

case "${1:-help}" in
take)
  [ "$(status catching_up || true)" = false ] || { echo "the node must run and be up to date first" >&2; exit 1; }
  first=$(status earliest_block_height); docker pull -q "$TOOL" >/dev/null || true
  docker run --rm "$TOOL" true
  need=$(box 'du -sk /h/data | cut -f1'); free=$(df -Pk "$DIR" | awk 'NR==2{print $4}')
  [ "$free" -gt "$need" ] || { echo "not enough space: up to $((need / 1048576 + 1)) GB needed" >&2; exit 1; }
  height=$(status latest_block_height)
  file="steemvm-rpc-$first-to-$height-$(date +%Y%m%d-%H%M).tar.zst"
  # The database's .ldb files never change once written, so links to them are enough. Everything else is copied.
  trap 'compose up -d >/dev/null 2>&1 || true; rm -f "$DIR/$file.partial"' EXIT
  compose stop >/dev/null 2>&1
  box 'rm -rf /h/.snapshot; cp -al /h/data /h/.snapshot; cd /h/.snapshot; rm -f */LOCK
    find . -type f ! -name "*.ldb" | while read -r f; do cp -p "$f" "$f.copy"; mv "$f.copy" "$f"; done
    [ -z "$(find . -type f ! -name "*.ldb" -links +1)" ]'
  compose up -d >/dev/null 2>&1
  wait_up
  echo "packing blocks $first to $height"
  box 'apk add -q --no-cache zstd tar; tar -C /h/.snapshot -cf - . | zstd -q -T0 -3 -o "/s/$0.partial"; zstd -q -t "/s/$0.partial"; rm -rf /h/.snapshot' "$file"
  mv "$DIR/$file.partial" "$DIR/$file"
  (cd "$DIR" && sha256sum "$file" > "$file.sha256" && ls -lh "$file")
  ;;
list) ls -lh "$DIR" ;;
restore)
  file=$(basename "${2:?which file? ./rpc-node/snapshot.sh list}")
  [ -f "$DIR/$file" ] || { echo "$DIR/$file doesn't exist" >&2; exit 1; }
  [ ! -f "$DIR/$file.sha256" ] || (cd "$DIR" && sha256sum -c --quiet "$file.sha256")
  compose create >/dev/null 2>&1 # makes the volume if it's gone
  box 'apk add -q --no-cache zstd tar; [ ! -e /h/.before-restore ] || { echo "/h/.before-restore exists already: delete it first" >&2; exit 1; }
    rm -rf /h/.new; mkdir /h/.new; zstd -q -dc "/s/$0" | tar -C /h/.new -xf -' "$file"
  compose stop >/dev/null 2>&1
  box '[ ! -d /h/data ] || mv /h/data /h/.before-restore; mv /h/.new /h/data; chmod 700 /h/data'
  compose up -d >/dev/null 2>&1
  wait_up
  ;;
*) sed -n '2,13p' "$0" ;;
esac
