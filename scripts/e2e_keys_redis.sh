#!/usr/bin/env bash
# End-to-end check of the managed key store against a real Redis.
#
# This is the script that caught what the unit tests could not: a REVOKE on a
# second replica returning 404 for a key created on the first, and a last_seen
# write that could undo a revocation. It is manual, not part of `go test`, because
# it needs two running servers and a Redis.
#
# Usage (two replicas, one Redis):
#   redis-server --port 6379 &
#   ADMIN_KEY=0123456789abcdef0123456789abcdef KEY_CACHE_TTL=2s \
#     REDIS_URL=redis://127.0.0.1:6379/0 HTTP_ADDR=:18082 ./tavilyd &
#   ADMIN_KEY=0123456789abcdef0123456789abcdef KEY_CACHE_TTL=2s \
#     REDIS_URL=redis://127.0.0.1:6379/0 HTTP_ADDR=:18083 ./tavilyd &
#   scripts/e2e_keys_redis.sh
#
# Overrides: BASE_A, BASE_B, ADMIN_KEY, REDIS_CLI, REDIS_ARGS.
# It flushes db 0, so never point it at a database you care about.

set -u

A=${BASE_A:-http://127.0.0.1:18082}
B=${BASE_B:-http://127.0.0.1:18083}
ADM=${ADMIN_KEY:-0123456789abcdef0123456789abcdef}
CLI=${REDIS_CLI:-redis-cli}
REDIS_ARGS=${REDIS_ARGS:--h 127.0.0.1}

PASS=0
FAIL=0

# mktemp gives a POSIX path, but on Git Bash for Windows the JSON is parsed by a
# native python that only understands drive-letter paths, so translate with cygpath
# when it exists and keep the POSIX path elsewhere.
BODY=$(mktemp -t e2e-keys.XXXXXX)
BODY_WIN=$BODY
if command -v cygpath >/dev/null 2>&1; then
  BODY_WIN=$(cygpath -w "$BODY")
fi
trap 'rm -f "$BODY"' EXIT
export BODY_WIN

say() { printf '\n=== %s\n' "$*"; }

check() { # check <label> <expected> <actual>
  if [ "$2" = "$3" ]; then
    printf '  PASS  %-58s %s\n' "$1" "$3"; PASS=$((PASS+1))
  else
    printf '  FAIL  %-58s got %s want %s\n' "$1" "$3" "$2"; FAIL=$((FAIL+1))
  fi
}

code() { curl -s -o "$BODY" -w '%{http_code}' "$@"; }

# Prints one expression from the last response body. The body is parsed by python
# rather than by hand so a field named "key" cannot be confused with JSON shape.
jq_() { python3 -c "import json,os;d=json.load(open(os.environ['BODY_WIN']));print($1)"; }

say "0. Empty store, then POST /keys on replica A"
"$CLI" $REDIS_ARGS FLUSHDB >/dev/null
c=$(code -X POST "$A/keys" -H "Authorization: Bearer $ADM" -H 'Content-Type: application/json' -d '{"label":"e2e-first","credit_limit":10}')
check "status" 201 "$c"
KEY1=$(jq_ "d['key']"); ID1=$(jq_ "d['id']")
echo "  key=$KEY1"
echo "  id =$ID1"
check "key prefix" "tvly-" "${KEY1:0:5}"
check "id is 16 hex" "16" "${#ID1}"
check "note says not recoverable" "yes" "$(jq_ "'yes' if 'cannot be shown again' in d['note'] else 'no'")"

say "2. GET /keys lists it and never leaks the secret"
c=$(code "$A/keys" -H "Authorization: Bearer $ADM")
check "status" 200 "$c"
check "count" "1" "$(jq_ "d['count']")"
check "ids match" "$ID1" "$(jq_ "d['keys'][0]['id']")"
check "secret absent from body" "no" "$(grep -qF "$KEY1" "$BODY" && echo yes || echo no)"
check "bare entropy absent from body" "no" "$(grep -qF "${KEY1#tvly-}" "$BODY" && echo yes || echo no)"

say "3. Credential separation"
check "customer key on admin route" 401 "$(code "$A/keys" -H "Authorization: Bearer $KEY1")"
check "admin key on customer route" 401 "$(code "$A/usage" -H "Authorization: Bearer $ADM")"
check "no credential on customer route" 401 "$(code "$A/usage")"

say "4. The issued key authenticates on both replicas (through Redis)"
check "replica A /usage" 200 "$(code "$A/usage" -H "Authorization: Bearer $KEY1")"
echo "  billing: $(jq_ "d['requests']") request(s), $(jq_ "d['credits']") credit(s)"
sleep 2.2   # let B's snapshot go stale, so this answer has to come from Redis
check "replica B /usage after TTL" 200 "$(code "$B/usage" -H "Authorization: Bearer $KEY1")"

say "5. last_seen lands in its own hash and the record keeps no secret"
SEEN=$("$CLI" $REDIS_ARGS HGET apikeys:v1:seen "$ID1")
echo "  apikeys:v1:seen[$ID1] = $SEEN"
check "seen field present" "yes" "$([ -n "$SEEN" ] && echo yes || echo no)"
REC=$("$CLI" $REDIS_ARGS HGET apikeys:v1 "$ID1")
echo "  apikeys:v1[$ID1]    = $REC"
check "record has no plaintext key" "no" "$(printf '%s' "$REC" | grep -qF "$KEY1" && echo yes || echo no)"
check "record is not revoked yet" "no" "$(printf '%s' "$REC" | grep -q '"revoked":true' && echo yes || echo no)"

say "6. POST /keys ignores Idempotency-Key (a replay would leak the secret)"
c1=$(code -X POST "$A/keys" -H "Authorization: Bearer $ADM" -H 'Content-Type: application/json' -H 'Idempotency-Key: e2e-issue-twice' -d '{"label":"e2e-idem"}')
ID2=$(jq_ "d['id']")
c2=$(code -X POST "$A/keys" -H "Authorization: Bearer $ADM" -H 'Content-Type: application/json' -H 'Idempotency-Key: e2e-issue-twice' -d '{"label":"e2e-idem"}')
ID3=$(jq_ "d['id']")
check "first call" 201 "$c1"
check "second call" 201 "$c2"
check "two different keys issued" "different" "$([ "$ID2" != "$ID3" ] && echo different || echo same)"
check "no replay header" "" "$(curl -s -D- -o /dev/null -X POST "$A/keys" -H "Authorization: Bearer $ADM" -H 'Content-Type: application/json' -H 'Idempotency-Key: e2e-issue-twice' -d '{"label":"e2e-idem"}' | grep -i '^x-idempotent-replay' | tr -d '\r')"

say "7. Revoke on A is immediate locally and reaches B within the TTL"
c=$(code -X DELETE "$A/keys/$ID1" -H "Authorization: Bearer $ADM")
check "revoke status" 200 "$c"
check "revoked flag in response" "True" "$(jq_ "d['revoked']")"
check "A rejects at once" 401 "$(code "$A/usage" -H "Authorization: Bearer $KEY1")"
sleep 2.3
check "B rejects after TTL" 401 "$(code "$B/usage" -H "Authorization: Bearer $KEY1")"
check "revoke is idempotent" 200 "$(code -X DELETE "$A/keys/$ID1" -H "Authorization: Bearer $ADM")"
check "unknown id" 404 "$(code -X DELETE "$A/keys/0123456789abcdef" -H "Authorization: Bearer $ADM")"

say "8. Admin calls on B work for a key created on A (no stale-snapshot 404)"
c=$(code -X POST "$A/keys" -H "Authorization: Bearer $ADM" -H 'Content-Type: application/json' -d '{"label":"e2e-cross-replica"}')
KEY4=$(jq_ "d['key']"); ID4=$(jq_ "d['id']")
check "create on A" 201 "$c"
# B loaded its map before that create and is still inside its TTL.
check "B can revoke it immediately" 200 "$(code -X DELETE "$B/keys/$ID4" -H "Authorization: Bearer $ADM")"
check "record says revoked in storage" "yes" "$("$CLI" $REDIS_ARGS HGET apikeys:v1 "$ID4" | grep -q '"revoked":true' && echo yes || echo no)"
check "B rejects it at once" 401 "$(code "$B/usage" -H "Authorization: Bearer $KEY4")"

say "9. A last_seen write must not resurrect a key revoked elsewhere"
c=$(code -X POST "$A/keys" -H "Authorization: Bearer $ADM" -H 'Content-Type: application/json' -d '{"label":"e2e-resurrect"}')
KEY5=$(jq_ "d['key']"); ID5=$(jq_ "d['id']")
check "create on A" 201 "$c"
code -X DELETE "$B/keys/$ID5" -H "Authorization: Bearer $ADM" >/dev/null
# A still has it live in its own snapshot, so this request fires a last_seen write.
check "A still accepts it from its snapshot" 200 "$(code "$A/usage" -H "Authorization: Bearer $KEY5")"
sleep 0.3
check "record still revoked after the last_seen write" "yes" "$("$CLI" $REDIS_ARGS HGET apikeys:v1 "$ID5" | grep -q '"revoked":true' && echo yes || echo no)"
sleep 2.3
check "A rejects it once its snapshot expires" 401 "$(code "$A/usage" -H "Authorization: Bearer $KEY5")"

printf '\n=== RESULT: %d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]
