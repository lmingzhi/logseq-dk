#!/usr/bin/env bash
set -euo pipefail

INDEX_DIR="${LOGSEQ_INDEX_DIR:-/data/logseq-webapp/index}"
GRAPH_DIR="${LOGSEQ_GRAPH_DIR:-/data/logseq-webapp/graph/00-main}"
API_BASE="${LOGSEQ_API_BASE:-http://127.0.0.1:3001}"
INDEXER_IMAGE="${LOGSEQ_INDEXER_IMAGE:-logseq-indexer:bookworm-chromium}"
LOCK_FILE="$INDEX_DIR/.build.lock"

ASSUME_LOCK=0
while [ $# -gt 0 ]; do
  case "$1" in
    --assume-lock) ASSUME_LOCK=1 ;;
    *) echo "ERROR: unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done

mkdir -p "$INDEX_DIR"
if [ "$ASSUME_LOCK" -eq 1 ]; then
  # Caller (logseq-sync-pipeline) must hold an flock on LOCK_FILE and pass it via inherited fd 9.
  # Validate fd, inode, token and /proc/locks entry to prevent misuse breaking the mutual-exclusion invariant.
  python3 - "$LOCK_FILE" <<'PY' || { echo "ERROR: --assume-lock validation failed (fd/inode/proc-locks); refusing to run" >&2; exit 75; }
import os, sys
lock = sys.argv[1]
fd = os.environ.get("LOGSEQ_BUILD_LOCK_FD", "")
path = os.environ.get("LOGSEQ_BUILD_LOCK_PATH", "")
token = os.environ.get("LOGSEQ_BUILD_LOCK_TOKEN", "")
if fd != "9" or not path or path != lock or not token:
    sys.exit(1)
fdpath = f"/proc/self/fd/{fd}"
try:
    st_fd = os.stat(fdpath)
    st_lock = os.stat(lock)
except OSError:
    sys.exit(1)
if st_fd.st_dev != st_lock.st_dev or st_fd.st_ino != st_lock.st_ino:
    sys.exit(1)
calc = f"{os.major(st_lock.st_dev):02x}:{os.minor(st_lock.st_dev):02x}:{st_lock.st_ino}"
if token != calc:
    sys.exit(1)
found = False
try:
    with open("/proc/locks", encoding="utf-8") as fh:
        for line in fh:
            parts = line.split()
            if len(parts) >= 6 and parts[1] == "FLOCK" and parts[2] == "ADVISORY" and parts[3] == "WRITE" and parts[5] == calc:
                found = True
                break
except OSError:
    sys.exit(1)
sys.exit(0 if found else 1)
PY
else
  exec 9>"$LOCK_FILE"
  if ! flock -n 9; then
    echo "ERROR: build lock busy: $LOCK_FILE (rebuild or another index build in progress)" >&2
    exit 75
  fi
fi

read_rev() {
  local key="$1"
  [ -f "$GRAPH_DIR/REVISION" ] || return 0
  sed -n "s/^${key}=//p" "$GRAPH_DIR/REVISION" | head -1
}

REV_BEFORE="$(read_rev graph_rev)"
SRC_BEFORE="$(read_rev src_rev)"
if [ -z "$REV_BEFORE" ]; then
  echo "ERROR: graph_rev missing in $GRAPH_DIR/REVISION" >&2
  exit 2
fi

APP_BUILD="$(curl -fsS --max-time 10 "$API_BASE/api/version" \
  | python3 -c 'import sys,json; print(json.load(sys.stdin).get("app_build",""))')"
if [ -z "$APP_BUILD" ]; then
  echo "ERROR: app_build missing from $API_BASE/api/version" >&2
  exit 2
fi

TMP_DIR="$INDEX_DIR/.tmp-$(date +%Y%m%d_%H%M%S)-$$"
mkdir -p "$TMP_DIR"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

echo "[index] start graph_rev=$REV_BEFORE app_build=$APP_BUILD image=$INDEXER_IMAGE"
docker run --rm --network host --cpus 2 --memory 2g \
  --user "$(id -u):$(id -g)" \
  -e HOME=/tmp \
  -v "$TMP_DIR:/out" \
  -e TARGET_URL="$API_BASE/?index_export=1" \
  -e OUT_PATH="/out/00-main.db" \
  "$INDEXER_IMAGE"

REV_AFTER="$(read_rev graph_rev)"
if [ "$REV_AFTER" != "$REV_BEFORE" ]; then
  echo "ERROR: REVISION changed during build ($REV_BEFORE -> $REV_AFTER); discarding snapshot" >&2
  exit 3
fi

DB_TMP="$TMP_DIR/00-main.db"
if [ ! -s "$DB_TMP" ]; then
  echo "ERROR: indexer produced empty snapshot" >&2
  exit 4
fi
SIZE="$(stat -c %s "$DB_TMP")"
SHA="$(sha256sum "$DB_TMP" | awk '{print $1}')"
BUILT_AT="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

python3 - "$INDEX_DIR/meta.json.new" "$REV_BEFORE" "$SRC_BEFORE" "$APP_BUILD" "$SIZE" "$SHA" "$BUILT_AT" <<'PY'
import json, sys
out, rev, src, build, size, sha, built = sys.argv[1:]
with open(out, "w", encoding="utf-8") as f:
    json.dump({
        "graph_rev": rev,
        "src_rev": src,
        "app_build": build,
        "kind": "logseq-datascript-transit",
        "size": int(size),
        "sha256": sha,
        "built_at": built,
    }, f, ensure_ascii=False, indent=2)
PY
chmod 644 "$DB_TMP" "$INDEX_DIR/meta.json.new"

if [ -f "$INDEX_DIR/00-main.db" ]; then
  cp -f "$INDEX_DIR/00-main.db" "$INDEX_DIR/00-main.db.prev"
  cp -f "$INDEX_DIR/meta.json" "$INDEX_DIR/meta.json.prev" 2>/dev/null || true
fi
mv -f "$DB_TMP" "$INDEX_DIR/00-main.db.new"
mv -f "$INDEX_DIR/00-main.db.new" "$INDEX_DIR/00-main.db"
mv -f "$INDEX_DIR/meta.json.new" "$INDEX_DIR/meta.json"
echo "[index] done size=$SIZE sha256=$SHA graph_rev=$REV_BEFORE app_build=$APP_BUILD built_at=$BUILT_AT"
