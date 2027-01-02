#!/usr/bin/env bash
# The optional platform pieces of the chart, end to end on a disposable kind cluster:
# tenantView + networkPolicy.ingress + priceList.load, all three on, installed with `helm install`
# of the local chart exactly as an installer would.
#
#   usage: KUBECONFIG=<disposable kind cluster> SNOWPLOW=<snowplow checkout> IMAGE=<loaded image> \
#          hack/kind/platform-e2e.sh
#
# Expects stock Kyverno (the chart ships the grants its controllers need, rbac.aggregateToKyverno)
# and the showback image already loaded into the cluster. Proves:
#   - the tenant view generates the RESTAction per tenant, pinned to the tenant label;
#   - the portal page: every tenant namespace (existing, or created after the install) gets the page objects and a namespaced
#     Role and RoleBinding for its user, field for field what the static path renders; namespaces that are not tenants get none;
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
# The portal page: the widget CRDs at the chart's floor. The grants Kyverno's controllers need come from the chart itself
# (rbac.aggregateToKyverno, default on); Kyverno here has only its stock grants.
FLOOR=$(sed -n 's/^ *krateo.io\/requires-frontend-crd: *"*>= *\([0-9.]*\).*/\1/p' "$HERE/helm/showback/Chart.yaml" | head -1)
[ -n "$FLOOR" ] || abort "no frontend-crd floor in Chart.yaml"
helm pull oci://ghcr.io/krateo-platformops/charts/frontend-crds --version "$FLOOR" --untar -d "$S/fc" >/dev/null 2>&1 \
  && helm template f "$S/fc/frontend-crds" | k apply --server-side -f - >/dev/null && pass "frontend-crds $FLOOR installed" || abort "frontend-crds $FLOOR"
# Kyverno maps the kinds it generates when the controller starts: restart it after the CRD exists.
k -n kyverno rollout restart deploy/kyverno-background-controller >/dev/null
k -n kyverno rollout status deploy/kyverno-background-controller --timeout=600s >/dev/null && pass "background controller restarted after the CRD"
expect "$(k auth can-i create restactions.templates.krateo.io -n default --as system:serviceaccount:kyverno:kyverno-background-controller 2>/dev/null)" no "before the chart: the background controller may NOT create RESTActions (stock Kyverno)"
k create ns $NS >/dev/null 2>&1 || true

step "2. Tenants that exist BEFORE the chart is installed"
k create ns alice >/dev/null; k label ns alice krateo.io/tenant=true krateo.io/tenant-user=alice >/dev/null
k create ns tenant-bob >/dev/null; k label ns tenant-bob krateo.io/tenant=true krateo.io/tenant-user=bob >/dev/null
k create ns tenant-nouser >/dev/null; k label ns tenant-nouser krateo.io/tenant=true >/dev/null
k create ns extra-ns >/dev/null
# Planted controls for the page: not tenants, so none of them may get the page.
k create ns plain-ns >/dev/null
k create ns tenant-useronly >/dev/null; k label ns tenant-useronly krateo.io/tenant-user=mallory >/dev/null
k create ns tenant-falsy >/dev/null; k label ns tenant-falsy krateo.io/tenant=false krateo.io/tenant-user=eve >/dev/null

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
          image: mirror.gcr.io/clickhouse/clickhouse-server:26.11.25.11-alpine@sha256:a0e767d4da1247655e5a57ff43aa0b98744e5b71ee1d42847bd4984943458f81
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
# A test signing key, generated here: showback verifies the requester's JWT against its public half (auth.jwt.publicKey). Never a real issuer's key.
openssl genrsa -out "$S/jwt.key" 2048 2>/dev/null; openssl rsa -in "$S/jwt.key" -pubout -out "$S/jwt.pub" 2>/dev/null
cat >"$S/values.yaml" <<YAML
image: {repository: ${IMAGE%%:*}, tag: "${IMAGE##*:}", pullPolicy: IfNotPresent}
clickhouse: {address: clickhouse.$NS.svc:9000}
auth:
  readers: [{user: "system:serviceaccount:$NS:trial-reaper", metrics: [llm_cost_usd]}]
  writers: [{user: "system:serviceaccount:$NS:child-reader", sources: [host-meter]}]
  adminGroups: [platform-admins]
  jwt:
    issuer: krateo.io
    publicKey: |
$(sed 's/^/      /' "$S/jwt.pub")
networkPolicy:
  ingress:
    enabled: true
    extraPeers: [{namespace: extra-ns, podLabels: {app: extra}}]
tenantView: {enabled: true}
portal: {enabled: true}
priceList:
  load: {enabled: true, configMapName: e2e-pricelist}
YAML
helm install showback "$S/showback" -n $NS -f "$S/values.yaml" --wait --timeout 10m >"$S/helm.log" 2>&1 \
  && pass "chart installed with tenantView, networkPolicy.ingress and priceList.load on" \
  || { cat "$S/helm.log"; k -n $NS logs deploy/showback --tail=30 2>&1; abort "helm install"; }
for p in generatingpolicy/showback-tenant-restaction generatingpolicy/showback-tenant-page generatingpolicy/showback-tenant-page-access validatingpolicy/showback-endpoint-guard; do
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

expect "$(k auth can-i create restactions.templates.krateo.io -n default --as system:serviceaccount:kyverno:kyverno-background-controller 2>/dev/null)" yes "the chart's ClusterRole lets the background controller create RESTActions"
expect "$(k auth can-i create flexes.widgets.templates.krateo.io -n default --as system:serviceaccount:kyverno:kyverno-background-controller 2>/dev/null)" yes "...and the page widgets"
expect "$(k auth can-i create roles.rbac.authorization.k8s.io -n default --as system:serviceaccount:kyverno:kyverno-background-controller 2>/dev/null)" yes "...and Roles"
expect "$(k get clusterrolebindings -o json | jq '[.items[] | select(.roleRef.name | test("showback-kyverno"))] | length')" 0 "the chart's Kyverno ClusterRoles are bound to nobody (Kyverno aggregates them)"

step "5b. The tenant page, generated into every tenant namespace"
PAGE_KINDS=$(for r in flexes pageheaders selects paragraphs rows cards statistics barcharts tables results; do printf "%s.widgets.templates.krateo.io," $r; done); PAGE_KINDS=${PAGE_KINDS%,}
page_objs() { k -n "$1" get "$PAGE_KINDS" -o name 2>/dev/null | wc -l | tr -d ' '; k -n "$1" get role,rolebinding -o name 2>/dev/null | grep -c showback-page-access; }
page_count() { echo "$(page_objs "$1" | head -1)+$(page_objs "$1" | tail -1)"; }
# 15 widgets, a Role and a RoleBinding.
for t in alice tenant-bob; do waitFor 120 sh -c "[ \"\$(kubectl -n $t get $PAGE_KINDS -o name | wc -l)\" -eq 15 ] && kubectl -n $t get rolebinding showback-page-access" && pass "$t: the 15 page widgets exist (tenant existed before the chart)" || fail "$t: page widgets: $(page_count $t)"; done
expect "$(k -n alice get rolebinding showback-page-access -o jsonpath='{.subjects[0].kind}/{.subjects[0].name}')" "User/alice" "alice: bound to the user of the tenant-user label"
expect "$(k -n tenant-bob get rolebinding showback-page-access -o jsonpath='{.subjects[0].kind}/{.subjects[0].name}')" "User/bob" "tenant-bob: bound to bob, from the label, not the namespace name"
expect "$(k -n alice get role showback-page-access -o jsonpath='{.rules[-1:].resourceNames}')" '["showback-tenant"]' "the Role reads the one RESTAction, showback-tenant"
expect "$(k get clusterrolebindings,clusterroles -o name | grep -c showback-page-access)" 0 "never a ClusterRole"
expect "$(k -n alice get flex page-showback -o jsonpath='{.spec.apiRef.namespace}/{.spec.apiRef.name}')" "alice/showback-tenant" "the page is bound to alice's showback-tenant"
# Planted controls: a namespace that is not a tenant gets nothing.
sleep 15
for n in tenant-nouser plain-ns tenant-useronly tenant-falsy; do expect "$(page_count $n)" "0+0" "$n (not a tenant): no page object, no Role"; done
k create ns tenant-dave >/dev/null; k label ns tenant-dave krateo.io/tenant=true krateo.io/tenant-user=dave >/dev/null
waitFor 90 sh -c "[ \"\$(kubectl -n tenant-dave get $PAGE_KINDS -o name | wc -l)\" -eq 15 ] && kubectl -n tenant-dave get rolebinding showback-page-access" && pass "a tenant created AFTER the chart gets the page, with no values edit" || fail "tenant-dave: $(page_count tenant-dave)"
expect "$(k -n tenant-dave get rolebinding showback-page-access -o jsonpath='{.subjects[0].name}')" dave "tenant-dave: bound to dave"
# A namespace labelled AFTER it was created (the controls above, now made tenants) is picked up too.
k label ns plain-ns krateo.io/tenant=true krateo.io/tenant-user=pat >/dev/null
waitFor 90 sh -c "[ \"\$(kubectl -n plain-ns get $PAGE_KINDS -o name | wc -l)\" -eq 15 ] && kubectl -n plain-ns get rolebinding showback-page-access" && pass "a namespace labelled later gets the page" || fail "plain-ns: $(page_count plain-ns)"
# The objects are what the static path renders: same object bodies (labels and annotations that Kyverno adds are not compared).
helm template t "$S/showback" -n $NS --set clickhouse.address=clickhouse.$NS.svc:9000 --api-versions policies.kyverno.io/v1/GeneratingPolicy --api-versions policies.kyverno.io/v1/ValidatingPolicy \
  --set tenantView.enabled=true --set portal.enabled=true --set 'portal.tenant.namespaces={alice}' --set portal.tenant.users.alice=alice -s templates/portal/page-tenant.yaml >"$S/static.yaml"
same=0; diffs=0
while read -r o; do
  kind=$(jq -r .kind <<<"$o"); name=$(jq -r .metadata.name <<<"$o")
  case "$kind" in Role|RoleBinding) res=$(tr 'A-Z' 'a-z' <<<"$kind").rbac.authorization.k8s.io;; *) res=$(tr 'A-Z' 'a-z' <<<"$kind").widgets.templates.krateo.io;; esac
  want=$(jq -S -c '{spec,rules,subjects,roleRef,k:((.metadata.annotations//{})|with_entries(select(.key|startswith("krateo.io/"))))}' <<<"$o")
  got=$(k -n alice get "$res" "$name" -o json | jq -S -c '{spec,rules,subjects,roleRef,k:((.metadata.annotations//{})|with_entries(select(.key|startswith("krateo.io/"))))}')
  if [ "$want" = "$got" ]; then same=$((same+1)); else diffs=$((diffs+1)); echo "DIFF $kind/$name"; diff <(jq -S . <<<"$want") <(jq -S . <<<"$got") | head -8; fi
done < <(k create --dry-run=client -f "$S/static.yaml" -o json | jq -c '(.items // [.])[]')
expect "$same/$diffs" "17/0" "all 17 generated objects of alice equal the static render (spec, rules, subjects, roleRef, krateo.io annotations)"
# The widgets are not synchronized: a deleted one stays away until Kyverno's next pass (one hour by default) or until its namespace changes.
k -n alice delete table.widgets.templates.krateo.io showback-usage >/dev/null
sleep 20
k -n alice get table.widgets.templates.krateo.io showback-usage >/dev/null 2>&1 && fail "a deleted widget came back at once: the widgets are synchronized again" || pass "a deleted widget does not come back at once (synchronize is off for the widgets)"
k annotate ns alice showback.e2e/touch=1 --overwrite >/dev/null
waitFor 90 sh -c "kubectl -n alice get table.widgets.templates.krateo.io showback-usage" && pass "...and is put back when the policy runs for its namespace" || fail "widget not regenerated"
# The Role and the RoleBinding are synchronized: an edit is put back at once.
k -n alice patch rolebinding showback-page-access --type=json -p '[{"op":"replace","path":"/subjects/0/name","value":"mallory"}]' >/dev/null
waitFor 90 sh -c "[ \"\$(kubectl -n alice get rolebinding showback-page-access -o jsonpath='{.subjects[0].name}')\" = alice ]" && pass "a RoleBinding edited to another user is put back to the label's user" || fail "RoleBinding stayed: $(k -n alice get rolebinding showback-page-access -o jsonpath='{.subjects[0].name}')"
# The page leaves with the namespace.
k delete ns tenant-dave --wait=true --timeout=120s >/dev/null && pass "tenant-dave deleted with its page" || fail "tenant-dave not deleted"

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
    containers:[{name:$p,image:"mirror.gcr.io/curlimages/curl:8.24.0@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c",volumeMounts:[{name:"showback-token",mountPath:"/var/run/showback",readOnly:true}]}],
    volumes:[{name:"showback-token",projected:{sources:[{serviceAccountToken:{audience:"showback",expirationSeconds:3600,path:"token"}}]}}]}}')
  k -n "$ns" run "$p" --restart=Never --image=mirror.gcr.io/curlimages/curl:8.24.0@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c --overrides="$ovr" --override-type=strategic -- \
    sh -c 'if [ -r /var/run/showback/token ]; then set -- -H "Authorization: Bearer $(cat /var/run/showback/token)" "$@"; fi; curl -sS --max-time 10 "$@" 2>&1; true' curl "${@:3}" >/dev/null
  k -n "$ns" wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$p" --timeout=180s >/dev/null
  k -n "$ns" logs "$p"; k -n "$ns" delete pod "$p" --wait=false >/dev/null; }
health() { q "$1" "$2" "$SB/healthz" -o /dev/null -w '%{http_code}'; }
k -n $NS create serviceaccount trial-reaper >/dev/null 2>&1 || true
expect "$(health $NS '{"app.kubernetes.io/name":"snowplow"}')" 200 "peer snowplow (krateo-system) reaches showback"
expect "$(health $NS '{"app.kubernetes.io/name":"cmp-usage-collector","app.kubernetes.io/component":"collector"}')" 200 "peer cmp-usage-collector collector reaches showback"
expect "$(health $NS '{"app.kubernetes.io/name":"cmp-usage-collector","app.kubernetes.io/component":"host-meter"}')" 200 "peer host meter reaches showback"
# The child-reader posts a row: admitted by default, and the row is stored. The same pod with another component label can't connect, whatever token it has.
k -n $NS create serviceaccount child-reader >/dev/null 2>&1 || true
CR='{"app.kubernetes.io/name":"cmp-usage-collector","app.kubernetes.io/component":"child-reader"}'
post() { QSA=child-reader q $NS "$1" -X POST -H 'Content-Type: application/json' -w '\n%{http_code}' "$SB/v1/usage" \
  -d "{\"source\":\"host-meter\",\"org\":\"e2e-org\",\"tenant\":\"$2\",\"blueprint\":\"e2e-blueprint\",\"metric\":\"m.one\",\"quantity\":1,\"unit\":\"unit\",\"windowStart\":\"2026-01-01T00:00:00Z\",\"windowEnd\":\"2026-01-01T01:00:00Z\"}"; }
stored() { CH "SELECT count() FROM showback.usage_records FINAL WHERE tenant = '$1'"; }
expect "$(post "$CR" peer-default | tail -1)" 202 "peer child-reader posts a usage row with the default peers"
expect "$(stored peer-default)" 1 "...and the row is stored"
contains "$(post '{"app.kubernetes.io/name":"cmp-usage-collector","app.kubernetes.io/component":"other"}' peer-other)" "timed out" "the same token from a pod with another component label times out"
expect "$(stored peer-other)" 0 "...and nothing is stored"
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

step "7b. The child-reader's entry in extraPeers as well, and the list without it"
ENTRY="{\"namespace\":\"$NS\",\"podLabels\":$CR}"
peers() { k -n $NS get networkpolicy showback-api-ingress -o json | jq --argjson l "$CR" '[.spec.ingress[0].from[] | select(.podSelector.matchLabels == $l)] | length'; }
up() { helm upgrade showback "$S/showback" -n $NS -f "$S/values.yaml" --set-string priceList.load.revision=2 --set-json "$1" --wait --timeout 10m >"$S/up7.log" 2>&1 || { cat "$S/up7.log"; fail "upgrade ($1)"; }; sleep 10; }
up "networkPolicy.ingress.extraPeers=[$ENTRY]"
expect "$(peers)" 2 "the entry stands twice in the rule"
expect "$(post "$CR" peer-twice | tail -1)" 202 "...and the child-reader posts as before"
# Planted control: the default list without the entry. Without it the calls end in a timeout, so the two rows above are the entry's work.
OLD=$(k -n $NS get networkpolicy showback-api-ingress -o json | jq -c --argjson l "$CR" '[.spec.ingress[0].from[] | select(.podSelector.matchLabels != $l) | {namespace: .namespaceSelector.matchLabels["kubernetes.io/metadata.name"], podLabels: .podSelector.matchLabels}]')
up "networkPolicy.ingress.peers=$OLD"
expect "$(peers)" 0 "control: the entry is out of the rule"
contains "$(post "$CR" peer-none)" "timed out" "control: without the entry the child-reader times out"

step "8. Planted control: without the chart's grants nothing is generated"
helm upgrade showback "$S/showback" -n $NS -f "$S/values.yaml" --set-string priceList.load.revision=2 --set rbac.aggregateToKyverno=false --wait --timeout 10m >"$S/up2.log" 2>&1 && pass "helm upgrade with rbac.aggregateToKyverno=false" || { cat "$S/up2.log"; fail "upgrade"; }
expect "$(k get clusterroles -o name | grep -c showback-kyverno)" 0 "the chart's Kyverno ClusterRoles are gone"
waitFor 60 sh -c "[ \"\$(kubectl auth can-i create flexes.widgets.templates.krateo.io -n default --as system:serviceaccount:kyverno:kyverno-background-controller)\" = no ]" && pass "the background controller can no longer create widgets" || fail "controller still holds the grant"
k create ns tenant-erin >/dev/null; k label ns tenant-erin krateo.io/tenant=true krateo.io/tenant-user=erin >/dev/null
sleep 45
expect "$(page_count tenant-erin)" "0+0" "tenant-erin: no page without the grants (generation is refused)"
expect "$(k -n tenant-erin get restactions.templates.krateo.io -o name 2>/dev/null)" "" "tenant-erin: no RESTAction either"
helm upgrade showback "$S/showback" -n $NS -f "$S/values.yaml" --set-string priceList.load.revision=2 --wait --timeout 10m >/dev/null 2>&1 && pass "grants restored" || fail "restore upgrade"
# Kyverno does not retry a generation it was refused: the namespace is updated (any change) to trigger it again.
waitFor 60 sh -c "[ \"\$(kubectl auth can-i create flexes.widgets.templates.krateo.io -n default --as system:serviceaccount:kyverno:kyverno-background-controller)\" = yes ]"
k annotate ns tenant-erin showback.e2e/retrigger=1 --overwrite >/dev/null
waitFor 120 sh -c "[ \"\$(kubectl -n tenant-erin get $PAGE_KINDS -o name | wc -l)\" -eq 15 ] && kubectl -n tenant-erin get rolebinding showback-page-access" && pass "with the grants back, tenant-erin gets its page (so the refusal was the grants)" || fail "tenant-erin: $(page_count tenant-erin)"

step "9. Composition showback: the CRDs, the controllers, the Charge policies"
helm upgrade showback "$S/showback" -n $NS -f "$S/values.yaml" --set-string priceList.load.revision=2 \
  --set compositionShowback.enabled=true --set compositionShowback.charges.policies.enabled=true --set compositionShowback.alert.enabled=false \
  --set portal.composition.enabled=true --set compositionShowback.budgets.enabled=true --wait --timeout 10m >"$S/up3.log" 2>&1 \
  && pass "helm upgrade with compositionShowback and its Charge policies on" || { cat "$S/up3.log"; abort "upgrade with compositionShowback"; }
for c in meterdefinitions pricelists charges budgets; do k wait --for=condition=established "crd/$c.showback.krateo.io" --timeout=60s >/dev/null && pass "CRD $c established" || fail "CRD $c"; done
expect "$(k get crd charges.showback.krateo.io -o jsonpath='{.metadata.annotations.helm\.sh/resource-policy}')" keep "the CRDs are kept on uninstall"
# Kyverno maps the kinds it matches when its controllers start: restart them now that the CRDs exist.
k -n kyverno rollout restart deploy/kyverno-admission-controller deploy/kyverno-background-controller >/dev/null
for d in kyverno-admission-controller kyverno-background-controller; do k -n kyverno rollout status "deployment/$d" --timeout=300s >/dev/null; done
for p in mutatingpolicy/showback-charge-created-by validatingpolicy/showback-charge-admin-only generatingpolicy/showback-tenant-charges; do
  waitFor 180 sh -c "kubectl get $p -o jsonpath='{.status.conditionStatus.ready}' | grep -qx true" \
    && pass "$p ready" || fail "$p not ready: $(k get $p -o jsonpath='{.status.conditionStatus}')"
done
k -n $NS rollout status deploy/showback --timeout=300s >/dev/null && pass "showback runs its controllers"
contains "$(k -n $NS logs deploy/showback 2>&1)" "showback controllers running" "the controllers started"

# The tenant reads its own Charges and nothing else.
waitFor 120 sh -c "kubectl -n alice get rolebinding showback-charges-reader"
expect "$(k auth can-i list charges.showback.krateo.io -n alice --as alice 2>/dev/null)" yes "alice lists Charges in her own namespace"
expect "$(k auth can-i get charges.showback.krateo.io -n alice --as alice 2>/dev/null)" yes "alice gets a Charge in her own namespace"
expect "$(k auth can-i list charges.showback.krateo.io -n tenant-bob --as alice 2>/dev/null)" no "alice does not list bob's Charges"
for v in create update patch delete; do expect "$(k auth can-i $v charges.showback.krateo.io -n alice --as alice 2>/dev/null)" no "alice cannot $v a Charge"; done
expect "$(k get clusterrolebindings,clusterroles -o name | grep -c showback-charges-reader)" 0 "never a ClusterRole for the tenant read"

# Who writes a Charge: admins only. ops-user has the RBAC of an admin but is not in an admin group: the policy refuses it.
k create clusterrolebinding e2e-ops --clusterrole=showback-admin --user=ops-user >/dev/null
YESTERDAY=$(date -u -d yesterday +%F)
charge() { cat <<EOF2
apiVersion: showback.krateo.io/v1alpha1
kind: Charge
metadata:
  name: $2
  namespace: $1
  annotations: {showback.krateo.io/created-by: forged}
spec:
  description: E2E support fee
  type: Recurring
  amount: "744"
  currency: USD
  per: month
  validFrom: "$YESTERDAY"
  reason: e2e
EOF2
}
# Kyverno's webhooks answer only once its admission controller has settled after the restart: wait for a dry-run create to be served.
waitFor 180 sh -c "kubectl apply --dry-run=server --as boss --as-group admins -f - >/dev/null 2>&1 <<'EOF3'
apiVersion: showback.krateo.io/v1alpha1
kind: Charge
metadata: {name: probe, namespace: alice}
spec: {description: probe, type: OneOff, amount: '1', currency: USD, validFrom: '2026-01-01', reason: probe}
EOF3" && pass "the Charge admission webhooks answer" || fail "the Charge admission webhooks do not answer"
out=$(charge alice support | k apply --as ops-user -f - 2>&1); contains "$out" "Only platform admins" "a non-admin with RBAC is refused by the policy"
out=$(charge alice support | k apply --as alice -f - 2>&1); contains "$out" "forbidden" "a tenant is refused (RBAC)"
out=$(charge alice support | k apply --as boss --as-group admins -f - 2>&1) && pass "an admin creates a Charge in a tenant namespace" || fail "admin create: $out"
expect "$(k -n alice get charge support -o jsonpath='{.metadata.annotations.showback\.krateo\.io/created-by}')" boss "created-by is stamped from the request, over the typed value"
out=$(k -n alice annotate charge support showback.krateo.io/created-by=other --overwrite --as boss2 --as-group admins 2>&1); contains "$out" "cannot be changed" "created-by cannot be changed after creation"
k -n alice patch charge support --type=merge -p '{"spec":{"amount":"1488"}}' --as boss2 --as-group admins >/dev/null && pass "another admin edits the amount" || fail "admin edit"
expect "$(k -n alice get charge support -o jsonpath='{.metadata.annotations.showback\.krateo\.io/created-by}')" boss "the creator is still the first admin"
out=$(k -n alice delete charge support --as ops-user 2>&1); contains "$out" "Only platform admins" "a non-admin cannot delete a Charge"
expect "$(k -n alice get charge support -o jsonpath='{.metadata.annotations.showback\.krateo\.io/created-by}')" boss "(still there)"

# The controller bills it: usage rows (source charge) rated at 1 per unit, and the status says how far.
waitFor 120 sh -c "[ -n \"\$(kubectl -n alice get charge support -o jsonpath='{.status.billedThrough}')\" ]" && pass "the controller billed the Charge (status.billedThrough $(k -n alice get charge support -o jsonpath='{.status.billedThrough}'))" || fail "not billed: $(k -n alice get charge support -o jsonpath='{.status}')"
expect "$(k -n alice get charge support -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" True "Ready"
[ "$(CH "SELECT count() FROM showback.usage_records FINAL WHERE source = 'charge' AND tenant = 'alice' AND resource_id = 'alice/support'")" -ge 24 ] && pass "at least a day of hourly charge rows for tenant alice" || fail "charge rows: $(CH "SELECT count() FROM showback.usage_records FINAL WHERE source = 'charge'")"
expect "$(CH "SELECT countIf(rated = 1 AND unit_price = 1 AND blueprint = '_tenant') = count() FROM showback.showback_records FINAL WHERE metric = 'charge' AND tenant = 'alice'")" 1 "charge rows are rated at 1, on the _tenant blueprint"
# A namespace that is not a tenant is not billed.
k create ns e2e-notenant >/dev/null
charge e2e-notenant stray | k apply --as boss --as-group admins -f - >/dev/null
waitFor 60 sh -c "[ \"\$(kubectl -n e2e-notenant get charge stray -o jsonpath='{.status.conditions[0].reason}')\" = NoTenant ]" && pass "a Charge outside a tenant namespace is not billed (NoTenant)" || fail "stray charge: $(k -n e2e-notenant get charge stray -o jsonpath='{.status}')"

# A tenant namespace is deleted with its Charges (the policy lets the namespace controller delete).
k create ns tenant-frank >/dev/null; k label ns tenant-frank krateo.io/tenant=true krateo.io/tenant-user=frank >/dev/null
charge tenant-frank fee | k apply --as boss --as-group admins -f - >/dev/null
k delete ns tenant-frank --wait=true --timeout=180s >/dev/null && pass "a tenant namespace with a Charge is deleted (the cleanup is not blocked)" || fail "tenant-frank stuck: $(k get ns tenant-frank -o jsonpath='{.status.conditions}')"

# PriceList and MeterDefinition.
cat <<'EOF2' | k apply --as boss --as-group admins -f - >/dev/null && pass "an admin creates a PriceList" || fail "PriceList create"
apiVersion: showback.krateo.io/v1alpha1
kind: PriceList
metadata: {name: e2e-list}
spec:
  validFrom: "2026-01-01T00:00:00Z"
  prices:
    - {blueprint: e2e-blueprint, metric: m.one, class: big, unitPrice: "5", per: unit-hour}
    - {blueprint: "*", metric: m.one, unitPrice: "1.5", per: unit-hour}
EOF2
waitFor 60 sh -c "[ \"\$(kubectl get pricelist e2e-list -o jsonpath='{.status.loaded}')\" = true ]" && pass "the PriceList is loaded (status.loaded)" || fail "PriceList: $(k get pricelist e2e-list -o jsonpath='{.status}')"
expect "$(CH "SELECT arrayStringConcat(arraySort(groupArray(concat(blueprint, ':', metric, ':', class, ':', toString(unit_price)))), ' ') FROM showback.price_list FINAL WHERE price_list_id = 'pricelist/e2e-list'")" "*:m.one::1.5 e2e-blueprint:m.one:big:5" "the rows are in the price table, class included"
expect "$(k get pricelist e2e-list -o jsonpath='{.status.rows}')" 2 "status.rows"
out=$(cat <<'EOF2' | k apply --as boss --as-group admins -f - 2>&1
apiVersion: showback.krateo.io/v1alpha1
kind: MeterDefinition
metadata: {name: e2e-bad}
spec:
  metric: m.bad
  unit: x
  match: {resource: {group: "", kind: ConfigMap}}
  quantity: {value: 1, path: data.x}
EOF2
); contains "$out" "exactly one of value and path" "the API server refuses a quantity with both value and path"
cat <<'EOF2' | k apply --as boss --as-group admins -f - >/dev/null && pass "an admin creates a MeterDefinition" || fail "MeterDefinition create"
apiVersion: showback.krateo.io/v1alpha1
kind: MeterDefinition
metadata: {name: e2e-meter}
spec:
  metric: m.configmaps
  unit: object
  match: {resource: {group: "", kind: ConfigMap}, where: [{path: data.tier, equals: gold}]}
  class: {from: [{path: data.size, map: {S: small}}], default: standard}
  quantity: {path: data.count, factor: 2, mutate: ceil}
  attributes: {name: {path: metadata.name}}
EOF2
waitFor 60 sh -c "[ \"\$(kubectl get meterdefinition e2e-meter -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}')\" = True ]" && pass "the MeterDefinition is Ready" || fail "MeterDefinition: $(k get meterdefinition e2e-meter -o jsonpath='{.status}')"

step "10. The composition-level portal pages (portal.composition) through the guard and the API"
# No snowplow runs here (only its RESTAction CRD): what snowplow does at /call is done by hand, the same way, from pods in the network
# position snowplow has. The path of a stage is the jq text of the RESTAction evaluated over the page's query extras; a credential-less
# stage reads through showback-endpoint (no Authorization header), a platform one forwards the requester's JWT (exportJwt) through the same Endpoint.
# The credit state, as the credit enforcer writes it (the contract: one key per tenant namespace, a JSON object as a string). Synthetic values.
# alice is active; bob is suspended; the entry of alice carries a field this service does not know.
k -n $NS create configmap llm-credit-state \
  --from-literal=alice='{"plan":"standard","planSince":null,"owner":"alice","state":"active","since":"2026-12-01T00:00:00Z","windowStart":"2026-12-01T00:00:00Z","windowEnd":"2027-01-01T00:00:00Z","spentUsd":1.25,"allowanceUsd":10,"allowanceSource":"plan","checkedAt":"2026-12-14T10:00:00Z","futureField":"ignored"}' \
  --from-literal=tenant-bob='{"plan":"trial","planSince":null,"owner":"bob","state":"suspended","reason":"trial_exhausted","since":"2026-12-02T00:00:00Z","windowStart":"2026-12-01T00:00:00Z","windowEnd":null,"spentUsd":3,"allowanceUsd":3,"allowanceSource":"plan","checkedAt":"2026-12-14T10:00:00Z"}' >/dev/null \
  && pass "the credit state ConfigMap exists (a sample, in the enforcer's contract shape)" || fail "credit ConfigMap"
for p in generatingpolicy/showback-tenant-costs generatingpolicy/showback-tenant-costs-page generatingpolicy/showback-tenant-costs-access; do
  waitFor 180 sh -c "kubectl get $p -o jsonpath='{.status.conditionStatus.ready}' | grep -qx true" \
    && pass "$p ready" || fail "$p not ready: $(k get $p -o jsonpath='{.status.conditionStatus}')"
done
for r in showback-tenant-costs showback-tenant-composition; do
  waitFor 120 sh -c "kubectl -n alice get restaction $r" && pass "alice: the guard admitted the generated RESTAction $r" || fail "alice: $r not generated"
  waitFor 60 sh -c "kubectl -n tenant-bob get restaction $r" && pass "tenant-bob: $r generated" || fail "tenant-bob: $r not generated"
done
waitFor 60 sh -c "kubectl -n alice get flex page-costs && kubectl -n alice get rolebinding showback-costs-access" && pass "alice: the Costs page and the Role binding for alice were generated" || fail "alice: no Costs page"
expect "$(k auth can-i get restactions.templates.krateo.io/showback-tenant-costs -n alice --as alice 2>/dev/null)" yes "alice reads her showback-tenant-costs"
expect "$(k auth can-i get restactions.templates.krateo.io/showback-tenant-composition -n alice --as alice 2>/dev/null)" yes "alice reads her showback-tenant-composition"
expect "$(k auth can-i get restactions.templates.krateo.io/showback-tenant-costs -n tenant-bob --as alice 2>/dev/null)" no "alice cannot read bob's RESTActions"
expect "$(k get clusterrolebindings,clusterroles -o name | grep -c showback-costs-access)" 0 "never a ClusterRole for the Costs page"
rapi() { k -n "$1" get restaction "$2" -o json; }
stage_paths() { rapi "$1" "$2" | jq -r '.spec.api[].path'; }
render_path() { # render_path <path text> <extras json>: what snowplow evaluates at /call
  local t=$1; if [[ "$t" == '${'* ]]; then t=${t#\$\{}; t=${t%\}}; jq -rn --argjson in "$2" "\$in | $t"; else printf '%s' "$t"; fi; }

# The guard, as cluster-admin: the own tenant's paths are admitted, another tenant's are not.
COSTS_ALICE=$(stage_paths alice showback-tenant-costs); COMP_ALICE=$(stage_paths alice showback-tenant-composition)
allow_stage() { local out; out=$(probe "$@" | k apply -f - 2>&1) && pass "allowed: $1/$2 $(head -c 70 <<<"$3")" || fail "refused $1/$2: $out"; }
while IFS= read -r pth; do allow_stage alice showback-tenant-costs "$pth"; done <<<"$COSTS_ALICE"
while IFS= read -r pth; do allow_stage alice showback-tenant-composition "$pth"; done <<<"$COMP_ALICE"
FEEDS_ALICE=$(grep '^/v1/feeds' <<<"$COSTS_ALICE")
expect "$FEEDS_ALICE" "/v1/feeds?tenant=alice" "the feeds path is pinned to alice, from the label"
deny alice showback-tenant-costs "/v1/feeds?tenant=bob"
deny alice showback-tenant-costs "/v1/feeds"
deny alice showback-tenant-costs "/v1/feeds?tenant=alice&tenant=bob"
deny alice showback-tenant-costs '/v1/showback?granularity=monthly'
CREDIT_ALICE=$(grep '^/v1/credit' <<<"$COSTS_ALICE")
expect "$CREDIT_ALICE" "/v1/credit?tenant=alice" "the credit path is pinned to alice, from the label"
deny alice showback-tenant-costs "/v1/credit?tenant=bob"
deny alice showback-tenant-costs "/v1/credit"
deny alice showback-tenant-costs "/v1/credit?tenant=alice&tenant=bob"
deny alice showback-tenant-composition "$CREDIT_ALICE"
deny tenant-bob showback-tenant-costs "$CREDIT_ALICE"
ROWS_ALICE=$(sed -n 1p <<<"$COSTS_ALICE")
while IFS= read -r pth; do deny alice showback-tenant-costs "$(sed 's/tenant=alice/tenant=bob/' <<<"$pth")"; done <<<"$COSTS_ALICE"
while IFS= read -r pth; do deny alice showback-tenant-composition "$(sed 's/tenant=alice/tenant=bob/' <<<"$pth")"; done <<<"$COMP_ALICE"
deny tenant-bob showback-tenant-costs "$ROWS_ALICE"
deny tenant-bob showback-tenant-composition "$(sed -n 1p <<<"$COMP_ALICE")"
deny alice showback-tenant-composition "$ROWS_ALICE"
deny alice showback-tenant-costs "$(sed -n 1p <<<"$COMP_ALICE")"
deny alice my-costs "$ROWS_ALICE"
# The Budgets page: one more generated RESTAction per tenant (policy showback-tenant-budgets-page), one path, pinned to the tenant.
waitFor 180 sh -c "kubectl get generatingpolicy/showback-tenant-budgets-page -o jsonpath='{.status.conditionStatus.ready}' | grep -qx true" \
  && pass "generatingpolicy/showback-tenant-budgets-page ready" || fail "showback-tenant-budgets-page not ready: $(k get generatingpolicy/showback-tenant-budgets-page -o jsonpath='{.status.conditionStatus}')"
for t in alice tenant-bob; do
  waitFor 120 sh -c "kubectl -n $t get restaction showback-tenant-budgets && kubectl -n $t get flex page-budgets" && pass "$t: the guard admitted the generated RESTAction showback-tenant-budgets, and the Budgets page exists" || fail "$t: no Budgets page"
done
BUDGETS_ALICE=$(stage_paths alice showback-tenant-budgets); BUDGETS_BOB=$(stage_paths tenant-bob showback-tenant-budgets)
expect "$BUDGETS_ALICE" "/v1/budgets?tenant=alice" "the budgets path is pinned to alice, from the label"
expect "$BUDGETS_BOB" "/v1/budgets?tenant=bob" "and bob's to bob"
allow_stage alice showback-tenant-budgets "$BUDGETS_ALICE"
# PLANTED: another tenant's name in the path, no tenant, two tenants, a different filter, the right path in the wrong RESTAction or the wrong namespace
deny alice showback-tenant-budgets "/v1/budgets?tenant=bob"
deny alice showback-tenant-budgets "/v1/budgets"
deny alice showback-tenant-budgets "/v1/budgets?tenant=alice&tenant=bob"
deny alice showback-tenant-budgets "/v1/budgets?tenant=alice&org=acme"
deny tenant-bob showback-tenant-budgets "$BUDGETS_ALICE"
deny alice showback-tenant-costs "$BUDGETS_ALICE"
deny alice showback-tenant-budgets "$ROWS_ALICE"
deny alice showback-tenant-budgets "$BUDGETS_ALICE" POST
expect "$(k auth can-i get restactions.templates.krateo.io/showback-tenant-budgets -n tenant-bob --as alice 2>/dev/null)" no "alice cannot read bob's budgets RESTAction"
# Who may write a Budget: the right is create/update/delete on budgets.showback.krateo.io (the chart's ClusterRole of compositionShowback.admin.groups,
# `admins` by default) and, on top of it, the admin-only Kyverno policy. A tenant has neither: a real write as alice is refused with 403.
BUDGET_YAML='{"apiVersion":"showback.krateo.io/v1alpha1","kind":"Budget","metadata":{"name":"e2e-tenant-write"},"spec":{"scope":{"kind":"tenant","name":"alice"},"limit":"10","currency":"EUR","thresholds":[50]}}'
for target in "$NS" alice; do
  out=$(printf '%s' "$BUDGET_YAML" | k --as alice -n "$target" create -f - 2>&1) && fail "alice created a Budget in $target: $out" || { grep -q "Forbidden\|forbidden\|denied" <<<"$out" && pass "alice writing a Budget in $target is refused (403): $(head -c 110 <<<"$out")" || fail "alice's write in $target failed for another reason: $out"; }
done
expect "$(k -n "$NS" get budgets -o name 2>/dev/null | grep -c e2e-tenant-write)" 0 "and no Budget was left behind"
deny alice showback-tenant-costs "$ROWS_ALICE" POST
# exportJwt (the requester's own token) is for the showback namespace only
probe_jwt() { cat <<EOF2
apiVersion: templates.krateo.io/v1
kind: RESTAction
metadata: {name: $2, namespace: $1}
spec:
  api:
    - name: showback
      verb: GET
      exportJwt: true
      endpointRef: {name: showback-endpoint, namespace: krateo-showback}
      path: '$3'
EOF2
}
if probe_jwt krateo-showback jwt-probe '/v1/showback?granularity=monthly' | k apply --dry-run=server -o json -f - 2>/dev/null | jq -e '.spec.api[0].exportJwt == true' >/dev/null; then
  out=$(probe_jwt alice my-jwt "$ROWS_ALICE" | k apply -f - 2>&1); contains "$out" "denied" "exportJwt in a tenant namespace is denied"
  out=$(probe_jwt krateo-system jwt-elsewhere '/v1/showback?granularity=monthly' | k apply -f - 2>&1); contains "$out" "denied" "exportJwt in krateo-system is denied"
  probe_jwt krateo-showback platform-reads '/v1/showback?granularity=monthly' | k apply -f - >/dev/null && pass "exportJwt in the showback namespace is allowed" || fail "exportJwt refused in the showback namespace"
  k -n krateo-showback delete restaction platform-reads >/dev/null 2>&1
else
  fail "the RESTAction CRD at the pinned snowplow ref drops exportJwt: the guard cannot be exercised"
fi
# put the generated RESTActions back exactly as generated
k -n alice delete restaction showback-tenant-costs showback-tenant-composition >/dev/null
waitFor 120 sh -c "kubectl -n alice get restaction showback-tenant-costs showback-tenant-composition" && pass "alice's RESTActions regenerated after the probes" || fail "not regenerated"
expect "$(stage_paths alice showback-tenant-costs)" "$COSTS_ALICE" "...with the same paths"

# The API as snowplow reaches it: the tenant RESTActions' paths, from a pod with snowplow's labels and no credential.
nocred() { # nocred NAMESPACE LABELS_JSON CURL_ARGS...: a pod WITHOUT the token mount (a credential-less Endpoint sends no Authorization header)
  local ns=$1 lbl=$2 p="nc-$RANDOM" ovr
  ovr=$(jq -nc --argjson l "$lbl" '{metadata:{labels:$l}}')
  k -n "$ns" run "$p" --restart=Never --image=mirror.gcr.io/curlimages/curl:8.24.0@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c --overrides="$ovr" --override-type=strategic -- curl -sS --max-time 10 "${@:3}" >/dev/null
  k -n "$ns" wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$p" --timeout=180s >/dev/null
  k -n "$ns" logs "$p"; k -n "$ns" delete pod "$p" --wait=false >/dev/null; }
SNOW='{"app.kubernetes.io/name":"snowplow"}'
EXTRAS='{"month":"2026-12","composition":"c1","tenant":"bob","tagKey":"x"}'
for r in showback-tenant-costs showback-tenant-composition; do
  while IFS= read -r pth; do
    rp=$(render_path "$pth" "$EXTRAS")
    case "$rp" in *tenant=alice*) [ "$(grep -o 'tenant=' <<<"$rp" | wc -l)" = 1 ] && pass "$r: the request extras cannot add or change the tenant ($(head -c 90 <<<"$rp"))" || fail "$r: more than one tenant in $rp";; *) fail "$r: path not pinned to alice: $rp";; esac
    out=$(nocred $NS "$SNOW" -o /dev/null -w '%{http_code}' "http://showback.$NS.svc:8080$rp"); expect "$out" 200 "$r: ${rp%%\?*} answers 200 without a credential (one tenant named)"
  done <<<"$(stage_paths alice $r)"
done
SBU=http://showback.$NS.svc:8080
for pth in '/v1/showback?granularity=monthly' /v1/feeds /v1/pricelists '/v1/unattributed?from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z' '/v1/showback?tenant='; do
  out=$(nocred $NS "$SNOW" -w '\n%{http_code}' "$SBU$pth"); contains "$out" "name exactly one tenant" "no credential across tenants, $pth: refused with a clear message"
  expect "${out##*$'\n'}" 401 "...401"
done
out=$(nocred $NS "$SNOW" -o /dev/null -w '%{http_code}' "$SBU/v1/showback?tenant=alice&tenant=bob"); expect "$out" 400 "two tenants: 400"

# GET /v1/credit as the page's stage reaches it: the own tenant's entry, nobody else's; per tenant only.
waitFor 60 sh -c "kubectl auth can-i get configmaps/llm-credit-state -n $NS --as system:serviceaccount:$NS:showback" && pass "showback's ServiceAccount may read the credit ConfigMap" || fail "no grant on the credit ConfigMap"
expect "$(k auth can-i get configmaps -n $NS --as system:serviceaccount:$NS:showback 2>/dev/null)" no "...but not ConfigMaps in general (the grant is by name)"
expect "$(k auth can-i get configmaps/other -n $NS --as system:serviceaccount:$NS:showback 2>/dev/null)" no "...nor another ConfigMap by name"
CRALICE=$(render_path "$CREDIT_ALICE" "$EXTRAS")
out=$(nocred $NS "$SNOW" "$SBU$CRALICE")
expect "$(jq -r '[.state,.plan,.allowanceUsd,.spentUsd,.windowEnd,.checkedAt]|map(tostring)|join(",")' <<<"$out")" "active,standard,10,1.25,2027-01-01T00:00:00Z,2026-12-14T10:00:00Z" "the page's credit stage returns alice's own entry"
expect "$(jq -r 'has("futureField") or has("owner") or has("allowanceSource")' <<<"$out")" false "...with the fields the contract of the answer names and no others"
out=$(nocred $NS "$SNOW" "$SBU/v1/credit?tenant=tenant-bob")
expect "$(jq -r '[.state,.reason,.plan,.windowEnd]|map(tostring)|join(",")' <<<"$out")" "suspended,trial_exhausted,trial,null" "a suspended entry carries its reason (read by the namespace name)"
out=$(nocred $NS "$SNOW" "$SBU/v1/credit?tenant=bob"); expect "$(jq -r .state <<<"$out")" suspended "...and by the tenant label's value"
out=$(nocred $NS "$SNOW" "$SBU/v1/credit?tenant=nobody"); expect "$out" '{"state":"unmetered"}' "a tenant with no entry is unmetered, no allowance"
expect "$(nocred $NS "$SNOW" -o /dev/null -w '%{http_code}' "$SBU/v1/credit")" 400 "a credit read without a tenant is refused (per tenant only)"
expect "$(nocred $NS "$SNOW" -o /dev/null -w '%{http_code}' "$SBU/v1/credit?tenant=alice&tenant=bob")" 400 "two tenants: 400"
k -n $NS patch configmap llm-credit-state --type merge -p '{"data":{"alice":"{\"state\":\"active\",\"allowanceUsd\":\"SENTINEL\",\"spentUsd\":1"}}' >/dev/null
bad=""; for _ in $(seq 1 12); do bad=$(nocred $NS "$SNOW" -w '\n%{http_code}' "$SBU/v1/credit?tenant=alice"); [ "${bad##*$'\n'}" = 502 ] && break; sleep 5; done
expect "${bad##*$'\n'}" 502 "a malformed entry is 502"
case "$bad" in *SENTINEL*|*allowance*) fail "the 502 leaks the entry: $bad";; *) pass "...with nothing of the entry in the answer";; esac
k -n $NS delete configmap llm-credit-state >/dev/null
gone=""; for _ in $(seq 1 12); do gone=$(nocred $NS "$SNOW" "$SBU/v1/credit?tenant=alice"); [ "$gone" = '{"state":"unmetered"}' ] && break; sleep 5; done
expect "$gone" '{"state":"unmetered"}' "no credit ConfigMap at all: unmetered, not an error"

# The platform RESTActions forward the requester's JWT: a pod standing in for snowplow sends one (signed with the test key above).
# corrupt_sig prints the token with one character in the MIDDLE of its signature segment replaced by a different base64url character.
# Never edit the last character: for a 256-byte RS256 signature (342 characters) it carries only 2 significant bits, the other 4 are pad
# bits that a non-strict base64url decoder ignores, so replacing it leaves the signature byte-identical about 1 run in 4. A middle
# character is always fully significant. Fails the run if the result equals the input.
corrupt_sig() {
  local t=$1 h p s i c n out
  IFS=. read -r h p s <<<"$t"
  i=$(( ${#s} / 2 )); c=${s:i:1}; n=A; [ "$c" = A ] && n=B
  out="$h.$p.${s:0:i}$n${s:i+1}"
  [ "$out" != "$t" ] || { echo "FAIL corrupt_sig left the token unchanged" >&2; exit 1; }
  printf '%s' "$out"
}
b64u() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
mkjwt() { local h p sig; h=$(printf '{"alg":"RS256","typ":"JWT"}' | b64u); p=$(printf '%s' "$1" | b64u); sig=$(printf '%s.%s' "$h" "$p" | openssl dgst -sha256 -sign "$S/jwt.key" | b64u); printf '%s.%s.%s' "$h" "$p" "$sig"; }
NOW=$(date +%s)
J_ADMIN=$(mkjwt "$(jq -nc --argjson e $((NOW+3600)) '{iss:"krateo.io",principal:"human",sub:"alice-admin",groups:["platform-admins"],exp:$e}')")
J_SVC=$(mkjwt "$(jq -nc --argjson e $((NOW+3600)) '{iss:"krateo.io",principal:"service",sub:"authn",groups:["platform-admins"],exp:$e}')")
J_USER=$(mkjwt "$(jq -nc --argjson e $((NOW+3600)) '{iss:"krateo.io",principal:"human",sub:"bob",groups:["staff"],exp:$e}')")
J_OLD=$(mkjwt "$(jq -nc --argjson e $((NOW-3600)) '{iss:"krateo.io",principal:"human",sub:"alice-admin",groups:["platform-admins"],exp:$e}')")
expect "$(k -n krateo-showback get secret showback-endpoint -o jsonpath='{.data}' | jq -r 'keys | join(",")')" server-url "the endpoint Secret holds only the server URL (no credential anywhere)"
expect "$(k -n krateo-showback get serviceaccounts,secrets -o name | grep -c 'portal-reader\|endpoint-reader')" 0 "no reader ServiceAccount and no token Secret"
for ra in showback-platform showback-composition-platform; do
  while IFS= read -r pth; do
    [ -n "$pth" ] || continue
    case "$pth" in /v1/*|'${'*) ;; *) continue;; esac
    rp=$(render_path "$pth" '{"month":"2026-12"}')
    code() { nocred $NS "$SNOW" -o /dev/null -w '%{http_code}' "$@" "$SBU$rp"; }
    expect "$(code -H "Authorization: Bearer $J_ADMIN")" 200 "$ra with an admin's JWT: ${rp%%\?*} -> 200"
    expect "$(code -H "Authorization: Bearer $J_USER")" 403 "$ra with a non-admin's JWT: ${rp%%\?*} -> 403"
    expect "$(code -H "Authorization: Bearer $J_SVC")" 403 "$ra with authn's own service token (admin groups, principal service): ${rp%%\?*} -> 403"
    expect "$(code -H "Authorization: Bearer $J_OLD")" 401 "$ra with an expired admin JWT: ${rp%%\?*} -> 401"
    expect "$(code -H "Authorization: Bearer $(corrupt_sig "$J_ADMIN")")" 401 "$ra with a corrupted signature: ${rp%%\?*} -> 401"
    expect "$(code)" 401 "$ra without a token (a background call): ${rp%%\?*} -> 401"
  done <<<"$(k -n krateo-showback get restaction $ra -o json | jq -r '.spec.api[] | select(.exportJwt == true) | .path')"
done
expect "$(k -n krateo-showback get restaction showback-composition-platform -o json | jq -r '[.spec.api[] | select(.exportJwt == true) | .endpointRef.name] | unique | join(",")')" showback-endpoint "the platform page's showback stages forward the JWT through showback-endpoint"
expect "$(k -n krateo-showback get restaction showback-platform -o json | jq '[.spec.api[] | select(.exportJwt == true)] | length')" 3 "showback-platform: three stages forward the JWT"
# The resource tabs read the Kubernetes API as the person: an admin sees them, a tenant does not.
for r in pricelists meterdefinitions charges; do
  expect "$(k get $r.showback.krateo.io --as boss --as-group admins -o name >/dev/null 2>&1 && echo yes || echo no)" yes "the admin tab reads $r as an admin"
done
expect "$(k auth can-i list meterdefinitions.showback.krateo.io --as alice 2>/dev/null)" no "a tenant cannot list MeterDefinitions (the Meter catalog tab)"
expect "$(k auth can-i list pricelists.showback.krateo.io --as alice 2>/dev/null)" no "a tenant cannot list PriceLists"
expect "$(k auth can-i list charges.showback.krateo.io --all-namespaces --as alice 2>/dev/null)" no "a tenant cannot list Charges across tenants (the Charges tab)"

# The Add charge form: the exact body it posts (the payloadToOverride expressions of the Form on the cluster, over typed input), as an admin and as a tenant.
FORM=$(k -n krateo-showback get form sba-add-charge -o json)
expect "$(jq -r '.spec.widgetData.actions.rest[0].payloadToOverride | map(.name) | join(",")' <<<"$FORM")" metadata,spec "the form overrides only metadata and spec"
INPUT=$(jq -nc --arg d "$YESTERDAY" '{json:{tenant:"alice",composition:"",description:"Support from the form",type:"Recurring",amount:"744.00",validFrom:$d,reason:"e2e",createdBy:"forged"}}')
ov() { local v; v=$(jq -r --arg n "$1" '.spec.widgetData.actions.rest[0].payloadToOverride[] | select(.name == $n) | .value' <<<"$FORM"); v=${v#\$\{}; v=${v%\}}; jq -c "$v" <<<"$INPUT"; }
BODY=$(jq -nc --argjson m "$(ov metadata)" --argjson s "$(ov spec)" '{apiVersion:"showback.krateo.io/v1alpha1",kind:"Charge",metadata:$m,spec:$s}')
expect "$(jq -r '.metadata.namespace + " " + .spec.per + " " + .spec.currency' <<<"$BODY")" "alice month USD" "the form's body names the chosen tenant namespace, a monthly period and a currency"
expect "$(jq -r '.metadata | has("annotations")' <<<"$BODY")" false "the form never sends the creator"
out=$(k apply --as alice -f - <<<"$BODY" 2>&1); contains "$out" "forbidden" "the form's Charge as a tenant (alice): refused by RBAC"
out=$(k apply --as ops-user -f - <<<"$BODY" 2>&1); contains "$out" "Only platform admins" "...as a non-admin with RBAC: refused by the admission policy"
out=$(k apply --as boss --as-group admins -f - <<<"$BODY" 2>&1) && pass "the form's Charge as an admin: created ($out)" || fail "admin form charge: $out"
NAME=$(jq -r .metadata.name <<<"$BODY")
expect "$(k -n alice get charge "$NAME" -o jsonpath='{.metadata.annotations.showback\.krateo\.io/created-by}')" boss "the creator is stamped by Kyverno from the request"
expect "$(k -n alice get charge "$NAME" -o jsonpath='{.spec.description}')" "Support from the form" "the typed description reached the Charge"
k -n alice delete charge "$NAME" --as boss --as-group admins >/dev/null

step "11. Costs by tag on the tenant Costs page: two tenants, the same tag keys, different values"
# Two new tenants (the namespace is not the tenant's name) whose usage carries the key `team`, with one value they share and one of their own,
# and a key only one of them has. What the page shows is the whole RESTAction as the cluster holds it: each stage's path evaluated over the page's
# query, read from a pod in snowplow's network position, and the RESTAction's own filter over the answers.
for t in gina hank; do
  k create ns "team-$t" >/dev/null; k label ns "team-$t" krateo.io/tenant=true "krateo.io/tenant-user=$t" >/dev/null
  waitFor 180 sh -c "kubectl -n team-$t get restaction showback-tenant-costs && kubectl -n team-$t get flex costs-tags-section && kubectl -n team-$t get rolebinding showback-costs-access" \
    && pass "team-$t: the Costs page with the tag section was generated (the guard admitted its RESTAction)" || fail "team-$t: no Costs page"
done
cat <<'EOF2' | k apply --as boss --as-group admins -f - >/dev/null
apiVersion: showback.krateo.io/v1alpha1
kind: PriceList
metadata: {name: e2e-tags}
spec:
  validFrom: "2026-01-01T00:00:00Z"
  currency: USD
  prices:
    - {blueprint: tag-blueprint, metric: m.two, unitPrice: "2", per: unit-hour}
    - {blueprint: tag-blueprint, metric: m.three, unitPrice: "3", per: unit-hour}
EOF2
waitFor 60 sh -c "[ \"\$(kubectl get pricelist e2e-tags -o jsonpath='{.status.loaded}')\" = true ]" && pass "the prices of this step are loaded" || fail "PriceList e2e-tags: $(k get pricelist e2e-tags -o jsonpath='{.status}')"
MONTH=$(date -u +%Y-%m)
use() { printf "('tag-%s-%s','o','%s','tag-blueprint','%s','%s',%s,'unit','%s-01 00:00:00','%s-01 01:00:00',%s,'e2e')" "$1" "$2" "$1" "$2" "$3" "$4" "$MONTH" "$MONTH" "$5"; }
CH "INSERT INTO showback.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES
 $(use gina r1 m.two 10 "{'team':'red','env':'prod'}"), $(use gina r2 m.three 5 "{'team':'red'}"), $(use gina r3 m.two 2 "{'team':'shared'}"), $(use gina r4 m.two 1 "{}"),
 $(use hank r1 m.two 100 "{'team':'blue','owner':'zoe'}"), $(use hank r2 m.three 1 "{'team':'shared'}"), $(use hank r3 m.two 1 "{'owner':'zoe'}")" && pass "usage of both tenants stored" || fail "usage insert"
for v in mv_showback_daily mv_showback_daily_by_tag mv_showback_daily_by_tags; do CH "SYSTEM REFRESH VIEW showback.$v" && CH "SYSTEM WAIT VIEW showback.$v" || fail "refresh $v"; done
k -n $NS run tag-reader --restart=Never --labels=app.kubernetes.io/name=snowplow --image=mirror.gcr.io/curlimages/curl:8.24.0@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c --command -- sleep 3600 >/dev/null
k -n $NS wait --for=condition=Ready pod/tag-reader --timeout=180s >/dev/null || fail "tag-reader pod"
tget() { k -n $NS exec tag-reader -- curl -sS --max-time 10 -w '\n%{http_code}' "$SBU$1"; }
page_of() { # page_of RESTACTION_JSON EXTRAS_JSON: what the RESTAction answers at /call
  local ra=$1 acc=$2 extras=$2 st name ek out code body
  while IFS= read -r st; do
    name=$(jq -r .name <<<"$st"); ek=$(jq -r .errorKey <<<"$st")
    out=$(tget "$(render_path "$(jq -r .path <<<"$st")" "$extras")"); code=${out##*$'\n'}; body=${out%$'\n'*}
    if [ "$code" = 200 ]; then acc=$(jq -c --arg n "$name" --argjson b "$body" '.[$n] = $b' <<<"$acc"); else acc=$(jq -c --arg n "$ek" --arg c "$code" '.[$n] = $c' <<<"$acc"); fi
  done < <(jq -c '.spec.api[]' <<<"$ra")
  jq -c "$(jq -r .spec.filter <<<"$ra")" <<<"$acc"; }
tags_page() { page_of "$(rapi "team-$1" showback-tenant-costs)" "$2"; }
values() { jq -r '[.tagValues[] | (if .tagun then "(none)" else .tag end) + "=" + (.c / 10000 | tostring)] | join(" ")' <<<"$1"; }
# The rule of this step, as a function so that the planted faults below go through the same check: no word of the other tenant anywhere in the answer, and
# the values, the rows and the total of the grouping are all the tenant's own total.
own_only() { # own_only ANSWER TOTAL OTHER_WORDS_REGEX
  [ -n "$1" ] && ! grep -qwE "$3" <<<"$1" \
    && jq -e --argjson t "$2" '.total == $t and .tagsError == null and ([.tagRows[].c] | add) == $t * 10000 and ([.tagValues[].c] | add) == $t * 10000 and ([.tagTotals[].c] | add) == $t * 10000' <<<"$1" >/dev/null; }
OTHER_GINA='blue|owner|zoe|hank'; OTHER_HANK='red|env|prod|gina'
G=$(tags_page gina "{\"month\":\"$MONTH\",\"tagKey\":\"team\"}"); H=$(tags_page hank "{\"month\":\"$MONTH\",\"tagKey\":\"team\"}")
expect "$(jq -c '[.tagKeys, .tagPairs]' <<<"$G")" '[["env","team"],["env:prod","team:red","team:shared"]]' "gina's choices are her own keys and values"
expect "$(jq -c '[.tagKeys, .tagPairs]' <<<"$H")" '[["owner","team"],["owner:zoe","team:blue","team:shared"]]' "hank's choices are his own keys and values"
expect "$(values "$G")" "red=35 shared=4 (none)=2" "gina by team: her amounts, the value both use holds only hers, Untagged is a row"
expect "$(values "$H")" "blue=200 shared=3 (none)=2" "hank by team: his amounts"
own_only "$G" 41 "$OTHER_GINA" && pass "gina: nothing of hank in the answer, and values, rows and total all add up to 41" || fail "gina: $G"
own_only "$H" 205 "$OTHER_HANK" && pass "hank: nothing of gina in the answer, and values, rows and total all add up to 205" || fail "hank: $H"
M=$(tags_page gina "{\"month\":\"$MONTH\",\"tagKey\":\"team,env\"}"); own_only "$M" 41 "$OTHER_GINA" && pass "gina by two tags: still adds up to 41 ($(values "$M"))" || fail "gina, two tags: $M"
F=$(tags_page gina "{\"month\":\"$MONTH\",\"tag\":\"team:red\"}"); expect "$(jq -c '[(.tagTotals[0].c / 10000), (.tagRows | length), .total]' <<<"$F")" "[35,2,41]" "gina, only team:red: 35 of her 41"
N=$(tags_page gina "{\"month\":\"$MONTH\"}"); expect "$(jq -c '[.tagSelected, .tagRows, .tagKeys]' <<<"$N")" '[false,[],["env","team"]]' "nothing chosen: the choices and no table"
A=$(page_of "$(rapi alice showback-tenant-costs)" "{\"month\":\"$MONTH\"}"); expect "$(jq -c '[.tagKeys, .tagPairs, .tagsError]' <<<"$A")" '[[],[],null]' "a tenant without tags has no choices (the page leaves the section out)"

# A request changed by hand. Through the page: another tenant's name, its values, a parameter smuggled into a value: gina's own answer or nothing.
for x in '"tenant":"hank"' '"tenant":"hank","org":"o","blueprint":"","granularity":"daily"' '"from":"2020-01-01","to":"2030-01-01","tenant":""'; do
  expect "$(tags_page gina "{\"month\":\"$MONTH\",\"tagKey\":\"team\",$x}")" "$G" "gina with {$x}: exactly her own answer"
done
for x in '"tag":"team:blue"' '"tag":"owner:zoe"' '"tag":"team:blue&tenant=hank"' '"tag":"team:blue\\,x&tenant=hank#"' '"tagKey":"owner","tag":"team:blue"'; do
  o=$(tags_page gina "{\"month\":\"$MONTH\",$x}")
  expect "$(jq -c '[.tagRows, .tagValues, .tagTotals, .total, .tagKeys]' <<<"$o")" '[[],[],[],41,["env","team"]]' "gina with {$x}: no row, no amount, and her own choices"
done
o=$(tags_page gina "{\"month\":\"$MONTH\",\"tagKey\":\"owner\"}"); own_only "$o" 41 'blue|zoe|hank' && expect "$(values "$o")" "(none)=41" "gina by a key only hank uses: all Untagged, none of his values" || fail "gina by owner: $o"
# Through a RESTAction of her own making: the guard (as cluster-admin, so nothing but the guard refuses), and no right to write one in the first place.
TAGS_G=$(rapi team-gina showback-tenant-costs | jq -r '.spec.api[] | select(.name == "tags") | .path'); BY_G=$(rapi team-gina showback-tenant-costs | jq -r '.spec.api[] | select(.name == "byTag") | .path')
contains "$TAGS_G" '"/v1/tags?tenant=gina&from="' "the choices are pinned to gina, from the label"
for p in "$TAGS_G" "$BY_G"; do
  allow_stage team-gina showback-tenant-costs "$p"
  deny team-gina showback-tenant-costs "$(sed 's/tenant=gina/tenant=hank/' <<<"$p")"
  deny team-gina showback-tenant-costs "$(sed 's/tenant=gina&//' <<<"$p")"
  deny team-gina showback-tenant-costs "$(sed 's/tenant=gina/tenant=gina\&tenant=hank/' <<<"$p")"
  deny team-hank showback-tenant-costs "$p"
  deny team-gina showback-tenant-composition "$p"
  deny team-gina my-tags "$p"
done
deny team-gina showback-tenant-costs "/v1/tags"
deny team-gina showback-tenant-costs "/v1/tags?tenant=hank"
deny team-gina showback-tenant-costs "/v1/showback?tenant=hank&tag=team:blue"
k -n team-gina delete restaction showback-tenant-costs >/dev/null; waitFor 120 sh -c "kubectl -n team-gina get restaction showback-tenant-costs" || fail "team-gina: not regenerated"
expect "$(tags_page gina "{\"month\":\"$MONTH\",\"tagKey\":\"team\"}")" "$G" "after the probes the generated RESTAction is back, with the same answer"
for v in create update patch delete; do expect "$(k auth can-i $v restactions.templates.krateo.io -n team-gina --as gina 2>/dev/null)" no "gina cannot $v a RESTAction in her own namespace"; done
expect "$(k auth can-i get restactions.templates.krateo.io/showback-tenant-costs -n team-gina --as gina 2>/dev/null)" yes "gina reads her own RESTAction"
expect "$(k auth can-i get restactions.templates.krateo.io/showback-tenant-costs -n team-hank --as gina 2>/dev/null)" no "...and not hank's"
for w in selects/costs-tags-key tables/costs-tags-values; do expect "$(k auth can-i get "${w%/*}.widgets.templates.krateo.io/${w#*/}" -n team-hank --as gina 2>/dev/null)" no "gina cannot read hank's $w"; done
# The API itself: no tenant, and two.
expect "$(tget /v1/tags | tail -1)" 401 "GET /v1/tags without a tenant and without an admin's token: 401"
expect "$(tget '/v1/showback?tag=team:blue' | tail -1)" 401 "GET /v1/showback by a tag without a tenant: 401"
expect "$(tget '/v1/tags?tenant=gina&tenant=hank' | tail -1)" 400 "GET /v1/tags with two tenants: 400"
# PLANTED FAULTS, through the same check: a RESTAction that reads the other tenant's choices, one that names no tenant filter for the rows, and a lost Untagged row.
RG=$(rapi team-gina showback-tenant-costs)
for n in tags byTag; do
  bad=$(page_of "$(jq -c --arg n "$n" '(.spec.api[] | select(.name == $n) | .path) |= sub("tenant=gina"; "tenant=hank")' <<<"$RG")" "{\"month\":\"$MONTH\",\"tagKey\":\"team\"}")
  if own_only "$bad" 41 "$OTHER_GINA"; then fail "PLANTED FAULT not caught: the $n stage reads hank's"; elif grep -qw blue <<<"$bad"; then pass "PLANTED FAULT caught: a $n stage that reads the other tenant's shows his value"; else fail "the planted $n stage did not read hank's: $bad"; fi
done
bad=$(jq -c '.tagValues |= map(select(.tagun | not))' <<<"$G"); own_only "$bad" 41 "$OTHER_GINA" && fail "PLANTED FAULT not caught: the Untagged row is missing" || pass "PLANTED FAULT caught: without its Untagged row the values do not add up"
k -n $NS delete pod tag-reader --wait=false >/dev/null

echo; [ "$FAILS" -gt 0 ] && { echo "$FAILS check(s) failed"; exit 1; }; echo "platform pieces proven on kind"
