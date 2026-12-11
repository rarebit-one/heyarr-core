#!/usr/bin/env bash
# The Mnemosyne schema-adoption upgrade drill (#975, ADR-0131).
#
# Mnemosyne's move onto its own fabric and personal schema chains is one-way:
# a release with it adopts each database on its first start and fences it
# against every earlier binary. This drill rehearses that cutover end to end,
# with real binaries, the way an operator would run it at two sites:
#
#   1. TWO SITES ON THE RELEASE IN PRODUCTION ($OLD_REF), paired as siblings,
#      with vault blobs placed both ways and control-plane backups pushed both
#      ways.
#   2. THE CANARY. Site B is stopped and snapshotted. The new release's one-shot
#      commands refuse it (only the controller adopts). Started on the new
#      release, it adopts; the mixed fleet then keeps placing blobs and pushing
#      backups in both directions.
#   3. THE FENCE AND THE ROLLBACK. The old release refuses the adopted database.
#      Restoring the snapshot brings the old release back. The new release
#      adopts it again.
#   4. THE SECOND SITE. Site A moves to the new release; both sites are on the
#      split chains, still placing and backing up, and GC runs on both.
#   5. SIZE. A legacy database at a production-like size (DRILL_BLOBS blob and
#      replica rows) is adopted, and the startup that adopts it is timed.
#
# It needs `make build` (bin/heyarr, bin/mnemosyne), git with the $OLD_REF tag,
# Go, jq, curl and python3. It touches nothing outside a temporary directory.
# It is not part of `make demo`: it builds a second, older binary, which the
# merge gate's time budget has no room for.
set -euo pipefail
cd "$(dirname "$0")/.."

OLD_REF=${OLD_REF:-v0.5.48}
DRILL_BLOBS=${DRILL_BLOBS:-1000000}
DRILL_ADOPT_BUDGET=${DRILL_ADOPT_BUDGET:-180}
NEW=${MNEMOSYNE_BIN:-./bin/mnemosyne}

. scripts/acceptance/00-common.sh
. scripts/acceptance/08-m4-peer-helpers.sh

START=$(date +%s)
[[ -x "$NEW" ]] || { echo "upgrade-drill: $NEW not built — run 'make build'"; exit 1; }

note "building the release in production ($OLD_REF) and the fixture hasher"
OLD="$WORK/mnemosyne-$OLD_REF"
git worktree add --quiet --detach "$WORK/old-src" "$OLD_REF"
(cd "$WORK/old-src" && go build -o "$OLD" ./cmd/mnemosyne)
git worktree remove "$WORK/old-src"
GEN="$WORK/genlibrary"
go build -o "$GEN" ./internal/testutil/fixtures/cmd/genlibrary
pass "built $OLD_REF ($("$OLD" version 2>/dev/null | head -1)) and the new release ($("$NEW" version 2>/dev/null | head -1))"

ROOT="$WORK/drill"
mkdir -p "$ROOT/a" "$ROOT/b"
read -r PORT_A PORT_B < <(python3 -c 'import socket
s=[socket.socket() for _ in range(2)]
[x.bind(("127.0.0.1",0)) for x in s]
print(*[x.getsockname()[1] for x in s])')

dr_config() { # node port siblings-yaml
  cat > "$ROOT/$1.yaml" <<YAML
data_dir: $ROOT/$1/data
peer:
  name: site-$1
  site: site-$1
  listen: 127.0.0.1:$2
log:
  level: info
  format: json
http:
  addr: ""
placement:
  interval: 1s
$3
YAML
}
dr_config a "$PORT_A" ""
dr_config b "$PORT_B" ""

db_of() { echo "$ROOT/$1/data/mnemosyne.db"; }
sock_of() { echo "$ROOT/$1/data/mnemosyne.sock"; }
declare -A TOKEN PID
api() { # node path curl-args...
  curl -sS --unix-socket "$(sock_of "$1")" -H "Authorization: Bearer ${TOKEN[$1]}" "${@:3}" "http://mnemosyne$2"
}
cli() { # bin node args...
  "$1" --config "$ROOT/$2.yaml" --token "${TOKEN[$2]}" "${@:3}"
}

# dr_start node binary → PID[node]; fails the run if it never becomes ready.
dr_start() {
  "$2" --config "$ROOT/$1.yaml" all >>"$ROOT/$1.log" 2>&1 &
  PID[$1]=$!
  PEER_PIDS+=("${PID[$1]}")
  local waited=0
  while (( waited < 1200 )); do
    curl -sf --unix-socket "$(sock_of "$1")" http://mnemosyne/readyz >/dev/null 2>&1 && return 0
    kill -0 "${PID[$1]}" 2>/dev/null || break
    sleep 0.1; waited=$(( waited + 1 ))
  done
  fail "site $1 never became ready on $2"; tail -30 "$ROOT/$1.log"
  return 1
}
dr_stop() { stop_peer_node "${PID[$1]}"; }

# py_db runs a read-only Python snippet against a database file; db is bound.
py_db() { # path snippet
  python3 -c "import sqlite3,sys
db=sqlite3.connect('file:'+sys.argv[1]+'?mode=ro',uri=True)
$2" "$1"
}
fenced() { py_db "$(db_of "$1")" "print(db.execute(\"SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id=1000000 AND is_applied=1)\").fetchone()[0])"; }

# upload node count → appends the new hashes to UPLOADED_<node>
upload() {
  local node=$1 n=$2 i f h
  for (( i = 0; i < n; i++ )); do
    f="$ROOT/blob.$node.$RANDOM$RANDOM"
    head -c 131072 /dev/urandom > "$f"
    h=$("$GEN" -hash "$f")
    api "$node" "/api/v1/vault/blobs/$h" -X PUT -H 'Content-Type: application/octet-stream' --data-binary @"$f" -o /dev/null
    eval "UPLOADED_$node+=(\"$h\")"
  done
}
# holds_all node hash... — 0 once node's content store holds every hash, nudging
# its reconcile so the wait is on the one-second placement question.
holds_all() {
  local node=$1 h; shift
  api "$node" "/api/v1/peers/site-$node/reconcile" -X POST -o /dev/null 2>/dev/null || true
  for h in "$@"; do [[ "$(peer_holds "$ROOT/$node/data/cas" "$h")" == "1" ]] || return 1; done
}
pushed_to() { # binary from to → 0 when a backup push from `from` reached site `to`
  local out
  out=$("$1" --config "$ROOT/$2.yaml" backup push --json 2>>"$ROOT/$2.log") || return 1
  [[ "$(jq -r --arg n "site-$3" '[.peers[] | select(.name == $n) | .ok] | first' <<<"$out")" == "true" ]]
}
cross_check() { # label — blobs uploaded so far sit at both sites
  wait_for "site B does not hold every blob uploaded at A ($1)" 600 holds_all b "${UPLOADED_a[@]}"
  wait_for "site A does not hold every blob uploaded at B ($1)" 600 holds_all a "${UPLOADED_b[@]}"
  pass "every vault blob uploaded at either site is held at both ($1: ${#UPLOADED_a[@]} from A, ${#UPLOADED_b[@]} from B)"
}
UPLOADED_a=(); UPLOADED_b=()

# ===========================================================================
note "1. two sites on $OLD_REF, paired as siblings"
# ===========================================================================
TOKEN[a]=$("$OLD" --config "$ROOT/a.yaml" token create drill --scopes admin --json | jq -r .token)
TOKEN[b]=$("$OLD" --config "$ROOT/b.yaml" token create drill --scopes admin --json | jq -r .token)
dr_start a "$OLD"; dr_start b "$OLD"
KEY_A=$(cli "$OLD" a peers list --json | jq -r '.[] | select(.is_self) | .public_key')
KEY_B=$(cli "$OLD" b peers list --json | jq -r '.[] | select(.is_self) | .public_key')
cli "$OLD" a peers add --name site-b --site site-b --mode full --public-key "$KEY_B" --endpoint "https://127.0.0.1:$PORT_B" --json >/dev/null
cli "$OLD" b peers add --name site-a --site site-a --mode full --public-key "$KEY_A" --endpoint "https://127.0.0.1:$PORT_A" --json >/dev/null
cli "$OLD" a peers add --name site-a --public-key "$KEY_A" --endpoint "https://127.0.0.1:$PORT_A" --json >/dev/null
cli "$OLD" b peers add --name site-b --public-key "$KEY_B" --endpoint "https://127.0.0.1:$PORT_B" --json >/dev/null
B_AT_A=$(cli "$OLD" a peers list --json | jq -r '.[] | select(.name == "site-b") | .id')
A_AT_B=$(cli "$OLD" b peers list --json | jq -r '.[] | select(.name == "site-a") | .id')
dr_stop a; dr_stop b
dr_config a "$PORT_A" "  siblings: [\"$B_AT_A\"]"
dr_config b "$PORT_B" "  siblings: [\"$A_AT_B\"]"
dr_start a "$OLD"; dr_start b "$OLD"

upload a 6; upload b 6
cross_check "both on $OLD_REF"
if pushed_to "$OLD" a b && pushed_to "$OLD" b a; then
  pass "control-plane backups are pushed both ways on $OLD_REF"
else
  fail "a backup push between the two $OLD_REF sites failed"
fi

# ===========================================================================
note "2. the canary: site B is snapshotted and moves to the new release"
# ===========================================================================
dr_stop b
mkdir -p "$ROOT/b-snapshot"
cp "$(db_of b)"* "$ROOT/b-snapshot/"
pass "site B stopped and snapshotted ($(du -h "$(db_of b)" | cut -f1))"

assert_refuses "the new release's one-shot command refuses a database its controller has not adopted" \
  "legacy schema chain" "$NEW" --config "$ROOT/b.yaml" token create refused --json
assert_eq "$(fenced b)" "0" "and left it unfenced, so the snapshot just taken is still the rollback"

T0=$(date +%s)
dr_start b "$NEW"
pass "site B started on the new release in $(( $(date +%s) - T0 ))s, adopting its database"
SYS=$(api b /api/v1/system)
assert_eq "$(jq -r '.schema_version' <<<"$SYS")" "2" "site B reports the fabric chain's version"
assert_eq "$(jq -r '[.schema_chains[] | .unapplied | length] | add' <<<"$SYS")" "0" "both chains are fully applied"
assert_eq "$(jq -r '.drift.schema.status' <<<"$SYS")" "current" "and its schema drift is current"
assert_eq "$(fenced b)" "1" "site B's database is fenced against earlier binaries"
assert_eq "$(cli "$NEW" b peers list --json | jq -r 'length >= 2')" "true" "site B's peer list answers on the adopted database"

upload a 4; upload b 4
CANARY_B=("${UPLOADED_b[@]: -4}")
cross_check "mixed fleet: A on $OLD_REF, B on the new release"
if pushed_to "$OLD" a b; then pass "a backup from the $OLD_REF site is accepted by the new site"; else fail "the new site refused a backup from the $OLD_REF site"; fi
if pushed_to "$NEW" b a; then pass "a backup from the new site verifies and is held by the $OLD_REF site"; else fail "the $OLD_REF site refused a backup from the new site"; fi
if "$NEW" --config "$ROOT/b.yaml" gc --apply --grace 1ns --json >/dev/null 2>>"$ROOT/b.log"; then
  pass "GC runs on the adopted site with the NoMedia ledger"
else
  fail "GC failed on the adopted site"
fi
assert_eq "$(for h in "${UPLOADED_a[@]}" "${UPLOADED_b[@]}"; do peer_holds "$ROOT/b/data/cas" "$h"; done | sort -u | tr -d '\n')" "1" \
  "and it reclaimed none of the placed vault blobs"

# ===========================================================================
note "3. the fence and the rollback"
# ===========================================================================
dr_stop b
assert_refuses "the $OLD_REF release refuses the adopted database" "newer than this binary" \
  "$OLD" --config "$ROOT/b.yaml" all
assert_refuses "and so does its one-shot command" "newer than this binary" \
  "$OLD" --config "$ROOT/b.yaml" token create refused --json
rm -f "$(db_of b)"*
cp "$ROOT/b-snapshot/"* "$ROOT/b/data/"
dr_start b "$OLD" && pass "restoring the snapshot brings site B back on $OLD_REF (the rollback)"
assert_eq "$(fenced b)" "0" "the restored database is the unfenced one"
assert_eq "$(cli "$OLD" b peers list --json | jq -r 'length >= 2')" "true" "and site B's peers are as they were"
# What site B wrote during the canary is lost with the rollback — the runbook
# says so — so the blobs uploaded there in that window leave the expected set.
KEPT_B=()
for h in "${UPLOADED_b[@]}"; do [[ " ${CANARY_B[*]} " == *" $h "* ]] || KEPT_B+=("$h"); done
UPLOADED_b=("${KEPT_B[@]}")
pass "the ${#CANARY_B[@]} blobs uploaded at site B during the canary are, as documented, lost with the rollback"
dr_stop b
dr_start b "$NEW" && pass "the new release adopts the restored database again"
assert_eq "$(fenced b)" "1" "fenced again"

# ===========================================================================
note "4. the second site: site A moves to the new release"
# ===========================================================================
dr_stop a
dr_start a "$NEW"
for n in a b; do
  SYS=$(api "$n" /api/v1/system)
  assert_eq "$(jq -r '.schema_version' <<<"$SYS"),$(jq -r '[.schema_chains[] | .unapplied | length] | add' <<<"$SYS"),$(fenced "$n")" "2,0,1" \
    "site ${n^^} is on the split chains, fully applied and fenced"
done
upload a 3; upload b 3
cross_check "both on the new release"
if pushed_to "$NEW" a b && pushed_to "$NEW" b a; then pass "backups are pushed both ways between the two new sites"; else fail "a backup push between the new sites failed"; fi
for n in a b; do
  "$NEW" --config "$ROOT/$n.yaml" gc --apply --grace 1ns --json >/dev/null 2>>"$ROOT/$n.log" || fail "GC failed at site $n"
done
assert_eq "$(for n in a b; do for h in "${UPLOADED_a[@]}" "${UPLOADED_b[@]}"; do peer_holds "$ROOT/$n/data/cas" "$h"; done; done | sort -u | tr -d '\n')" "1" \
  "GC at both sites spared every placed vault blob"
dr_stop a; dr_stop b

# ===========================================================================
note "5. size: adopting a legacy database with $DRILL_BLOBS blob and replica rows"
# ===========================================================================
dr_config big 0 ""
sed -i.bak '/listen:/d' "$ROOT/big.yaml" && rm -f "$ROOT/big.yaml.bak"
mkdir -p "$ROOT/big"
"$OLD" --config "$ROOT/big.yaml" token create drill --scopes admin --json >/dev/null
dr_start big "$OLD"; dr_stop big
python3 - "$(db_of big)" "$DRILL_BLOBS" <<'PY'
import sqlite3, sys
path, n = sys.argv[1], int(sys.argv[2])
db = sqlite3.connect(path)
self_id = db.execute("SELECT id FROM peers WHERE is_self = 1").fetchone()[0]
ts = "2026-10-15T00:00:00Z"
with db:
    db.executemany("INSERT INTO blobs (hash, size, first_seen_at) VALUES (?, ?, ?)",
                   (("blake3:%064x" % (i + 1), 1048576, ts) for i in range(n)))
    db.executemany("INSERT INTO replicas (blob_hash, peer_id, bytes_present, updated_at) VALUES (?, ?, ?, ?)",
                   (("blake3:%064x" % (i + 1), self_id, 1048576, ts) for i in range(n)))
db.execute("PRAGMA wal_checkpoint(TRUNCATE)")
db.close()
PY
pass "built a legacy database of $(du -h "$(db_of big)" | cut -f1)"
T0=$(date +%s)
dr_start big "$NEW"
ADOPT_SECS=$(( $(date +%s) - T0 ))
dr_stop big
assert_eq "$(fenced big)" "1" "the new release adopted it"
if (( ADOPT_SECS <= DRILL_ADOPT_BUDGET )); then
  pass "its first start, adoption included, took ${ADOPT_SECS}s (budget ${DRILL_ADOPT_BUDGET}s)"
else
  fail "its first start took ${ADOPT_SECS}s, past the ${DRILL_ADOPT_BUDGET}s budget"
fi

# ===========================================================================
note "verdict"
# ===========================================================================
if (( FAILED )); then
  printf '\nUPGRADE DRILL FAILED — %d assertions, %d failed, in %ss. First failure:\n  %s\n' \
    "$ASSERTIONS" "${#FAILURES[@]}" "$(( $(date +%s) - START ))" "${FAILURES[0]}"
  exit 1
fi
printf '\nupgrade drill passed — %d assertions in %ss\n' "$ASSERTIONS" "$(( $(date +%s) - START ))"
