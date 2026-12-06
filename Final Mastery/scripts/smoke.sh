#!/usr/bin/env bash
# Smoke test against a live base URL: health, album, upload->completed, fetch url, delete, url 404.
set -euo pipefail
B=${1:?base url}
A=$(uuidgen | tr A-Z a-z)
fail() { echo "SMOKE FAIL: $*"; exit 1; }
[[ $(curl -s "$B/health") == '{"status":"ok"}' ]] || fail health
c=$(curl -s -o /dev/null -w '%{http_code}' -X PUT "$B/albums/$A" -H 'Content-Type: application/json' \
  -d "{\"album_id\":\"$A\",\"title\":\"smoke\",\"description\":\"d\",\"owner\":\"o\"}")
[[ $c == 201 ]] || fail "put album $c"
[[ $(curl -s -o /dev/null -w '%{http_code}' "$B/albums/$A") == 200 ]] || fail "get album"
head -c 300000 /dev/urandom > /tmp/smoke.$$.jpg
R=$(curl -s -w ' %{http_code}' -F "photo=@/tmp/smoke.$$.jpg" "$B/albums/$A/photos")
[[ ${R##* } == 202 ]] || fail "upload $R"
P=$(echo "${R% *}" | jq -r .photo_id)
for i in $(seq 1 100); do
  S=$(curl -s "$B/albums/$A/photos/$P"); [[ $(echo "$S" | jq -r .status) == completed ]] && break; sleep 0.1
done
U=$(echo "$S" | jq -r .url); [[ $U == http* ]] || fail "not completed: $S"
curl -s "$U" | cmp -s - /tmp/smoke.$$.jpg || fail "url content mismatch"
[[ $(curl -s -o /dev/null -w '%{http_code}' -X DELETE "$B/albums/$A/photos/$P") == 204 ]] || fail delete
[[ $(curl -s -o /dev/null -w '%{http_code}' "$U") == 404 ]] || fail "url still served"
rm -f /tmp/smoke.$$.jpg
echo "SMOKE OK ($B, seq=$(echo "$S" | jq .seq))"
