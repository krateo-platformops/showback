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
# ClickHouse runs WITHOUT a `default` user (hack/clickhouse/users-d.sh), and showback connects as
# showback_app, whose only privileges are hack/clickhouse/grants.sql: the price dictionary must
# price with showback's own credentials, and the raw usage sum (GET /v1/usage/sum) must answer
# exactly: its reader is allowed its metric, denied another, 401 without a token; a re-sent
# window counts once and unpriced usage counts.
#
# Reads across tenants (no tenant named: /v1/showback, /v1/pricelists, /v1/feeds, /v1/unattributed) need a token whose
# user is a reader of every metric: 401 without one, 403 for a metric-limited reader, a writer or a stranger, 200 for the
# chart's portal reader, whose credential is a service-account-token Secret mounted into a pod (never read here). A read
# that names exactly one tenant needs no token; two tenants are a 400.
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
diag() { k -n $NS get pods -o wide; k -n $NS describe pods -l app.kubernetes.io/name=showback | tail -40; k -n $NS logs deploy/sb-showback --tail=30; echo '-- clickhouse'; k -n $NS logs deploy/clickhouse --previous --tail=30 2>&1 | grep -a -E 'Code:|Exception|CANNOT|rror' | sed -E -f "$ROOT/hack/clickhouse/mask.sed" | cut -c1-600 | head; }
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
# ClickHouse without a default user: an admin for this harness, and showback_app with exactly the
# documented grants. The passwords are random, live in a Secret / ConfigMap of this throwaway
# cluster, and are never printed.
ADMIN_PW=$(openssl rand -hex 16); APP_PW=$(openssl rand -hex 16)
bash "$ROOT/hack/clickhouse/users-d.sh" "$ADMIN_PW" "$APP_PW" >"$WORK/users.xml"
k -n $NS create configmap ch-users --from-file=users.xml="$WORK/users.xml" >/dev/null
rm -f "$WORK/users.xml"
k -n $NS create secret generic ch-admin --from-literal=pw="$ADMIN_PW" >/dev/null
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
          env:
            - {name: CLICKHOUSE_SKIP_USER_SETUP, value: "1"}
            - name: ADMIN_PW
              valueFrom: {secretKeyRef: {name: ch-admin, key: pw}}
          ports: [{containerPort: 9000}]
          volumeMounts: [{name: users, mountPath: /etc/clickhouse-server/users.d, readOnly: true}]
      volumes:
        - name: users
          configMap: {name: ch-users}
---
apiVersion: v1
kind: Service
metadata: {name: clickhouse}
spec:
  selector: {app: clickhouse}
  ports: [{port: 9000}]
YAML
for sa in collector intruder ops reaper analyst; do k -n $NS create sa $sa >/dev/null; done
P="system:serviceaccount:$NS"
WRITERS='[{"user":"'$P':collector","sources":["cmp-usage-collector"]},{"user":"'$P':ops","admin":true}]'
READERS='[{"user":"'$P':reaper","metrics":["llm_cost_usd"]},{"user":"'$P':analyst","metrics":["*"]}]'
CHART=$(mktemp -d)
cp -r "$ROOT/helm/showback" "$CHART/" && sed -i.bak 's/CHART_VERSION/0.0.0-e2e/g' "$CHART/showback/Chart.yaml" "$CHART/showback/values.yaml"
# tenantView on: the chart then lists its portal reader (every metric) and accepts its ServiceAccount token; only the Deployment env and the
# reader Secret are applied from this render. The showback namespace is created here.
KV=(--api-versions policies.kyverno.io/v1/GeneratingPolicy --api-versions policies.kyverno.io/v1/ValidatingPolicy --set tenantView.enabled=true)
render() { helm template sb "$CHART/showback" -n $NS "${KV[@]}" --set clickhouse.address=clickhouse.$NS.svc:9000 --set-json "auth.writers=$WRITERS" --set-json "auth.readers=$READERS" \
  --set clickhouse.username=showback_app --set clickhouse.password="$APP_PW" "$@"; }
render --show-only templates/serviceaccount.yaml | k -n $NS apply -f - >/dev/null
render --show-only templates/auth-delegator.yaml | k apply -f - >/dev/null && pass "chart's ServiceAccount + auth-delegator binding applied"
render --show-only templates/secret.yaml | k -n $NS apply -f - >/dev/null
render --show-only templates/deployment.yaml | k -n $NS apply -f - >/dev/null
render --show-only templates/service.yaml | k -n $NS apply -f - >/dev/null
k create ns krateo-showback >/dev/null
render --show-only templates/tenant-view-reader-endpoint.yaml | k apply -f - >/dev/null && pass "chart's portal reader ServiceAccount + service-account-token Secret applied"
k -n $NS patch deploy sb-showback --type=json -p '[
 {"op":"replace","path":"/spec/template/spec/containers/0/image","value":"busybox:1.37"},
 {"op":"add","path":"/spec/template/spec/containers/0/command","value":["/opt/showback/showback"]},
 {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts","value":[{"name":"bin","mountPath":"/opt/showback"}]},
 {"op":"add","path":"/spec/template/spec/volumes","value":[{"name":"bin","hostPath":{"path":"/opt/showback","type":"Directory"}}]},
 {"op":"add","path":"/spec/template/spec/securityContext/runAsUser","value":65532}]' >/dev/null
k -n $NS rollout status deploy/clickhouse --timeout=300s >/dev/null && pass "clickhouse up" || { fail "clickhouse"; diag; exit 1; }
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
caller collector collector; caller intruder intruder; caller ops ops; caller reaper reaper; caller analyst analyst
for p in collector intruder ops reaper analyst; do k -n $NS wait --for=condition=Ready pod/$p --timeout=300s >/dev/null || fail "pod $p"; done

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
# The harness reads ClickHouse as `admin` (there is no default user); the password stays in the pod.
CH() { k -n $NS exec deploy/clickhouse -- sh -c 'clickhouse-client --user admin --password "$ADMIN_PW" -q "$0"' "$1"; }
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

step "5b. the price dictionary prices with showback's own credentials (no default user exists)"
want "ops rerates after the price"      "$(post ops '/v1/admin/rerate?from=2026-01-01&to=2026-01-02' $TOK '')" 202
n=$(CH "SELECT count() FROM showback.showback_records FINAL WHERE resource_id = 'own1' AND rated = 1" 2>&1)
want "the usage is priced (dictGet works)" "$n" 1
n=$(CH "SELECT toString(round(cost, 6)) FROM showback.showback_records FINAL WHERE resource_id = 'own1'" 2>&1)
want "...at the loaded price"            "$n" 0.05
if k -n $NS exec deploy/clickhouse -- clickhouse-client -q 'SELECT 1' >/dev/null 2>&1; then fail "the default user is open"; else pass "the default user is closed"; fi

step "5c. raw usage sum (GET /v1/usage/sum)"
# llm_cost_usd has NO price: unpriced usage must still be counted.
recx() { printf '{"org":"o","tenant":"%s","blueprint":"b","resourceId":"%s","metric":"%s","quantity":%s,"unit":"usd","windowStart":"%s","windowEnd":"%s","source":"cmp-usage-collector"}' "$1" "$2" "$3" "$4" "$5" "$6"; }
H1=2026-01-01T00:00:00Z; H2=2026-01-01T01:00:00Z; H3=2026-01-01T02:00:00Z; H24=2026-01-01T23:00:00Z; D2=2026-01-02T00:00:00Z; D2E=2026-01-02T01:00:00Z
seed="[$(recx sumt s1 llm_cost_usd 0.25 $H1 $H2),$(recx sumt s2 llm_cost_usd 0.5 $H2 $H3),$(recx sumt s3 llm_cost_usd 1.25 $H24 $D2),$(recx sumt s4 llm_cost_usd 4 $D2 $D2E),$(recx other s5 llm_cost_usd 64 $H1 $H2),$(recx sumt s6 tokens 32 $H1 $H2)]"
want "seed usage (unpriced metric)"     "$(post collector /v1/usage $TOK "$seed")" 202
want "re-send one window (same record)" "$(post collector /v1/usage $TOK "[$(recx sumt s2 llm_cost_usd 0.5 $H2 $H3)]")" 202
SUMQ="$URL/v1/usage/sum?tenant=sumt&metric=llm_cost_usd&source=cmp-usage-collector&from=$H1&to=$D2"
get() { # get <pod> <url> [token-file]: body and status on the last line
  local hdr=""; [ -n "${3:-}" ] && hdr='-H "Authorization: Bearer $(cat '$3')"'
  k -n $NS exec "$1" -- sh -c "curl -s -w '\n%{http_code}' $hdr '$2'"; }
out=$(get reaper "$SUMQ" $TOK); code=${out##*$'\n'}; body=${out%$'\n'*}
want "the reader gets its metric"       "$code" 200
case "$body" in *'"quantity":2,'*'"records":3'*) pass "sum = 0.25 + 0.5 + 1.25 = 2 over 3 records (re-sent window once, unpriced counted, [from,to))";; *) fail "sum body: $body";; esac
n=$(CH "SELECT toString(sum(quantity)) FROM showback.usage_records FINAL WHERE tenant='sumt' AND metric='llm_cost_usd' AND window_start >= '2026-01-01 00:00:00' AND window_start < '2026-01-02 00:00:00'" 2>&1)
want "...equal to ClickHouse itself"    "$n" 2
want "the reader is denied another metric" "$(get reaper "$URL/v1/usage/sum?tenant=sumt&metric=tokens&from=$H1&to=$D2" $TOK | tail -1)" 403
want "no token on the sum"              "$(get reaper "$SUMQ" | tail -1)" 401
want "a writer is not a reader"         "$(get collector "$SUMQ" $TOK | tail -1)" 403
want "invalid range is 400"             "$(get reaper "$URL/v1/usage/sum?tenant=sumt&metric=llm_cost_usd&from=$D2&to=$H1" $TOK | tail -1)" 400

step "6. reads: one tenant needs no token, a read across tenants needs a reader of every metric"
PR=system:serviceaccount:krateo-showback:sb-showback-portal-reader
k -n $NS get deploy sb-showback -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="AUTH_READERS")].value}' | grep -q "$PR" && pass "the chart lists the portal reader in AUTH_READERS (metrics *)" || fail "AUTH_READERS lacks the portal reader"
# The portal reader's pod mounts the Secret the control plane fills in: the token is used by curl inside the pod and never printed.
k -n krateo-showback apply -f - >/dev/null <<'YAML'
apiVersion: v1
kind: Pod
metadata: {name: portal}
spec:
  containers:
    - name: c
      image: curlimages/curl:8.11.1
      command: ["sleep", "3600"]
      volumeMounts: [{name: rd, mountPath: /var/run/reader, readOnly: true}]
  volumes:
    - name: rd
      secret: {secretName: showback-endpoint-reader}
YAML
k -n krateo-showback wait --for=condition=Ready pod/portal --timeout=300s >/dev/null || fail "pod portal"
for _ in $(seq 1 60); do k -n krateo-showback exec portal -- test -s /var/run/reader/token 2>/dev/null && break; sleep 2; done
k -n krateo-showback exec portal -- test -s /var/run/reader/token && pass "the control plane filled the token into the Secret" || fail "no token in the reader Secret"
RTOK=/var/run/reader/token
rget() { # rget <token-file|none> <path>: body and status on the last line, from the portal pod
  local hdr=""; [ "$1" != none ] && hdr='-H "Authorization: Bearer $(cat '$1')"'
  k -n krateo-showback exec portal -- sh -c "curl -s -w '\n%{http_code}' $hdr '$URL$2'"; }
RNG="from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z"
for path in /v1/showback "/v1/showback?granularity=monthly" /v1/pricelists /v1/feeds "/v1/unattributed?$RNG" "/v1/showback?tenant="; do
  out=$(rget none "$path"); code=${out##*$'\n'}
  want "no token across tenants: $path" "$code" 401
  case "$out" in *"name exactly one tenant"*) pass "...the 401 says how to read without a token";; *) fail "401 body: $out";; esac
  want "valid token of a metric-limited reader: $path" "$(get reaper "$URL$path" $TOK | tail -1)" 403
  want "valid token of a writer: $path"        "$(get collector "$URL$path" $TOK | tail -1)" 403
  want "valid token of a stranger: $path"      "$(get intruder "$URL$path" $TOK | tail -1)" 403
  want "garbage token: $path"                  "$(k -n $NS exec reaper -- sh -c "curl -s -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer nope' '$URL$path'")" 401
  want "an all-metrics reader (projected token): $path" "$(get analyst "$URL$path" $TOK | tail -1)" 200
  want "the portal reader (Secret token): $path" "$(rget $RTOK "$path" | tail -1)" 200
done
for path in "/v1/showback?tenant=acme" "/v1/showback?tenant=acme&tagKey=composition_id" "/v1/feeds?tenant=acme" "/v1/unattributed?tenant=acme&$RNG" "/v1/resources?tenant=acme&type=composition" "/v1/resources?tenant=acme&composition_id=c1" "/v1/composition-items?tenant=acme&composition_id=c1&from=2026-01-01&to=2026-02-01"; do
  want "one tenant, no token: $path" "$(rget none "$path" | tail -1)" 200
done
for path in "/v1/showback?tenant=acme&tenant=globex" "/v1/feeds?tenant=acme&tenant=globex" "/v1/unattributed?tenant=acme&tenant=globex&$RNG"; do
  want "two tenants, no token: $path" "$(rget none "$path" | tail -1)" 400
  want "two tenants, even for the portal reader: $path" "$(rget $RTOK "$path" | tail -1)" 400
done
case "$(rget none "/v1/feeds?tenant=acme")" in *'"items":[]'*) pass "an empty feed list is an empty list";; *) fail "feeds body";; esac
# Planted controls: the portal reader's long-lived token is the API-server audience, accepted for that ONE user and nothing else.
want "the portal token is not a writer"   "$(k -n krateo-showback exec -i portal -- sh -c "curl -s -o /dev/null -w '%{http_code}' -X POST -H \"Authorization: Bearer \$(cat $RTOK)\" -H 'Content-Type: application/json' --data-binary @- '$URL/v1/usage'" <<<"[$(rec pr1 cmp-usage-collector)]")" 403
want "the portal reader may sum any metric (it lists *)" "$(rget $RTOK "/v1/usage/sum?tenant=sumt&metric=tokens&from=$H1&to=$D2" | tail -1)" 200
want "another ServiceAccount's API-audience token is refused (401)" "$(k -n $NS exec intruder -- sh -c "curl -s -o /dev/null -w '%{http_code}' -H \"Authorization: Bearer \$(cat $SATOK)\" '$URL/v1/showback'")" 401
want "the open ledger read is still the ledger reader's" "$(rget $RTOK "/v1/resources?tenant=acme&open=true" | tail -1)" 403
want "GET /healthz without a token" "$(k -n $NS exec collector -- curl -s -o /dev/null -w '%{http_code}' "$URL/healthz")" 200

step "7. the token never reaches the logs"
if k -n $NS logs deploy/sb-showback | grep -q 'eyJ'; then fail "a JWT-shaped string is in the showback log"; else pass "no token in the showback log"; fi

echo; echo "passed=$PASS failed=$FAIL"
[ "$FAIL" = 0 ]
