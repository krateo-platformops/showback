#!/usr/bin/env bash
# Run a built showback image against a real ClickHouse and assert that it migrates and
# serves: /readyz answers 200, and the usage_records table (the contract other components
# write into) exists in the configured database.
#
#   usage: hack/smoke.sh <image>      (ClickHouse native on 127.0.0.1:9000, HTTP on :8123)
# AUTH_MODE=off: outside a cluster there is no API server to review tokens with (enforce needs one).
# The authorization itself is proven on kind by hack/kind/authz-e2e.sh.
set -euo pipefail
IMAGE="${1:?image}"
DB="${CLICKHOUSE_DATABASE:-showback}"
docker rm -f showback-smoke >/dev/null 2>&1 || true
docker run -d --name showback-smoke --network host \
  -e CLICKHOUSE_ADDR=127.0.0.1:9000 -e CLICKHOUSE_DATABASE="$DB" -e PORT=18080 -e AUTH_MODE=off "$IMAGE" >/dev/null
trap 'docker rm -f showback-smoke >/dev/null 2>&1 || true' EXIT
ok=""
for _ in $(seq 1 60); do
  if [ "$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:18080/readyz)" = 200 ]; then ok=1; break; fi
  sleep 2
done
docker logs showback-smoke 2>&1 | tail -20
[ -n "$ok" ] || { echo "::error::showback never became ready"; exit 1; }
n=$(curl -s "http://127.0.0.1:8123/?query=SELECT+count()+FROM+system.tables+WHERE+database='${DB}'+AND+name='usage_records'")
[ "$n" = "1" ] || { echo "::error::migration did not create ${DB}.usage_records (got '${n}')"; exit 1; }
echo "showback migrated: ${DB}.usage_records exists, /readyz 200"
