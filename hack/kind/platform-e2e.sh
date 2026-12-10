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
portal: {enabled: true}
priceList:
  load: {enabled: true, configMapName: e2e-pricelist}
YAML
helm install showback "$S/showback" -n $NS -f "$S/values.yaml" --wait --timeout 10m >"$S/helm.log" 2>&1 \
  && pass "chart installed with tenantView, networkPolicy.ingress and priceList.load on" \
  || { cat "$S/helm.log"; k -n $NS logs deploy/showback --tail=30 2>&1; abort "helm install"; }
for p in generatingpolicy/showback-tenant-restaction generatingpolicy/showback-tenant-page validatingpolicy/showback-endpoint-guard; do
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
page_objs() { k -n "$1" get "$PAGE_KINDS" -o name 2>/dev/null | wc -l | tr -d ' '; k -n "$1" get role,rolebinding -o name 2>/dev/null | grep -c showback-page-reader; }
page_count() { echo "$(page_objs "$1" | head -1)+$(page_objs "$1" | tail -1)"; }
# 15 widgets, a Role and a RoleBinding.
for t in alice tenant-bob; do waitFor 120 sh -c "[ \"\$(kubectl -n $t get $PAGE_KINDS -o name | wc -l)\" -eq 15 ] && kubectl -n $t get rolebinding showback-page-reader" && pass "$t: the 15 page widgets exist (tenant existed before the chart)" || fail "$t: page widgets: $(page_count $t)"; done
expect "$(k -n alice get rolebinding showback-page-reader -o jsonpath='{.subjects[0].kind}/{.subjects[0].name}')" "User/alice" "alice: bound to the user of the tenant-user label"
expect "$(k -n tenant-bob get rolebinding showback-page-reader -o jsonpath='{.subjects[0].kind}/{.subjects[0].name}')" "User/bob" "tenant-bob: bound to bob, from the label, not the namespace name"
expect "$(k -n alice get role showback-page-reader -o jsonpath='{.rules[-1:].resourceNames}')" '["showback-tenant"]' "the Role reads the one RESTAction, showback-tenant"
expect "$(k get clusterrolebindings,clusterroles -o name | grep -c showback-page-reader)" 0 "never a ClusterRole"
expect "$(k -n alice get flex page-showback -o jsonpath='{.spec.apiRef.namespace}/{.spec.apiRef.name}')" "alice/showback-tenant" "the page is bound to alice's showback-tenant"
# Planted controls: a namespace that is not a tenant gets nothing.
sleep 15
for n in tenant-nouser plain-ns tenant-useronly tenant-falsy; do expect "$(page_count $n)" "0+0" "$n (not a tenant): no page object, no Role"; done
k create ns tenant-dave >/dev/null; k label ns tenant-dave krateo.io/tenant=true krateo.io/tenant-user=dave >/dev/null
waitFor 90 sh -c "[ \"\$(kubectl -n tenant-dave get $PAGE_KINDS -o name | wc -l)\" -eq 15 ] && kubectl -n tenant-dave get rolebinding showback-page-reader" && pass "a tenant created AFTER the chart gets the page, with no values edit" || fail "tenant-dave: $(page_count tenant-dave)"
expect "$(k -n tenant-dave get rolebinding showback-page-reader -o jsonpath='{.subjects[0].name}')" dave "tenant-dave: bound to dave"
# A namespace labelled AFTER it was created (the controls above, now made tenants) is picked up too.
k label ns plain-ns krateo.io/tenant=true krateo.io/tenant-user=pat >/dev/null
waitFor 90 sh -c "[ \"\$(kubectl -n plain-ns get $PAGE_KINDS -o name | wc -l)\" -eq 15 ] && kubectl -n plain-ns get rolebinding showback-page-reader" && pass "a namespace labelled later gets the page" || fail "plain-ns: $(page_count plain-ns)"
# The objects are what the static path renders: same object bodies (labels and annotations that Kyverno adds are not compared).
helm template t "$S/showback" -n $NS --api-versions policies.kyverno.io/v1/GeneratingPolicy --api-versions policies.kyverno.io/v1/ValidatingPolicy \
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
# synchronize: an object deleted or edited by an admin is put back.
k -n alice delete table.widgets.templates.krateo.io showback-usage >/dev/null
waitFor 90 sh -c "kubectl -n alice get table.widgets.templates.krateo.io showback-usage" && pass "a deleted widget is regenerated (synchronize)" || fail "widget not regenerated"
k -n alice patch rolebinding showback-page-reader --type=json -p '[{"op":"replace","path":"/subjects/0/name","value":"mallory"}]' >/dev/null
waitFor 90 sh -c "[ \"\$(kubectl -n alice get rolebinding showback-page-reader -o jsonpath='{.subjects[0].name}')\" = alice ]" && pass "a RoleBinding edited to another user is put back to the label's user" || fail "RoleBinding stayed: $(k -n alice get rolebinding showback-page-reader -o jsonpath='{.subjects[0].name}')"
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
waitFor 120 sh -c "[ \"\$(kubectl -n tenant-erin get $PAGE_KINDS -o name | wc -l)\" -eq 15 ] && kubectl -n tenant-erin get rolebinding showback-page-reader" && pass "with the grants back, tenant-erin gets its page (so the refusal was the grants)" || fail "tenant-erin: $(page_count tenant-erin)"

echo; [ "$FAILS" -gt 0 ] && { echo "$FAILS check(s) failed"; exit 1; }; echo "platform pieces proven on kind"
