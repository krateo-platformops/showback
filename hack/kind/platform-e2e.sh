#!/usr/bin/env bash
# The optional platform pieces of the chart, end to end on a disposable kind cluster:
# tenantView + networkPolicy.ingress + priceList.load, all three on, installed with `helm install`
# of the local chart exactly as an installer would.
#
#   usage: KUBECONFIG=<disposable kind cluster> SNOWPLOW=<snowplow checkout> IMAGE=<loaded image> \
#          hack/kind/platform-e2e.sh
#
# Expects Kyverno installed with the RESTAction grants for its background and reports controllers
# (the workflow does it), and the showback image already loaded into the cluster. Proves:
#   - the tenant view generates the RESTAction per tenant, pinned to the tenant label;
#   - the guard denies and allows;
#   - the ingress admits each configured peer (default peers, an extra peer, the loader);
#   - a pod WITHOUT an admitted label times out (not 403), even with a real token;
#   - the loader loads a TEST price list, and a changed revision is a new Job, not a patched one.
# No credentials exist here: ClickHouse runs with its default user, and tokens are projected
# ServiceAccount tokens that never leave their pod.
set -uo pipefail
HERE="$(cd "$(dirname "$0")/../.." && pwd)"
: "${KUBECONFIG:?point KUBECONFIG at a disposable kind cluster}" "${SNOWPLOW:?snowplow checkout}" "${IMAGE:?showback image, e.g. showback:ci}"
S="$(mktemp -d)"; trap 'rm -rf "$S"' EXIT
k() { kubectl "$@"; }
FAILS=0
pass() { echo "PASS  $*"; }
fail() { echo "FAIL  $*"; FAILS=$((FAILS+1)); }
expect() { if [ "$1" = "$2" ]; then pass "$3"; else fail "$3 (got '$1', want '$2')"; fi; }
contains() { if grep -qF -- "$2" <<<"$1"; then pass "$3"; else fail "$3 (no '$2' in: $(head -c 300 <<<"$1"))"; fi; }
step() { echo; echo "== $* =="; }
abort() { echo "ABORT $*"; echo "$FAILS check(s) failed"; exit 1; }
waitFor() { local t=$1; shift; for _ in $(seq 1 "$t"); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done; return 1; }
ra_path() { k -n "$1" get restaction showback-tenant -o jsonpath='{.spec.api[0].path}' 2>/dev/null; }
NS=krateo-system
CH() { k -n $NS exec deploy/clickhouse -- clickhouse-client -q "$1"; }

step "0. Chart copy with a CI version"
cp -r "$HERE/helm/showback" "$S/showback"
sed -i.bak 's/CHART_VERSION/0.0.0-e2e/g' "$S/showback/Chart.yaml" "$S/showback/values.yaml"; rm -f "$S"/showback/*.bak
rm -rf "$S/showback/tests"

step "1. Prerequisites: RESTAction CRD, the Kyverno background controller restarted after it"
k apply --server-side -f "$SNOWPLOW/go/snowplow/crds/templates.krateo.io_restactions.yaml" >/dev/null && pass "RESTAction CRD installed" || abort "CRD"
# Kyverno maps the kinds it generates when the controller starts: restart it after the CRD exists.
k -n kyverno rollout restart deploy/kyverno-background-controller >/dev/null
k -n kyverno rollout status deploy/kyverno-background-controller --timeout=600s >/dev/null && pass "background controller restarted after the CRD"
expect "$(k auth can-i create restactions.templates.krateo.io -n default --as system:serviceaccount:kyverno:kyverno-background-controller 2>/dev/null)" yes "background controller may create RESTActions"
k create ns $NS >/dev/null 2>&1 || true

step "2. Tenants that exist BEFORE the chart is installed"
k create ns alice >/dev/null; k label ns alice krateo.io/tenant=true krateo.io/tenant-user=alice >/dev/null
k create ns tenant-bob >/dev/null; k label ns tenant-bob krateo.io/tenant=true krateo.io/tenant-user=bob >/dev/null
k create ns tenant-nouser >/dev/null; k label ns tenant-nouser krateo.io/tenant=true >/dev/null
k create ns extra-ns >/dev/null

step "3. ClickHouse, a TEST price list, and the chart with all three toggles on"
cat <<'YAML' | k apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata: {name: clickhouse, namespace: krateo-system}
spec:
  selector: {matchLabels: {app: clickhouse}}
  template:
    metadata: {labels: {app: clickhouse}}
    spec:
      containers:
        - name: clickhouse
          image: clickhouse/clickhouse-server:26.8-alpine
          env: [{name: CLICKHOUSE_SKIP_USER_SETUP, value: "1"}]
          ports: [{containerPort: 9000}, {containerPort: 8123}]
          readinessProbe: {httpGet: {path: /ping, port: 8123}, periodSeconds: 2, failureThreshold: 60}
---
apiVersion: v1
kind: Service
metadata: {name: clickhouse, namespace: krateo-system}
spec:
  selector: {app: clickhouse}
  ports: [{name: native, port: 9000}, {name: http, port: 8123}]
YAML
k -n $NS rollout status deploy/clickhouse --timeout=600s >/dev/null && pass "ClickHouse up" || abort "ClickHouse not up"
# Synthetic numbers: nothing here is a real price.
cat >"$S/pricelist.json" <<'JSON'
[
 {"priceListId":"e2e-test","blueprint":"e2e-blueprint","metric":"m.one","unit":"unit","unitPrice":1,"validFrom":"2026-01-01T00:00:00Z"},
 {"priceListId":"e2e-test","blueprint":"e2e-blueprint","metric":"m.two","unit":"unit","unitPrice":2,"validFrom":"2026-01-01T00:00:00Z"},
 {"priceListId":"e2e-test","blueprint":"e2e-blueprint","metric":"m.three","unit":"unit","unitPrice":3,"validFrom":"2026-01-01T00:00:00Z"}
]
JSON
k -n $NS create configmap e2e-pricelist --from-file=pricelist.json="$S/pricelist.json" >/dev/null
cat >"$S/values.yaml" <<YAML
image: {repository: ${IMAGE%%:*}, tag: "${IMAGE##*:}", pullPolicy: IfNotPresent}
clickhouse: {address: clickhouse.$NS.svc:9000}
auth:
  readers: [{user: "system:serviceaccount:$NS:trial-reaper", metrics: [llm_cost_usd]}]
networkPolicy:
  ingress:
    enabled: true
    extraPeers: [{namespace: extra-ns, podLabels: {app: extra}}]
tenantView: {enabled: true}
priceList:
  load: {enabled: true, configMapName: e2e-pricelist}
YAML
helm install showback "$S/showback" -n $NS -f "$S/values.yaml" --wait --timeout 10m >"$S/helm.log" 2>&1 \
  && pass "chart installed with tenantView, networkPolicy.ingress and priceList.load on" \
  || { cat "$S/helm.log"; k -n $NS logs deploy/showback --tail=30 2>&1; abort "helm install"; }
for p in generatingpolicy/showback-tenant-restaction validatingpolicy/showback-endpoint-guard; do
  waitFor 120 sh -c "kubectl get $p -o jsonpath='{.status.conditionStatus.ready}' | grep -qx true" \
    && pass "$p ready" || fail "$p not ready: $(k get $p -o jsonpath='{.status.conditionStatus}')"
done
expect "$(k -n krateo-showback get secret showback-endpoint -o jsonpath='{.data.server-url}' | base64 -d)" "http://showback.$NS.svc:8080" "endpoint Secret points at the Service"
expect "$(k get ns krateo-showback -o jsonpath='{.metadata.annotations.helm\.sh/resource-policy}')" keep "the namespace is kept on uninstall"

step "4. The loader loaded the TEST price list"
k -n $NS wait --for=condition=complete job -l app.kubernetes.io/instance=showback --timeout=300s >/dev/null \
  && pass "loader Job completed under the network policy and as an admin writer" \
  || fail "loader Job: $(k -n $NS logs -l app.kubernetes.io/name=showback-pricelist-loader --tail=5 2>&1)"
JOB1=$(k -n $NS get job -o name | grep pricelist-loader)
contains "$(k -n $NS logs "$JOB1" 2>&1)" '"upserted":3' "showback upserted the 3 test periods"
expect "$(CH 'SELECT count() FROM showback.price_list FINAL')" 3 "3 periods stored"
# A changed revision is a NEW Job (a Job's pod template is immutable and is never patched); the old one is pruned.
helm upgrade showback "$S/showback" -n $NS -f "$S/values.yaml" --set-string priceList.load.revision=2 --wait --timeout 10m >"$S/up.log" 2>&1 && pass "helm upgrade with a new revision" || { cat "$S/up.log"; fail "upgrade"; }
waitFor 60 sh -c "[ \$(kubectl -n $NS get job -o name | grep -c pricelist-loader) = 1 ] && ! kubectl -n $NS get job -o name | grep -qx \"$JOB1\""
JOB2=$(k -n $NS get job -o name | grep pricelist-loader)
[ -n "$JOB2" ] && [ "$JOB1" != "$JOB2" ] && pass "the loader is a new Job ($JOB2), the old one is gone" || fail "Job did not change: '$JOB1' -> '$JOB2'"
k -n $NS wait --for=condition=complete "$JOB2" --timeout=300s >/dev/null && pass "the new Job completed" || fail "new Job: $(k -n $NS logs "$JOB2" 2>&1 | tail -3)"
expect "$(CH 'SELECT count() FROM showback.price_list FINAL')" 3 "re-posting leaves the same 3 periods"
helm upgrade showback "$S/showback" -n $NS -f "$S/values.yaml" --set-string priceList.load.revision=2 --wait --timeout 10m >/dev/null 2>&1
expect "$(k -n $NS get job -o name | grep pricelist-loader)" "$JOB2" "an unchanged spec keeps the same Job"

step "5. RESTAction generated per tenant, pinned to the tenant LABEL"
waitFor 120 sh -c "kubectl -n alice get restaction showback-tenant"
contains "$(ra_path alice)" '"/v1/showback?tenant=alice"' "alice: pinned to tenant=alice (existing tenant)"
waitFor 60 sh -c "kubectl -n tenant-bob get restaction showback-tenant"
contains "$(ra_path tenant-bob)" '"/v1/showback?tenant=bob"' "tenant-bob: pinned to bob, from the label, not the namespace name"
expect "$(k -n alice get restaction showback-tenant -o jsonpath='{.spec.api[0].endpointRef.namespace}/{.spec.api[0].endpointRef.name}')" "krateo-showback/showback-endpoint" "endpointRef is krateo-showback/showback-endpoint"
sleep 10; expect "$(k -n tenant-nouser get restactions -o name 2>/dev/null)" "" "no RESTAction where the tenant-user label is missing"
k create ns tenant-carol >/dev/null; k label ns tenant-carol krateo.io/tenant=true krateo.io/tenant-user=carol >/dev/null
waitFor 60 sh -c "kubectl -n tenant-carol get restaction showback-tenant"
contains "$(ra_path tenant-carol)" '"/v1/showback?tenant=carol"' "a tenant created AFTER the chart gets its RESTAction"
ALICE_PATH=$(ra_path alice)
rendered=$(echo '{"granularity":"daily&tenant=bob","from":"x#y"}' | jq -r "$(sed 's/^\${ //; s/ }$//' <<<"$ALICE_PATH")")
expect "$(python3 -I -c 'import sys,urllib.parse as u;print(u.parse_qs(u.urlsplit(sys.argv[1]).query)["tenant"])' "$rendered")" "['alice']" "extras cannot add a tenant parameter (rendered: $rendered)"
k -n alice delete restaction showback-tenant >/dev/null
waitFor 90 sh -c "kubectl -n alice get restaction showback-tenant" && pass "deleted by an admin, regenerated (synchronize)" || fail "not regenerated"

step "6. The guard, as cluster-admin"
probe() { cat <<EOF2
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata: {name: $2, namespace: $1}
spec:
  api:
    - name: showback
      verb: ${4:-GET}
      endpointRef: {name: '${5:-showback-endpoint}', namespace: krateo-showback}
      path: '$3'
EOF2
}
deny() { local out; out=$(probe "$@" | k apply -f - 2>&1); contains "$out" "denied" "denied: $1/$2 ${4:-GET} ${5:-showback-endpoint} $(head -c 60 <<<"$3")"; }
allow() { local out; out=$(probe "$@" | k apply -f - 2>&1) && pass "allowed: $1/$2 $(head -c 60 <<<"$3")" || fail "refused $1/$2: $out"; }
out=$(k -n alice patch restaction showback-tenant --type=json -p '[{"op":"replace","path":"/spec/api/0/path","value":"/v1/showback?tenant=bob"}]' 2>&1)
contains "$out" "denied" "re-pinning alice's showback-tenant to bob is denied"
deny alice my-costs "$ALICE_PATH"
deny alice showback-tenant-2 '/v1/showback'
deny krateo-system all-costs '/v1/showback?granularity=monthly'
deny default all-costs '/v1/showback?granularity=monthly'
deny krateo-showback rerate '/v1/admin/rerate?from=2026-01-01&to=2026-02-01' POST
deny krateo-showback templated '/v1/showback' GET '${ .name }'
allow krateo-showback platform-monthly '/v1/showback?granularity=monthly'
k -n krateo-showback delete restaction platform-monthly >/dev/null 2>&1
out=$(cat <<'EOF2' | k apply -f - 2>&1
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata: {name: unrelated, namespace: alice}
spec:
  api:
    - name: other
      path: /api/v1/namespaces/alice/configmaps
EOF2
) && pass "a RESTAction that does not reach showback is untouched by the guard" || fail "unrelated RESTAction refused: $out"
k -n alice delete restaction unrelated >/dev/null 2>&1

step "7. Who can reach the showback API"
SB=http://showback.$NS.svc:8080
q() { # q NAMESPACE LABELS_JSON CURL_ARGS...: one curl from a throwaway pod; a pod with the projected token sends it
  local ns=$1 lbl=$2 p="q-$RANDOM" ovr
  ovr=$(jq -nc --arg p "$p" --arg sa "${QSA:-default}" --argjson l "$lbl" '{metadata:{labels:$l},spec:{serviceAccountName:$sa,
    containers:[{name:$p,image:"curlimages/curl:8.11.1",volumeMounts:[{name:"showback-token",mountPath:"/var/run/showback",readOnly:true}]}],
    volumes:[{name:"showback-token",projected:{sources:[{serviceAccountToken:{audience:"showback",expirationSeconds:3600,path:"token"}}]}}]}}')
  k -n "$ns" run "$p" --restart=Never --image=curlimages/curl:8.11.1 --overrides="$ovr" --override-type=strategic -- \
    sh -c 'if [ -r /var/run/showback/token ]; then set -- -H "Authorization: Bearer $(cat /var/run/showback/token)" "$@"; fi; curl -sS --max-time 10 "$@" 2>&1; true' curl "${@:3}" >/dev/null
  k -n "$ns" wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$p" --timeout=180s >/dev/null
  k -n "$ns" logs "$p"; k -n "$ns" delete pod "$p" --wait=false >/dev/null; }
health() { q "$1" "$2" "$SB/healthz" -o /dev/null -w '%{http_code}'; }
k -n $NS create serviceaccount trial-reaper >/dev/null 2>&1 || true
expect "$(health $NS '{"app.kubernetes.io/name":"snowplow"}')" 200 "peer snowplow (krateo-system) reaches showback"
expect "$(health $NS '{"app.kubernetes.io/name":"cmp-usage-collector","app.kubernetes.io/component":"collector"}')" 200 "peer cmp-usage-collector collector reaches showback"
expect "$(health $NS '{"app.kubernetes.io/name":"cmp-usage-collector","app.kubernetes.io/component":"host-meter"}')" 200 "peer host meter reaches showback"
expect "$(health $NS '{"app":"trial-reaper"}')" 200 "peer trial-reaper reaches showback"
expect "$(health $NS '{"app.kubernetes.io/name":"krateo-llm-usage-writer","app.kubernetes.io/component":"llm-usage-writer"}')" 200 "peer llm usage writer reaches showback"
expect "$(health extra-ns '{"app":"extra"}')" 200 "an extraPeers peer (extra-ns, app=extra) reaches showback"
expect "$(health $NS '{"app.kubernetes.io/name":"showback-pricelist-loader"}')" 200 "the chart's own loader label (release namespace) reaches showback"
out=$(q $NS '{}' "$SB/healthz"); contains "$out" "timed out" "an unlabelled pod in krateo-system times out"
out=$(q $NS '{"app.kubernetes.io/name":"cmp-usage-collector"}' "$SB/healthz"); contains "$out" "timed out" "a pod with only half of the collector's labels times out"
out=$(q alice '{}' "$SB/v1/showback?granularity=daily"); contains "$out" "timed out" "a pod in a tenant namespace times out"
out=$(q alice '{"app.kubernetes.io/name":"snowplow"}' "$SB/healthz"); contains "$out" "timed out" "a tenant pod carrying snowplow's label times out (namespace AND label)"
out=$(q extra-ns '{"app":"other"}' "$SB/healthz"); contains "$out" "timed out" "a pod in the extra peer's namespace without its label times out"
# The network, not the token, decides: a real token of a listed reader, from a pod WITHOUT an admitted label.
out=$(QSA=trial-reaper q $NS '{}' -w '\n%{http_code}' "$SB/v1/usage/sum?tenant=alice&metric=llm_cost_usd&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z")
echo "unlabelled pod with trial-reaper's token: $(tr '\n' ' ' <<<"$out")"
contains "$out" "timed out" "a pod with a reader's token but no admitted label times out (not a 403)"
case "$out" in *403*|*401*|*'"quantity"'*) fail "...it got an HTTP answer from showback";; *) pass "...and got no answer from showback at all";; esac

echo; [ "$FAILS" -gt 0 ] && { echo "$FAILS check(s) failed"; exit 1; }; echo "platform pieces proven on kind"
