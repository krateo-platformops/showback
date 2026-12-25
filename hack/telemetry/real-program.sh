#!/usr/bin/env bash
# The real showback program, started with OTEL_EXPORTER_OTLP_ENDPOINT pointing at a real OpenTelemetry collector and with NO ClickHouse
# behind it (the service waits for its database): the log says tracing is on, one call to /v1/showback answers 503 and leaves ONE span with
# status 503, /healthz leaves none, and a normal stop (SIGTERM) still delivers the last span. This covers main.go's wiring and the flush,
# which the package tests do not see. Needs docker and go. Run on a disposable machine.
set -uo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd); W=$(mktemp -d); PID=""
trap '[ -n "$PID" ] && kill -9 "$PID" 2>/dev/null; sudo docker rm -f otelp >/dev/null 2>&1; rm -rf "$W"' EXIT
chmod 777 "$W"
cat > "$W/c.yaml" <<'Y'
receivers: {otlp: {protocols: {http: {endpoint: 0.0.0.0:4318}}}}
exporters: {file: {path: /out/traces.json}}
service: {pipelines: {traces: {receivers: [otlp], exporters: [file]}}}
Y
sudo docker run -d --name otelp -p 4319:4318 -v "$W/c.yaml:/etc/c.yaml:ro" -v "$W:/out" mirror.gcr.io/otel/opentelemetry-collector-contrib:0.158.0@sha256:c5918f78992ee73b0d6f0e599423ac5ec52dd5d9726733114d6eca53d5a32ed5 --config=/etc/c.yaml >/dev/null || exit 2
for i in $(seq 1 30); do sudo docker logs otelp 2>&1 | grep -q "Everything is ready" && break; sleep 1; done
( cd "$ROOT" && go build -o "$W/showback" . ) || { echo "FAIL build"; exit 1; }
AUTH_MODE=off OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4319 CLICKHOUSE_ADDR=127.0.0.1:1 PORT=18080 "$W/showback" > "$W/log" 2>&1 &
PID=$!
for i in $(seq 1 30); do grep -q "showback listening" "$W/log" && break; sleep 1; done
fails=0
chk() { if eval "$2"; then echo "PASS $1"; else echo "FAIL $1"; fails=$((fails+1)); fi; }
chk "the program started and listens (no ClickHouse)" "grep -q 'showback listening' $W/log"
chk "the log says tracing on" "grep -q 'tracing on' $W/log"
code=$(curl -s -o /dev/null -w '%{http_code}' 'http://127.0.0.1:18080/v1/showback?from=2026-01-01&tenant=REALPROGRAMTENANT'); chk "/v1/showback answers 503 while the database is away (got $code)" "[ '$code' = 503 ]"
code=$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:18080/healthz); chk "/healthz answers 200 (got $code)" "[ '$code' = 200 ]"
stop_and_time() { # sets took (seconds) and rc (exit code); the program must be gone within 25 s
  local t=$SECONDS; kill -TERM "$PID"; for i in $(seq 1 25); do kill -0 "$PID" 2>/dev/null || break; sleep 1; done
  took=$((SECONDS - t)); if kill -0 "$PID" 2>/dev/null; then kill -9 "$PID"; rc=137; else wait "$PID"; rc=$?; fi; }
stop_and_time; PID=""
chk "a normal stop (SIGTERM) ends the program, with exit code 0 (took ${took}s, rc $rc)" "[ '$rc' = 0 ] && [ '$took' -le 12 ]"
sleep 3; F=$W/traces.json
chk "the collector wrote spans (file not empty)" "[ -s $F ]"
python3 - "$F" <<'P'
import json, sys
spans = []
for line in open(sys.argv[1]):
    line = line.strip()
    if not line: continue
    for rs in json.loads(line).get("resourceSpans", []):
        svc = [a["value"].get("stringValue") for a in rs.get("resource", {}).get("attributes", []) if a["key"] == "service.name"]
        for ss in rs.get("scopeSpans", []):
            for s in ss.get("spans", []):
                at = {a["key"]: next(iter(a["value"].values())) for a in s.get("attributes", [])}
                spans.append((svc, s["name"], at))
for s in spans: print("span:", s)
open("/tmp/real-program-spans", "w").write(json.dumps(spans))
P
info=$(python3 -c "
import json
sp = json.load(open('/tmp/real-program-spans'))
print('n=%d status=%s service=%s' % (len(sp), sp[0][2].get('http.response.status_code') if sp else '-', sp[0][0][0] if sp else '-'))
if sp: print('name=%s attrs=%s' % (sp[0][1], json.dumps(sp[0][2])))")
echo "spans: $info"
chk "exactly ONE span arrived" "[[ '$info' == n=1\ * ]]"
chk "its status code is 503" "[[ '$info' == *status=503* ]]"
chk "service.name is showback" "[[ '$info' == *service=showback* ]]"
chk "CONTROL: /healthz left no span" "! grep -qi healthz /tmp/real-program-spans"
chk "CONTROL: the tenant name is nowhere in the file" "! grep -q REALPROGRAMTENANT $F"
[ "$fails" = 0 ] || { echo "--- the program log ---"; cat "$W/log"; }
# PLANTED CASE: the collector's address swallows connections (accepts, never answers). The stop must still end within the limit (10 s, below the
# 30 s a pod gets by default), with exit code 0, and the way out while the start-up is still waiting for the database is the same stop.
python3 -c "
import socket, time
s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(('127.0.0.1', 4320)); s.listen(50)
c = []
while True:
    c.append(s.accept()[0])
" &
SINK=$!
sleep 1
AUTH_MODE=off OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4320 CLICKHOUSE_ADDR=127.0.0.1:1 PORT=18081 "$W/showback" > "$W/log2" 2>&1 &
PID=$!
for i in $(seq 1 30); do grep -q "showback listening" "$W/log2" && break; sleep 1; done
curl -s -o /dev/null --max-time 5 'http://127.0.0.1:18081/v1/showback?from=2026-01-01'
stop_and_time; PID=""
kill "$SINK" 2>/dev/null
chk "PLANTED: a collector that swallows connections does not hold the stop: ended in ${took}s (limit 10 s), exit code $rc" "[ '$rc' = 0 ] && [ '$took' -le 12 ]"
[ "$fails" = 0 ] || { echo "--- the second program log ---"; cat "$W/log2"; }
echo "$fails failure(s)"; exit $fails
