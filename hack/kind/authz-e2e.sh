#!/usr/bin/env bash
# Write authorization against a REAL API server: TokenReview with projected ServiceAccount tokens.
#
#   kind cluster (created here, deleted on exit, by exact name)
#   ├─ ClickHouse 26.8
#   └─ showback (the local `go build` binary run from a hostPath; its Deployment, env and RBAC
#      are the chart's own, rendered with helm template and patched only for image and command)
#
# Callers are pods with a projected token (audience showback, 3600 s). The token is read inside
# the pod by curl and never printed.
#
# Proves: no token / garbage / a token for another audience -> 401; a mapped ServiceAccount
# writes its own source (202, rows land) and not another (403, nothing stored), also for a
# mixed batch and for a record without a source; an unmapped ServiceAccount -> 403; admin
# endpoints need admin: true; reads stay open.
#
# Locally: under the shared lock, and only when the host is idle. CI runs it in the kind job.
set -uo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../.." && pwd)
CLUSTER=showback-authz-e2e
NS=showback-e2e
WORK=${WORK:-$ROOT/hack/.work}
mkdir -p "$WORK"
KCFG="$WORK/kind.kubeconfig"
PASS=0 FAIL=0
pass() { PASS=$((PASS + 1)); echo "PASS  $*"; }
fail() { FAIL=$((FAIL + 1)); echo "FAIL  $*"; }
diag() { k -n $NS get pods -o wide; k -n $NS describe pods -l app.kubernetes.io/name=showback | tail -40; k -n $NS logs deploy/sb-showback --tail=30; }
step() { echo; echo "== $*"; }
k() { kubectl --kubeconfig "$KCFG" --context "kind-$CLUSTER" "$@"; }

# Disk gate: a kind cluster plus images needs room. Never prune anything.
docker system df
free_gb=$(( $(df -Pk "$WORK" | awk 'NR==2{print $4}') / 1048576 ))
if [ "${free_gb:-0}" -lt 10 ]; then echo "only ${free_gb}G free, need 10G: not starting"; exit 1; fi
if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then echo "cluster $CLUSTER already exists and is not ours: not touching it"; exit 1; fi

CREATED=0
cleanup() {
  if [ "$CREATED" = 1 ] && [ "${KEEP:-0}" != 1 ]; then
    kind delete cluster --name "$CLUSTER" --kubeconfig "$KCFG" >/dev/null 2>&1
    rm -f "$KCFG"
  fi
}
trap cleanup EXIT INT TERM

step "0. cluster + binary"
CREATED=1
kind create cluster --name "$CLUSTER" --kubeconfig "$KCFG" --wait 120s >/dev/null 2>&1 || { fail "kind create"; exit 1; }
NODE="$CLUSTER-control-plane"
case "$(docker exec "$NODE" uname -m)" in aarch64 | arm64) GOARCH=arm64 ;; *) GOARCH=amd64 ;; esac
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=$GOARCH go build -trimpath -o "$WORK/showback" .) && pass "showback built (linux/$GOARCH)" || { fail "go build"; exit 1; }
docker exec "$NODE" mkdir -p /opt/showback
docker cp "$WORK/showback" "$NODE:/opt/showback/showback" >/dev/null && docker exec "$NODE" chmod 0755 /opt/showback/showback

step "1. ClickHouse, ServiceAccounts, showback from the chart"
k create ns $NS >/dev/null
k -n $NS apply -f - >/dev/null <<'YAML'
apiVersion: apps/v1
kind: Deployment
metadata: {name: clickhouse}
spec:
  replicas: 1
  selector: {matchLabels: {app: clickhouse}}
  template:
    metadata: {labels: {app: clickhouse}}
    spec:
      containers:
        - name: clickhouse
          image: clickhouse/clickhouse-server:26.8-alpine
          env: [{name: CLICKHOUSE_SKIP_USER_SETUP, value: "1"}]
          ports: [{containerPort: 9000}]
---
apiVersion: v1
kind: Service
metadata: {name: clickhouse}
spec:
  selector: {app: clickhouse}
  ports: [{port: 9000}]
YAML
for sa in collector intruder ops; do k -n $NS create sa $sa >/dev/null; done
P="system:serviceaccount:$NS"
WRITERS='[{"user":"'$P':collector","sources":["cmp-usage-collector"]},{"user":"'$P':ops","admin":true}]'
CHART=$(mktemp -d)
cp -r "$ROOT/helm/showback" "$CHART/" && sed -i.bak 's/CHART_VERSION/0.0.0-e2e/g' "$CHART/showback/Chart.yaml" "$CHART/showback/values.yaml"
render() { helm template sb "$CHART/showback" -n $NS --set clickhouse.address=clickhouse.$NS.svc:9000 --set-json "auth.writers=$WRITERS" "$@"; }
render --show-only templates/serviceaccount.yaml | k -n $NS apply -f - >/dev/null
render --show-only templates/auth-delegator.yaml | k apply -f - >/dev/null && pass "chart's ServiceAccount + auth-delegator binding applied"
render --show-only templates/deployment.yaml | k -n $NS apply -f - >/dev/null
render --show-only templates/service.yaml | k -n $NS apply -f - >/dev/null
k -n $NS patch deploy sb-showback --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/image","value":"busybox:1.37"},
 {"op":"add","path":"/spec/template/spec/containers/0/command","value":["/opt/showback/showback"]},
 {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts","value":[{"name":"bin","mountPath":"/opt/showback"}]},
 {"op":"add","path":"/spec/template/spec/volumes","value":[{"name":"bin","hostPath":{"path":"/opt/showback","type":"Directory"}}]},
 {"op":"add","path":"/spec/template/spec/securityContext/runAsUser","value":65532}]' >/dev/null
k -n $NS rollout status deploy/clickhouse --timeout=300s >/dev/null && pass "clickhouse up" || { fail "clickhouse"; exit 1; }
k -n $NS rollout status deploy/sb-showback --timeout=300s >/dev/null && pass "showback up (migrated, in enforce mode)" || { fail "showback"; diag; exit 1; }
k -n $NS get deploy sb-showback -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="AUTH_MODE")].value}' | grep -qx enforce && pass "AUTH_MODE=enforce (chart default)" || fail "AUTH_MODE"

step "2. callers with projected tokens (audience showback)"
caller() { # name serviceaccount
  k -n $NS apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1}
spec:
  serviceAccountName: $2
  containers:
    - name: c
      image: curlimages/curl:8.11.1
      command: ["sleep", "3600"]
      volumeMounts: [{name: tok, mountPath: /var/run/showback}]
  volumes:
    - name: tok
      projected:
        sources:
          - serviceAccountToken: {audience: showback, expirationSeconds: 3600, path: token}
YAML
}
caller collector collector; caller intruder intruder; caller ops ops
for p in collector intruder ops; do k -n $NS wait --for=condition=Ready pod/$p --timeout=300s >/dev/null || fail "pod $p"; done

URL=http://sb-showback.$NS.svc:8080
# post <pod> <path> <tokenfile|none|garbage> <body>  -> prints the HTTP code only
post() {
  local pod=$1 path=$2 tok=$3 body=$4 hdr=""
  case "$tok" in
    none) ;;
    garbage) hdr='-H "Authorization: Bearer not-a-token"' ;;
    *) hdr='-H "Authorization: Bearer $(cat '$tok')"' ;;
  esac
  k -n $NS exec -i "$pod" -- sh -c "curl -s -o /dev/null -w '%{http_code}' -X POST $hdr -H 'Content-Type: application/json' --data-binary @- '$URL$path'" <<<"$body"
}
rec() { printf '{"org":"o","tenant":"t","blueprint":"b","resourceId":"%s","metric":"m","quantity":1,"unit":"u","windowStart":"2026-01-01T00:00:00Z","windowEnd":"2026-01-01T01:00:00Z"%s}' "$1" "${2:+,\"source\":\"$2\"}"; }
want() { [ "$2" = "$3" ] && pass "$1 -> $2" || fail "$1: got $2, want $3"; }
CH() { k -n $NS exec deploy/clickhouse -- clickhouse-client -q "$1"; }
TOK=/var/run/showback/token
SATOK=/var/run/secrets/kubernetes.io/serviceaccount/token # audience: the API server, not showback

step "3. authentication"
want "no token"                         "$(post collector /v1/usage none "$(rec a1 cmp-usage-collector)")" 401
want "garbage token"                    "$(post collector /v1/usage garbage "$(rec a1 cmp-usage-collector)")" 401
want "token for the API server audience" "$(post collector /v1/usage $SATOK "$(rec a1 cmp-usage-collector)")" 401
want "no token on pricelists"           "$(post ops /v1/pricelists none '{}')" 401
want "no token on rerate"               "$(post ops '/v1/admin/rerate?from=2026-01-01&to=2026-01-02' none '')" 401

step "4. source authorization (real TokenReview, real username)"
want "collector, its own source"        "$(post collector /v1/usage $TOK "[$(rec own1 cmp-usage-collector)]")" 202
want "collector, another source"        "$(post collector /v1/usage $TOK "[$(rec forged1 host-meter)]")" 403
want "collector, mixed batch"           "$(post collector /v1/usage $TOK "[$(rec mix1 cmp-usage-collector),$(rec mix2 host-meter)]")" 403
want "collector, no source (default)"   "$(post collector /v1/usage $TOK "[$(rec def1)]")" 403
want "unmapped ServiceAccount"          "$(post intruder /v1/usage $TOK "[$(rec intr1 cmp-usage-collector)]")" 403
n=$(CH "SELECT count() FROM showback.usage_records WHERE resource_id IN ('own1')" 2>&1)
want "stored: the accepted record"      "$n" 1
n=$(CH "SELECT count() FROM showback.usage_records WHERE resource_id IN ('forged1','mix1','mix2','def1','intr1')" 2>&1)
want "stored: nothing from refused writes" "$n" 0

step "5. admin"
want "collector cannot rerate"          "$(post collector '/v1/admin/rerate?from=2026-01-01&to=2026-01-02' $TOK '')" 403
want "collector cannot load prices"     "$(post collector /v1/pricelists $TOK '{}')" 403
want "ops rerates"                      "$(post ops '/v1/admin/rerate?from=2026-01-01&to=2026-01-02' $TOK '')" 202
want "ops cannot write usage"           "$(post ops /v1/usage $TOK "[$(rec ops1 cmp-usage-collector)]")" 403
PRICE='{"priceListId":"p","blueprint":"b","metric":"m","unit":"u","unitPrice":0.05,"validFrom":"2026-01-01T00:00:00Z"}'
want "ops loads a price"                "$(post ops /v1/pricelists $TOK "$PRICE")" 202

step "6. reads are unchanged"
want "GET /v1/showback without a token" "$(k -n $NS exec collector -- curl -s -o /dev/null -w '%{http_code}' "$URL/v1/showback")" 200
want "GET /v1/pricelists without a token" "$(k -n $NS exec collector -- curl -s -o /dev/null -w '%{http_code}' "$URL/v1/pricelists")" 200

step "7. the token never reaches the logs"
if k -n $NS logs deploy/sb-showback | grep -q 'eyJ'; then fail "a JWT-shaped string is in the showback log"; else pass "no token in the showback log"; fi

echo; echo "passed=$PASS failed=$FAIL"
[ "$FAIL" = 0 ]
