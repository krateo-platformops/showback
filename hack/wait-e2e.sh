#!/usr/bin/env bash
# Prove showback waits for ClickHouse instead of exiting: start showback first, ClickHouse 30s later, and assert it
# becomes ready in the SAME process (no restart), with /healthz 200 and /readyz 503 while it waits.
#
#   usage: hack/wait-e2e.sh <showback-image> <clickhouse-image>
# The ClickHouse container is named like a Service that does not resolve yet, as on a cluster scaling up from zero:
# the first attempts fail with "no such host".
set -euo pipefail
IMAGE="${1:?showback image}"
CH_IMAGE="${2:?clickhouse image}"
NET=showback-wait-net
CH=clickhouse-wait
SB=showback-wait
PORT=18081
cleanup() { docker rm -f "$SB" "$CH" >/dev/null 2>&1 || true; docker network rm "$NET" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup
docker network create "$NET" >/dev/null
docker run -d --name "$SB" --network "$NET" -p "$PORT:$PORT" --restart=on-failure \
  -e CLICKHOUSE_ADDR="$CH:9000" -e PORT="$PORT" -e AUTH_MODE=off "$IMAGE" >/dev/null
code() { curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT$1" || true; }

for _ in $(seq 1 20); do [ "$(code /healthz)" = 200 ] && break; sleep 1; done
[ "$(code /healthz)" = 200 ] || { echo "::error::/healthz is not up while ClickHouse is absent"; docker logs "$SB"; exit 1; }
sleep 30
[ "$(code /healthz)" = 200 ] || { echo "::error::liveness failed while waiting"; docker logs "$SB"; exit 1; }
[ "$(code /readyz)" = 503 ] || { echo "::error::/readyz must be 503 while ClickHouse is absent"; docker logs "$SB"; exit 1; }
[ "$(docker inspect -f '{{.State.Running}}' "$SB")" = true ] || { echo "::error::showback exited while waiting"; docker logs "$SB"; exit 1; }
docker logs "$SB" 2>&1 | grep -q '"waiting for clickhouse"' || { echo "::error::no wait attempt logged"; docker logs "$SB"; exit 1; }

docker run -d --name "$CH" --network "$NET" -e CLICKHOUSE_SKIP_USER_SETUP=1 "$CH_IMAGE" >/dev/null
ok=""
for _ in $(seq 1 90); do [ "$(code /readyz)" = 200 ] && { ok=1; break; }; sleep 2; done
docker logs "$SB" 2>&1 | tail -15
[ -n "$ok" ] || { echo "::error::showback never became ready after ClickHouse started"; exit 1; }
rc=$(docker inspect -f '{{.RestartCount}}' "$SB")
[ "$rc" = 0 ] || { echo "::error::showback restarted $rc time(s): it must wait, not exit"; exit 1; }
echo "showback waited for ClickHouse and became ready with restartCount 0"
