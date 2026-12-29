#!/usr/bin/env bash
# The per-tenant GeneratingPolicies against Kyverno's per-request CEL cost budget, end to end on a disposable kind cluster.
#
#   usage: KUBECONFIG=<disposable kind cluster> SNOWPLOW=<snowplow checkout> OLD_CHART=<chart directory of the last release> \
#          [FRONTEND_CRDS=<unpacked frontend-crds chart>] [TENANTS=120] [OLD_TENANTS=15] hack/kind/tenant-policy-budget-e2e.sh
#
# Expects stock Kyverno 3.9.2 (application 1.19.2) installed with the background controller env BACKGROUND_SCAN_INTERVAL=3m
# (`backgroundController.extraEnvVars`) and `features.logging.verbosity=3`: the background controller re-queues every GeneratingPolicy once per scan interval (one hour by
# default; the same burst, only more often here) and logs that at verbosity 3. The background controller also needs
# `backgroundController.resources.limits.memory=1Gi`: at the default 128Mi it is OOM-killed while it watches 120 tenants x 45 objects
# (Kyverno's own footprint, not the budget under test), and the extra args clientRateLimitQPS=200 clientRateLimitBurst=400: at the
# default 20 QPS the 120 x 45 objects of one scan take longer than the 3 minute interval, update requests pile up and a new namespace
# waits behind them (throughput, not the budget under test; at the default hourly interval the default QPS keeps up).
#
# Why: Kyverno's background controller charges every CEL evaluation of ONE UpdateRequest (up to 100 trigger namespaces, pkg/policy/
# updaterequest.go generateBatchSize) to ONE budget of 3,000,000 units (pkg/background/gpol/generate_controller.go ProcessUR,
# pkg/cel/requestbudget). A policy that parses a 20 KB JSON string in CEL costs ~277,000 units per namespace, so the eleventh
# namespace of a request fails with "cel: per-request cost budget exceeded" and is neither generated nor kept in sync.
#
# Proves:
#   1. NEGATIVE CONTROL: the policies of the last release (OLD_CHART), with OLD_TENANTS namespaces, log the budget error and leave
#      namespaces without their objects. If this does not happen the rest proves nothing and the script fails.
#   2. the policies of this chart, with TENANTS namespaces (more than one UpdateRequest of 100 triggers): zero budget errors in the
#      background controller log across several scan intervals; every namespace holds every generated object;
#   3. what Kyverno generated for two tenants is, field for field, what this chart's policies declare (CARRIER FIDELITY: the policies' own
#      templates expanded offline, as the apiserver would store them; nothing is excluded by name; two planted controls must fail). Whether
#      the declared content is right is not this test's question: the portal tests and the tenant grant review (hack/grants) own that;
#   4. a deleted generated object comes back (synchronize); a changed page template reaches every namespace; a namespace
#      created after the policies gets its objects.
# Nothing here needs a credential: it creates only namespaces, policies and the generated objects, in the cluster of KUBECONFIG.
set -uo pipefail
HERE="$(cd "$(dirname "$0")/../.." && pwd)"
: "${KUBECONFIG:?point KUBECONFIG at a disposable kind cluster}" "${SNOWPLOW:?snowplow checkout}" "${OLD_CHART:?chart directory of the last release}"
TENANTS=${TENANTS:-120}
OLD_TENANTS=${OLD_TENANTS:-15}
S="$(mktemp -d)"; trap '[ -n "${FOLLOW_PID:-}" ] && kill "$FOLLOW_PID" 2>/dev/null; rm -rf "$S"' EXIT
export KUBECONFIG
FAILS=0
pass() { echo "PASS  $*"; }
fail() { echo "FAIL  $*"; FAILS=$((FAILS+1)); }
step() { echo; echo "== $* =="; }
abort() { echo "ABORT $*"; echo "$FAILS check(s) failed"; exit 1; }
PY() { python3 -I "$HERE/hack/kind/tenant_objects.py" "$@"; }
# The kubelet rotates a container log at 10 MiB and the background controller logs far more than that while it generates, so a `kubectl
# logs` read at the end would miss old lines (a budget error among them). The log of the current pod is followed into a file from the
# moment the pod starts; `follow` is called after every restart of the pod and starts a new file.
FOLLOW=0
follow() {
  [ -n "${FOLLOW_PID:-}" ] && kill "$FOLLOW_PID" 2>/dev/null
  FOLLOW=$((FOLLOW+1)); : > "$S/bg.$FOLLOW.log"
  local pod; pod=$(kubectl -n kyverno get pods -l app.kubernetes.io/component=background-controller --sort-by=.metadata.creationTimestamp -o name | tail -1)
  kubectl -n kyverno logs -f --tail=-1 "$pod" >> "$S/bg.$FOLLOW.log" 2>&1 &
  FOLLOW_PID=$!
}
bglog() { cat "$S/bg.$FOLLOW.log"; }
budget_errors() { bglog | grep -c 'cost budget' || true; }

render() {  # render CHART_DIR OUT [extra helm args]: the ClusterRoles Kyverno aggregates and every GeneratingPolicy of the chart
  local c=$1 out=$2; shift 2
  helm template t "$c" -n krateo-system --set clickhouse.address=clickhouse.krateo-system.svc:9000 --api-versions policies.kyverno.io/v1/GeneratingPolicy --api-versions policies.kyverno.io/v1/ValidatingPolicy \
    --api-versions policies.kyverno.io/v1/MutatingPolicy --set tenantView.enabled=true --set portal.enabled=true --set compositionShowback.enabled=true \
    --set compositionShowback.charges.policies.enabled=true --set portal.composition.enabled=true "$@" \
    | python3 -I -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and (d["kind"] == "GeneratingPolicy" or (d["kind"] == "ClusterRole" and any(k.startswith("rbac.kyverno.io/aggregate-to-") for k in d["metadata"].get("labels", {})))):
        print("---"); print(yaml.safe_dump(d))
' > "$out"
}
stamp() {  # stamp SRC DST
  cp -r "$1" "$2"; rm -rf "$2/tests"
  sed -i.bak 's/CHART_VERSION/0.0.0-e2e/g' "$2/Chart.yaml" "$2/values.yaml"; rm -f "$2"/*.bak
}
mkns() {  # mkns NAME USER
  kubectl create ns "$1" >/dev/null && kubectl label ns "$1" krateo.io/tenant=true "krateo.io/tenant-user=$2" >/dev/null
}
tenants_file() {  # tenants_file N: tenant-a/alice, tenant-b/bob, then t-001/user-001 ...
  { echo "tenant-a alice"; echo "tenant-b bob"; for i in $(seq 1 $(($1-2))); do printf 't-%03d user-%03d\n' "$i" "$i"; done; } > "$S/tenants.tsv"
}
create_tenants() { while read -r ns user; do mkns "$ns" "$user"; done < "$S/tenants.tsv"; }
live() { kubectl get "$KINDS" -A -o json > "$S/live.json" 2>"$S/live.err"; }
missing() { live || { cat "$S/live.err"; echo 999999; return; }; PY missing "$1" "$S/tenants.tsv" "$S/live.json" 2>"$S/missing.txt"; }
wait_all() {  # wait_all RENDERED TIMEOUT: until every namespace of tenants.tsv holds every object
  local t0=$SECONDS m
  while :; do
    m=$(missing "$1")
    [ "$m" = 0 ] && return 0
    [ $((SECONDS-t0)) -lt "$2" ] || { echo "still missing $m objects after ${2}s:"; cat "$S/missing.txt"; return 1; }
    sleep 5
  done
}
reset() {  # delete the policies, the tenants and what they generated; a fresh background controller (a fresh log)
  kubectl delete generatingpolicies.policies.kyverno.io --all >/dev/null 2>&1
  kubectl delete ns -l krateo.io/tenant=true --wait=true --timeout=600s >/dev/null 2>&1
  kubectl delete clusterrole -l app.kubernetes.io/name=showback >/dev/null 2>&1
  kubectl -n kyverno rollout restart deploy/kyverno-background-controller >/dev/null
  kubectl -n kyverno rollout status deploy/kyverno-background-controller --timeout=300s >/dev/null
  follow
}
apply_policies() {  # apply_policies RENDERED: Kyverno checks the grants when a policy is created, so the ClusterRoles go first
  kubectl apply --server-side --force-conflicts -f "$1" >/dev/null 2>"$S/apply.err" && return 0
  sleep 20; kubectl apply --server-side --force-conflicts -f "$1" >/dev/null || { cat "$S/apply.err"; return 1; }
}

step "0. Charts: the last release (OLD_CHART) and this one, same stamped version"
stamp "$OLD_CHART" "$S/old"; stamp "$HERE/helm/showback" "$S/new"
render "$S/old" "$S/old.yaml"; render "$S/new" "$S/new.yaml"
grep -q 'json.unmarshal' "$S/old.yaml" && pass "OLD_CHART carries the json.unmarshal page (the case under test)" || abort "OLD_CHART is not the json.unmarshal policy: wrong release"
grep -q 'json.unmarshal' "$S/new.yaml" && fail "this chart still carries json.unmarshal" || pass "this chart's policies hold no json.unmarshal"
KINDS=$(PY kinds "$S/new.yaml")
echo "generated kinds: $KINDS"

step "1. CRDs, and Kyverno restarted after them (it maps the kinds it generates when it starts)"
RA=$(ls "$SNOWPLOW/go/snowplow/crds/templates.krateo.io_restactions.yaml" "$SNOWPLOW/crds/templates.krateo.io_restactions.yaml" 2>/dev/null | head -1)
[ -n "$RA" ] && kubectl apply --server-side -f "$RA" >/dev/null && pass "RESTAction CRD" || abort "RESTAction CRD"
FLOOR=$(sed -n 's/^ *krateo.io\/requires-frontend-crd: *"*>= *\([0-9.]*\).*/\1/p' "$HERE/helm/showback/Chart.yaml" | head -1)
[ -n "$FLOOR" ] || abort "no frontend-crd floor in Chart.yaml"
if [ -z "${FRONTEND_CRDS:-}" ]; then
  helm pull oci://ghcr.io/krateo-platformops/charts/frontend-crds --version "$FLOOR" --untar -d "$S/fc" >/dev/null 2>&1 || abort "frontend-crds $FLOOR"
  FRONTEND_CRDS="$S/fc/frontend-crds"
fi
helm template f "$FRONTEND_CRDS" | kubectl apply --server-side -f - >/dev/null && pass "frontend-crds $FLOOR" || abort "frontend-crds"
kubectl -n kyverno rollout restart deploy/kyverno-background-controller >/dev/null
kubectl -n kyverno rollout status deploy/kyverno-background-controller --timeout=300s >/dev/null || abort "background controller"
follow
for _ in $(seq 1 30); do L=$(bglog); grep -q 'setting the background scan interval.*3m' <<<"$L" && break; sleep 2; done
grep -q 'setting the background scan interval.*3m' <<<"$L" \
  && pass "background scan interval is 3m (the hourly burst, compressed)" || abort "Kyverno must be installed with BACKGROUND_SCAN_INTERVAL=3m on the background controller"

step "2. NEGATIVE CONTROL: the last release's policies, two tenants, then $OLD_TENANTS tenants that exist when the policies are applied"
tenants_file 2; create_tenants
apply_policies "$S/old.yaml" || abort "old policies"
wait_all "$S/old.yaml" 300 && pass "last release: two tenants get every object (the policies work while the request is small)" || fail "last release: two tenants did not get their objects"
# A namespace created AFTER the policy is generated from its own one-trigger request (admission), which is cheap and works. What fails is
# the request that carries many namespaces at once: the policy created or updated while tenants exist, and every background scan.
reset
tenants_file "$OLD_TENANTS"; create_tenants
apply_policies "$S/old.yaml" || abort "old policies"
t0=$SECONDS
until [ "$(budget_errors)" -gt 0 ]; do [ $((SECONDS-t0)) -lt 420 ] || break; sleep 5; done
OLD_ERR=$(bglog | grep 'cost budget' | head -1)
[ -n "$OLD_ERR" ] && pass "last release logs the budget error: $(echo "$OLD_ERR" | cut -c1-400)" || fail "NEGATIVE CONTROL: the last release's policies did NOT produce a cost budget error with $OLD_TENANTS tenants: the fix below proves nothing"
# What the budget costs a tenant: every namespace of the request must be generated again when the page changes, and cannot be.
changed() { kubectl get flexes.widgets.templates.krateo.io -A -o jsonpath='{range .items[?(@.metadata.name=="page-showback")]}{.metadata.annotations.krateo\.io/nav-label}{"\n"}{end}' 2>/dev/null | grep -c 'Changed by the e2e'; }
render "$S/old" "$S/old2.yaml" --set-string portal.nav.label="Changed by the e2e"
kubectl apply --server-side --force-conflicts -f "$S/old2.yaml" >/dev/null
sleep 150
GOT=$(changed)
[ "$GOT" -lt "$OLD_TENANTS" ] && pass "last release: a changed page template reached only $GOT of $OLD_TENANTS namespaces after 150s (the rest hit the budget)" || fail "NEGATIVE CONTROL: the changed page reached all $OLD_TENANTS namespaces with the last release"

step "3. This chart: $TENANTS tenants that exist BEFORE the policies (generateExisting), a fresh Kyverno log"
reset
tenants_file "$TENANTS"; create_tenants
echo "$TENANTS tenant namespaces created"
SCANS0=$(bglog | grep -c 'reconciling generate and mutateExisting policies' || true)
apply_policies "$S/new.yaml" || abort "new policies"
if wait_all "$S/new.yaml" 900; then pass "all $TENANTS namespaces hold all $(PY expected "$S/new.yaml" tenant-a alice | wc -l | tr -d ' ') generated objects"; else fail "namespaces are missing generated objects"; fi
E=$(budget_errors); [ "$E" = 0 ] && pass "zero 'cost budget' errors in the background controller log after the first generation" || { fail "$E cost budget errors"; bglog | grep 'cost budget' | head -3; }

step "4. Carrier fidelity: what Kyverno generated for two tenants is what the policies declare"
# The reference is the policies' own text expanded offline (templates as Kyverno renders them; the RESTAction literal evaluated), created in
# two scratch namespaces that no policy matches (ref-a, ref-b) so the apiserver stores them as it stores any object (CRD defaulting and
# pruning apply), and read back as tenant-a and tenant-b. Nothing is excluded. (A server-side dry run on the tenants' own objects is refused:
# Kyverno protects its generate labels.)
declared() {  # declared OUT [USER_OF_TENANT_A]: the declared objects of tenant-a and tenant-b, as the apiserver stores them
  PY objects "$S/new.yaml" ref-a "${2:-alice}" ref-b bob > "$S/declared.raw.json" || return 1
  for n in ref-a ref-b; do kubectl get ns "$n" >/dev/null 2>&1 || kubectl create ns "$n" >/dev/null || return 1; done
  kubectl apply --server-side --force-conflicts -f "$S/declared.raw.json" >/dev/null 2>"$S/declared.err" || { cat "$S/declared.err"; return 1; }
  kubectl get "$KINDS" -A -o json > "$S/declared.live.json" 2>"$S/declared.err" || { cat "$S/declared.err"; return 1; }
  PY rename "$S/declared.live.json" ref-a=tenant-a ref-b=tenant-b > "$1"
}
live
if declared "$S/declared.json"; then
  if PY compare "$S/declared.json" "$S/live.json" tenant-a tenant-b > "$S/objects.diff"; then
    pass "tenant-a and tenant-b: $(cat "$S/objects.diff") objects, identical to what the policies declare (diff empty)"
  else fail "what Kyverno generated differs from what the policies declare"; cat "$S/objects.diff"; fi
else fail "could not expand the declared objects"; fi
# PLANTED CONTROLS: the comparison must be able to fail.
# (a) a reference expanded for another user of tenant-a (the Role bindings, the RESTAction label and the paths carry the user).
if declared "$S/declared-wrong.json" mallory; then
  PY compare "$S/declared-wrong.json" "$S/live.json" tenant-a tenant-b > "$S/control-a.diff" \
    && fail "CONTROL (a): a reference for the wrong user of tenant-a compared equal: the comparison cannot fail" \
    || { pass "CONTROL (a): a reference for another user of tenant-a FAILS the comparison"; head -12 "$S/control-a.diff"; }
fi
# (b) a reference in which one tenant Role rule carries one more verb (what a policy edit not matched by the live objects looks like).
python3 -I - "$S/declared.json" "$S/declared-rule.json" <<'PYEOF'
import json, sys
d = json.load(open(sys.argv[1]))
role = next(i for i in d["items"] if i["kind"] == "Role" and i["metadata"]["namespace"] == "tenant-a")
role["rules"][0]["verbs"] = sorted(set(role["rules"][0]["verbs"]) | {"delete"})
json.dump(d, open(sys.argv[2], "w"))
print("control (b) edits Role", role["metadata"]["name"], "rule 0 ->", role["rules"][0])
PYEOF
PY compare "$S/declared-rule.json" "$S/live.json" tenant-a tenant-b > "$S/control-b.diff" \
  && fail "CONTROL (b): a reference with one more verb in one Role rule compared equal: the comparison cannot fail" \
  || { pass "CONTROL (b): one extra verb in one tenant Role rule FAILS the comparison"; head -12 "$S/control-b.diff"; }
kubectl delete ns ref-a ref-b --wait=false >/dev/null 2>&1 || true

step "5. A namespace created after the policies; a deleted object comes back"
mkns late-1 late-user-1 && mkns late-2 late-user-2 && echo "late-1 late-user-1" >> "$S/tenants.tsv" && echo "late-2 late-user-2" >> "$S/tenants.tsv"
wait_all "$S/new.yaml" 300 && pass "namespaces created after the policies get every object" || fail "late namespaces are missing objects"
kubectl -n t-005 delete role showback-page-reader >/dev/null; kubectl -n t-007 delete flexes.widgets.templates.krateo.io page-showback >/dev/null
kubectl -n tenant-b delete rolebinding showback-page-reader >/dev/null; kubectl -n t-100 delete restactions.templates.krateo.io showback-tenant >/dev/null
t0=$SECONDS
until [ "$(missing "$S/new.yaml")" = 0 ]; do [ $((SECONDS-t0)) -lt 180 ] || break; sleep 3; done
if [ "$(missing "$S/new.yaml")" = 0 ]; then pass "four deleted objects (Role, Flex, RoleBinding, RESTAction) were put back in $((SECONDS-t0))s"; else fail "deleted objects did not come back"; cat "$S/missing.txt"; fi

step "6. A changed page template reaches every namespace"
render "$S/new" "$S/new2.yaml" --set-string portal.nav.label="Changed by the e2e"
apply_policies "$S/new2.yaml" || abort "changed policies"
t0=$SECONDS
changed() { kubectl get flexes.widgets.templates.krateo.io -A -o jsonpath='{range .items[?(@.metadata.name=="page-showback")]}{.metadata.annotations.krateo\.io/nav-label}{"\n"}{end}' 2>/dev/null | grep -c 'Changed by the e2e'; }
WANT=$(wc -l < "$S/tenants.tsv" | tr -d ' ')
until [ "$(changed)" -ge "$WANT" ]; do [ $((SECONDS-t0)) -lt 900 ] || break; sleep 5; done
GOT=$(changed)
[ "$GOT" -ge "$WANT" ] && pass "the changed nav label reached $GOT of $WANT namespaces in $((SECONDS-t0))s" || fail "the changed template reached only $GOT of $WANT namespaces"

step "7. Several scan intervals later: still zero budget errors"
t0=$SECONDS; until [ $(( $(bglog | grep -c 'reconciling generate and mutateExisting policies') - SCANS0 )) -ge 3 ]; do [ $((SECONDS-t0)) -lt 900 ] || break; sleep 10; done
SCANS=$(( $(bglog | grep -c 'reconciling generate and mutateExisting policies') - SCANS0 ))
[ "$SCANS" -ge 3 ] && pass "the background controller re-queued every policy $SCANS times (scan interval 3m) since the policies were applied" || fail "only $SCANS scan intervals observed"
sleep 60
E=$(budget_errors); [ "$E" = 0 ] && pass "zero 'cost budget' errors in the background controller log for the whole run ($TENANTS+ namespaces, $SCANS scans)" || { fail "$E cost budget errors"; bglog | grep 'cost budget' | head -3; }
# Two requests may write the same object at once (the scan's and the policy update's): "the object has been modified" is Kubernetes'
# optimistic concurrency, retried by Kyverno, and has nothing to do with the budget. Any other evaluation failure is a failure here.
E=$(bglog | grep 'failed to evaluate policy' | grep -vc 'the object has been modified' || true)
[ "$E" = 0 ] && pass "zero 'failed to evaluate policy' lines (apart from write conflicts: $(bglog | grep -c 'the object has been modified' || true))" || { fail "$E 'failed to evaluate policy' lines"; bglog | grep 'failed to evaluate policy' | grep -v 'the object has been modified' | head -3; }
m=$(missing "$S/new2.yaml"); [ "$m" = 0 ] && pass "after the scans every namespace still holds every object" || fail "$m objects missing after the scans"

echo; echo "$FAILS check(s) failed"
[ "$FAILS" = 0 ]
