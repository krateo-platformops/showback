#!/usr/bin/env bash
# A span ARRIVES at a real OpenTelemetry collector (contrib, file exporter), through the exporter as showback uses it with a bare base address,
# and a tenant's name appears nowhere in what the collector wrote. Needs docker and go. Run on a disposable machine.
set -uo pipefail
ROOT=$(cd "$(dirname "$0")/../.." && pwd); W=$(mktemp -d); trap 'sudo docker rm -f otelc >/dev/null 2>&1; rm -rf "$W"' EXIT
chmod 777 "$W"
cat > "$W/c.yaml" <<'Y'
receivers: {otlp: {protocols: {http: {endpoint: 0.0.0.0:4318}}}}
exporters: {file: {path: /out/traces.json}}
service: {pipelines: {traces: {receivers: [otlp], exporters: [file]}}}
Y
sudo docker run -d --name otelc -p 4318:4318 -v "$W/c.yaml:/etc/c.yaml:ro" -v "$W:/out" mirror.gcr.io/otel/opentelemetry-collector-contrib:0.158.0@sha256:c5918f78992ee73b0d6f0e599423ac5ec52dd5d9726733114d6eca53d5a32ed5 --config=/etc/c.yaml >/dev/null || exit 2
for i in $(seq 1 30); do sudo docker logs otelc 2>&1 | grep -q "Everything is ready" && break; sleep 1; done
( cd "$ROOT" && REAL_COLLECTOR_ENDPOINT=http://127.0.0.1:4318 go test -count=1 -tags e2e -run TestRealCollector ./internal/telemetry/ ) || { echo "FAIL the test"; exit 1; }
sleep 3; F=$W/traces.json; fails=0
chk() { if eval "$2"; then echo "PASS $1"; else echo "FAIL $1"; fails=$((fails+1)); fi; }
chk "a span arrived at the collector (file not empty)" "[ -s $F ]"
chk "service.name is showback" "grep -q '\"stringValue\":\"showback\"' $F"
chk "span GET /v1/showback" "grep -q 'GET /v1/showback' $F"
chk "span POST /v1/usage" "grep -q 'POST /v1/usage' $F"
chk "http.response.status_code recorded" "grep -q 'http.response.status_code' $F"
chk "CONTROL: the health call left no span" "! grep -q healthz $F"
chk "CONTROL: the tenant's name is nowhere in what arrived" "! grep -q REALSENTINELTENANT $F"
chk "CONTROL: the query string is nowhere" "! grep -q 'from=2026' $F"
echo "$fails failure(s)"; exit $fails
