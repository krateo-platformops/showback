#!/usr/bin/env bash
# Stage 2 of the budget notices, on a disposable kind cluster (never run it on a cluster that matters; it creates and deletes its own).
#
#   PART A  the Kyverno policy: a Budget becomes ONE Alert PER THRESHOLD; the set follows the thresholds; the Alerts go with the Budget; the
#           Alert's query holds the Budget's UID and the threshold number and nothing a person typed; only admins write a Budget.
#   PART B  the whole path with the real parts: the real notifier writes the Event; the collector (an Events watch) carries it into
#           otel_logs; the Alert of THAT budget and threshold fires in a real HyperDX, through the real alert-provider, and no other does
#           (planted controls: the other threshold of the same budget, and the same thresholds of another budget); a second threshold
#           crossed while the first is still firing is a firing of its own; an Alert of this kind opens no Incident.
# Needs on the machine: docker, kind, kubectl, helm, go (the version in go.mod), python3 with PyYAML. Outbound web only (ghcr.io, github.com,
# docker hub, get.helm.sh). No password is set by a person: the HyperDX admin's is made here at random and only written to a Secret on the
# disposable cluster.
#   bash hack/budgets/stage2/run.sh        (output: PASS/FAIL lines; the cluster is deleted on exit)
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); ROOT=$(cd "$HERE/../../.." && pwd)
W=${W:-/tmp/budget-stage2}; mkdir -p "$W"
AP=${AP:-0.2.111}; IPC=${IPC:-0.22.0}; CLICKSTACK_VERSION=${CLICKSTACK_VERSION:-3.8.0}
KIND_NODE_IMAGE=${KIND_NODE_IMAGE:-mirror.gcr.io/kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed}
REPO=oci://ghcr.io/krateo-platformops/charts
CLUSTER=budget-s2; KC=$W/kubeconfig
FAILS=0; N=0
pass() { N=$((N+1)); echo "PASS  $*"; }; fail() { N=$((N+1)); FAILS=$((FAILS+1)); echo "FAIL  $*"; }
ts() { date -u +%H:%M:%SZ; }
k() { kubectl --kubeconfig "$KC" "$@"; }
H() { helm --kubeconfig "$KC" "$@"; }
# A platform admin, as the chart binds them (group admins): the chart's own admin ClusterRole carries the rights, the policy lets them write.
ka() { kubectl --kubeconfig "$KC" --as=ops --as-group=admins "$@"; }
SUDO=""; docker ps >/dev/null 2>&1 || SUDO=sudo
kindc() { if [ -n "$SUDO" ]; then sudo env PATH="$PATH" kind "$@"; else kind "$@"; fi; }
cleanup() { [ -n "${PROXYPID:-}" ] && kill "$PROXYPID" 2>/dev/null; kindc delete cluster --name "$CLUSTER" >/dev/null 2>&1; }; trap cleanup EXIT
period=$(date -u +%Y-%m)

echo "== cluster ($(ts))"
kindc get clusters 2>/dev/null | grep -qx "$CLUSTER" && { echo "cluster $CLUSTER exists and is not ours"; exit 1; }
kindc create cluster --name "$CLUSTER" --image "$KIND_NODE_IMAGE" --kubeconfig "$KC" --wait 300s >/dev/null 2>&1 || { echo "kind create failed"; exit 2; }
sudo chown "$(id -u)" "$KC" 2>/dev/null; chmod 600 "$KC"
k create ns krateo-system >/dev/null

echo "== Kyverno 3.9.2 ($(ts))"
H upgrade --install kyverno oci://ghcr.io/kyverno/charts/kyverno --version 3.9.2 -n kyverno --create-namespace --wait --timeout 8m >/dev/null 2>&1 || { echo "kyverno install failed"; exit 2; }
for d in kyverno-admission-controller kyverno-background-controller kyverno-cleanup-controller kyverno-reports-controller; do k -n kyverno rollout status "deployment/$d" --timeout=180s >/dev/null || { echo "$d not ready"; exit 2; }; done
t0=$SECONDS
until k -n kyverno get endpointslices -l kubernetes.io/service-name=kyverno-svc -o jsonpath='{.items[*].endpoints[*].conditions.ready}' | grep -q true; do [ $((SECONDS-t0)) -lt 180 ] || { echo "kyverno-svc not ready"; exit 2; }; sleep 2; done
# Ready is when Kyverno SERVES: the policy webhook also answers a server-side dry run (hack/wait-kyverno-ready.sh), before the policies are applied.
bash "$ROOT/hack/wait-kyverno-ready.sh" kubectl --kubeconfig "$KC" || exit 2

echo "== data stack, HyperDX, alert-provider $AP ($(ts))"
k apply -f "$HERE/stack.yaml" >/dev/null
k -n hdx-proof rollout status deploy/clickhouse deploy/mongo deploy/otel-collector --timeout 900s >/dev/null || { echo "stack not ready"; exit 2; }
curl -fsSL --retry 3 -o "$W/cs.tgz" "https://github.com/ClickHouse/ClickStack-helm-charts/releases/download/clickstack-$CLICKSTACK_VERSION/clickstack-$CLICKSTACK_VERSION.tgz" || { echo "clickstack download failed"; exit 2; }
mkdir -p "$W/cs" && tar -xzf "$W/cs.tgz" -C "$W/cs"
H upgrade --install hdx "$W/cs/clickstack" -n hdx-proof -f "$HERE/clickstack-values.yaml" --wait --timeout 20m >/dev/null || { echo "HyperDX not ready"; k -n hdx-proof get pods; exit 2; }
APPSVC=$(k -n hdx-proof get svc -o name | grep -E 'clickstack-app$|clickstack$' | head -1 | cut -d/ -f2)
[ -n "$APPSVC" ] || { echo "no HyperDX app Service"; exit 2; }
SEL=$(k -n hdx-proof get svc "$APPSVC" -o json | python3 -I -c 'import json,sys; print(json.dumps(json.load(sys.stdin)["spec"]["selector"]))')
python3 -I -c "import json,sys; print(json.dumps({'apiVersion':'v1','kind':'Service','metadata':{'name':'hdx-api','namespace':'hdx-proof'},'spec':{'selector':json.loads(sys.argv[1]),'ports':[{'name':'api','port':8000,'targetPort':8000}]}}))" "$SEL" | k apply -f - >/dev/null
k -n krateo-system create service externalname krateo-clickstack --external-name "$APPSVC.hdx-proof.svc.cluster.local" >/dev/null
k -n krateo-system create service externalname krateo-clickstack-api --external-name "hdx-api.hdx-proof.svc.cluster.local" >/dev/null
python3 -I -c "import secrets; print('Kp9!' + secrets.token_urlsafe(18))" | { read -r PW; k -n krateo-system create secret generic hyperdx-admin-creds --from-literal=email=admin@budget.test --from-literal=password="$PW" >/dev/null; unset PW; }
H install ap-crds $REPO/alert-provider-crds --version $AP -n krateo-system >/dev/null || { echo "alert CRDs install failed"; exit 2; }
H install ip-crds $REPO/incident-provider-crds --version $IPC -n krateo-system >/dev/null || { echo "incident CRDs install failed"; exit 2; }
k wait --for condition=Established crd --all --timeout 120s >/dev/null || { echo "CRDs not established"; exit 2; }
H upgrade --install ap $REPO/alert-provider --version $AP -n krateo-system --set config.reconcileInterval=15 --wait --timeout 10m >"$W/ap.log" 2>&1 || { echo "alert-provider install failed"; tail -5 "$W/ap.log"; exit 2; }
k -n krateo-system wait --for=condition=Available deploy/krateo-alert-provider --timeout 300s >/dev/null 2>&1
echo "   alert-provider image: $(k -n krateo-system get deploy krateo-alert-provider -o jsonpath='{.spec.template.spec.containers[0].image}')"

echo "== the showback chart's budget pieces ($(ts))"
rm -rf "$W/chart"; mkdir -p "$W/chart"; cp -R "$ROOT/helm/showback" "$W/chart/showback"; find "$W/chart" -name '._*' -delete
sed -i "s/CHART_VERSION/0.0.0-ci/g" "$W/chart/showback/Chart.yaml" "$W/chart/showback/values.yaml"
H template t "$W/chart/showback" -f "$W/chart/showback/ci/render-values.yaml" -n krateo-system \
  --set compositionShowback.enabled=true --set compositionShowback.budgets.enabled=true --set compositionShowback.budgets.alerts.enabled=true \
  --api-versions policies.kyverno.io/v1/GeneratingPolicy --api-versions policies.kyverno.io/v1/ValidatingPolicy --api-versions observability.krateo.io/v1alpha1/Alert \
  --show-only templates/crds.yaml --show-only templates/budgets-policies.yaml --show-only templates/budgets-alerts-policy.yaml --show-only templates/composition-rbac.yaml > "$W/rendered.yaml" || { echo "render failed"; exit 2; }
k apply -f "$W/rendered.yaml" >"$W/apply.out" 2>&1 || { echo "apply failed"; cat "$W/apply.out"; exit 2; }
k wait --for condition=Established crd/budgets.showback.krateo.io --timeout 60s >/dev/null
for i in $(seq 1 60); do
  r1=$(k get gpol showback-budget-alerts -o jsonpath='{.status.conditionStatus.ready}' 2>/dev/null); r2=$(k get vpol showback-budget-admin-only -o jsonpath='{.status.conditionStatus.ready}' 2>/dev/null)
  [ "$r1" = true ] && [ "$r2" = true ] && break; sleep 3
done
[ "$r1" = true ] && [ "$r2" = true ] && pass "Kyverno serves both budget policies" || { fail "a budget policy is not ready (generate: $r1, admin: $r2)"; k get gpol,vpol -o json | python3 -I -c 'import json,sys; [print(i["kind"], i["metadata"]["name"], json.dumps(i.get("status"))[:700]) for i in json.load(sys.stdin)["items"]]'; }

budget() { # name thresholds-json [namespace]
  printf 'apiVersion: showback.krateo.io/v1alpha1\nkind: Budget\nmetadata: {name: %s, namespace: %s}\nspec:\n  scope: {kind: tenant, name: acme}\n  limit: "100"\n  currency: EUR\n  thresholds: %s\n' "$1" "${3:-krateo-system}" "$2"
}
alerts_of() { k -n krateo-system get alerts -o json | python3 -I -c '
import json,sys
b=sys.argv[1]
print(" ".join(sorted(a["metadata"]["name"] for a in json.load(sys.stdin)["items"] if a["metadata"].get("annotations",{}).get("showback.krateo.io/budget")==b)))' "$1"; }
wait_alerts() { # budget "expected names" seconds
  local got; for i in $(seq 1 $(( $3 / 3 ))); do got=$(alerts_of "$1"); [ "$got" = "$2" ] && return 0; sleep 3; done; echo "   have: '$got'  want: '$2'"; return 1
}
wait_alerts_has() { # budget name seconds
  for i in $(seq 1 $(( $3 / 3 ))); do alerts_of "$1" | grep -qw "$2" && return 0; sleep 3; done; return 1
}
spec_of() { k -n krateo-system get alert "$1" -o json; }

echo "== PART A: one Alert per threshold ($(ts))"
budget b1 '[50, 80, 100]' | ka apply -f - >/dev/null
wait_alerts b1 "budget-b1-t100 budget-b1-t50 budget-b1-t80" 120 && pass "three thresholds, three Alerts, named for the budget and the threshold" || fail "the Alerts of b1 are not the three expected"
UID1=$(k -n krateo-system get budget b1 -o jsonpath='{.metadata.uid}')
budget b2 '[50, 80]' | ka apply -f - >/dev/null
wait_alerts b2 "budget-b2-t50 budget-b2-t80" 120 && pass "a second budget gets its own two" || fail "the Alerts of b2 are not the two expected"
UID2=$(k -n krateo-system get budget b2 -o jsonpath='{.metadata.uid}')
python3 -I - "$(spec_of budget-b1-t80)" "$UID1" "$UID2" <<'PY' && pass "the Alert of b1/80 asks for the Events of b1's UID and threshold 80, nothing of b2, nothing typed" || fail "the Alert's spec is not as designed"
import json, sys
a = json.loads(sys.argv[1]); s = a["spec"]
w = s["where"]
assert sys.argv[2] in w and sys.argv[3] not in w, w
assert w.endswith("'showback.krateo.io/threshold') = '80'"), w
assert "BudgetThresholdCrossed" in w and "k8s-events" in w and "!= 'DELETED'" in w, w
for k, v in {"interval": "5m", "aggregation": "sum", "threshold": 1, "thresholdType": "above", "severity": "Low", "maintenancePolicy": "Ignore"}.items():
    assert s[k] == v, (k, s.get(k))
assert "80" in s["displayName"] and "b1" not in s["displayName"] and "b1" not in s["description"], s["displayName"]
assert a["metadata"]["annotations"]["showback.krateo.io/budget"] == "b1"
PY
sleep 20
ph=$(k -n krateo-system get alerts -o json | python3 -I -c 'import json,sys; print(sorted({(a.get("status") or {}).get("phase","") for a in json.load(sys.stdin)["items"]}))')
echo "   phases of the Alerts after 20 s: $ph"; echo "$ph" | grep -q Invalid && fail "an Alert is Invalid for alert-provider" || pass "alert-provider does not refuse the generated Alerts"

budget b1 '[50, 100, 200]' | ka apply -f - >/dev/null
wait_alerts_has b1 budget-b1-t200 120 && pass "thresholds 50,80,100 -> 50,100,200: the 200 Alert appears" || fail "no Alert for the added threshold"
sleep 30
if [ "$(alerts_of b1)" = "budget-b1-t100 budget-b1-t200 budget-b1-t50" ]; then pass "and the 80 Alert is removed (by Kyverno)"; else
  echo "   Kyverno alone leaves the Alert of the removed threshold 80: $(alerts_of b1)  [expected: its generate rule only knows the current list]"
  # the fix: showback's own AlertPruner (it knows the list). The Alerts carry the Budget's UID and the threshold as labels.
  [ "$(k -n krateo-system get alert budget-b1-t80 -o jsonpath='{.metadata.labels.showback\.krateo\.io/threshold}')" = 80 ] && pass "the stale Alert carries its threshold as a label" || fail "no threshold label on the Alert"
  PP=18002; k proxy --port=$PP >/dev/null 2>&1 & PPID2=$!; sleep 3
  U1=$(k -n krateo-system get budget b1 -o jsonpath='{.metadata.uid}')
  out=$( cd "$ROOT" && E2E_HOST="http://127.0.0.1:$PP" E2E_NAMESPACE=krateo-system E2E_UID=$U1 E2E_KEEP=50,100,200 GOFLAGS=-mod=readonly go test -count=1 -tags e2e -run TestE2EPrune ./internal/budget/ 2>&1 | tail -3 )
  kill $PPID2 2>/dev/null
  echo "$out" | grep -q "^ok " || fail "pruner: $out"
  # an Alert carries a finalizer of alert-provider (it removes the alert from HyperDX first), so the delete is complete a moment later
  if wait_alerts b1 "budget-b1-t100 budget-b1-t200 budget-b1-t50" 120; then pass "the pruner removed exactly the Alert of the removed threshold and left 50, 100, 200"; else fail "after the pruner: $(alerts_of b1)"; fi
  [ "$(alerts_of b2)" = "budget-b2-t50 budget-b2-t80" ] && pass "and left the other budget's Alerts alone" || fail "the pruner touched b2: $(alerts_of b2)"
fi
ka -n krateo-system delete budget b1 >/dev/null
wait_alerts b1 "" 120 && pass "deleting the budget deletes its Alerts (ownerReferences)" || { fail "the Alerts of a deleted budget stay"; k -n kyverno logs deploy/kyverno-background-controller --tail=300 2>&1 | grep -i "budget" | tail -8 | cut -c1-300; }
[ "$(alerts_of b2)" = "budget-b2-t50 budget-b2-t80" ] && pass "and not the other budget's" || fail "another budget's Alerts changed"

# who may write a Budget: RBAC alone would let this user through, so a refusal here is the policy's
k -n krateo-system create role budget-writer --verb=create,update,delete,get,list --resource=budgets.showback.krateo.io >/dev/null
k -n krateo-system create rolebinding budget-writer --role=budget-writer --group=tenants:acme >/dev/null
k create ns other >/dev/null
k create role budget-writer -n other --verb=create --resource=budgets.showback.krateo.io >/dev/null
k create rolebinding budget-writer -n other --role=budget-writer --group=tenants:acme >/dev/null
o=$(budget evil '[50]' | k --as=eve --as-group=tenants:acme apply -f - 2>&1); echo "$o" | grep -q "Only platform admins" && pass "a tenant user who RBAC lets create budgets is refused by the policy, with a fixed text" || fail "tenant write: $o"
echo "$o" | grep -q "tenants:acme\|eve" && fail "the refusal repeats who asked" || pass "the refusal repeats nothing that was typed or asserted"
o=$(budget elsewhere '[50]' other | ka apply -f - 2>&1); echo "$o" | grep -q "platform namespace" && pass "an admin's budget in another namespace is refused" || fail "other namespace: $o"
long=$(python3 -I -c 'print("n"*201)')
o=$(budget "$long" '[50]' | ka apply -f - 2>&1); echo "$o" | grep -q "at most 200" && pass "a 201-character name is refused" || fail "long name: $o"
[ -z "$(k -n krateo-system get alerts -o name | grep -E 'evil|elsewhere')" ] && pass "the refused budgets made no Alerts" || fail "a refused budget made Alerts"

echo "== PART B: Event -> log store -> HyperDX ($(ts))"
budget bud-a '[50, 80]' | ka apply -f - >/dev/null; budget bud-b '[50, 80]' | ka apply -f - >/dev/null
wait_alerts bud-a "budget-bud-a-t50 budget-bud-a-t80" 120 || fail "no Alerts for bud-a"; wait_alerts bud-b "budget-bud-b-t50 budget-bud-b-t80" 120 || fail "no Alerts for bud-b"
UIDA=$(k -n krateo-system get budget bud-a -o jsonpath='{.metadata.uid}')
synced() { k -n krateo-system get alert "$1" -o jsonpath='{.status.firstSyncedAt}' 2>/dev/null; }
state() { k -n krateo-system get alert "$1" -o jsonpath='{.status.state}' 2>/dev/null; }
ALL="budget-bud-a-t50 budget-bud-a-t80 budget-bud-b-t50 budget-bud-b-t80"
for a in $ALL; do for i in $(seq 1 60); do [ -n "$(synced $a)" ] && break; sleep 3; done; [ -n "$(synced $a)" ] && pass "$a is in HyperDX (synced)" || { fail "$a never synced"; k -n krateo-system get alert "$a" -o jsonpath='{.status}' | cut -c1-400; echo; }; done
echo "   states before any Event: $(for a in $ALL; do printf '%s=%s ' ${a#budget-} "$(state $a)"; done)"

notify() { # budget uid threshold [seq]
  ( cd "$ROOT" && E2E_SEQ=${4:-1} E2E_HOST="http://127.0.0.1:$PROXYPORT" E2E_NAMESPACE=krateo-system E2E_BUDGET=$1 E2E_UID=$2 E2E_PERIOD=$period E2E_THRESHOLD=$3 GOFLAGS=-mod=readonly go test -count=1 -tags e2e -run TestE2ENotify ./internal/budget/ 2>&1 | tail -3 )
}
ch() { k -n hdx-proof exec deploy/clickhouse -- clickhouse-client -q "$1" 2>&1; }
cnt() { # alert name -> rows its where matches in otel_logs
  local w; w=$(k -n krateo-system get alert "$1" -o jsonpath='{.spec.where}'); ch "SELECT count() FROM otel_logs WHERE $w"
}
PROXYPORT=18001; k proxy --port=$PROXYPORT >/dev/null 2>&1 & PROXYPID=$!; sleep 3
echo "   crossing bud-a at 50: the real notifier writes the Event ($(ts))"
out=$(notify bud-a "$UIDA" 50); echo "$out" | grep -q "^ok " && pass "the notifier wrote the Event into the cluster" || fail "notifier: $out"
tN=$(date +%s)
out=$(notify bud-a "$UIDA" 50); echo "$out" | grep -q "^ok " && pass "the same notice again (a repeat after a crash) is accepted" || fail "repeat notice: $out"
[ "$(k -n krateo-system get events --field-selector reason=BudgetThresholdCrossed -o name | wc -l)" = 1 ] && pass "and leaves exactly one Event" || fail "the repeat made another Event"
for i in $(seq 1 60); do [ "$(ch "SELECT count() FROM otel_logs WHERE ResourceAttributes['telemetry.source']='k8s-events' AND JSONExtractString(Body,'object','reason')='BudgetThresholdCrossed'")" -ge 1 ] 2>/dev/null && break; sleep 3; done
rows=$(ch "SELECT count() FROM otel_logs WHERE ResourceAttributes['telemetry.source']='k8s-events' AND JSONExtractString(Body,'object','reason')='BudgetThresholdCrossed'")
[ "$rows" -ge 1 ] 2>/dev/null && pass "the Event reached otel_logs ($rows row(s), $(( $(date +%s) - tN )) s after it was written)" || fail "the Event never reached otel_logs"
ch "SELECT Body FROM otel_logs WHERE JSONExtractString(Body,'object','reason')='BudgetThresholdCrossed' LIMIT 1" | cut -c1-700 | sed 's/^/   row: /'
for a in $ALL; do echo "   Alert $a: where matches $(cnt $a) row(s)"; done
[ "$(cnt budget-bud-a-t50)" = 1 ] && pass "the Alert of bud-a/50 matches the Event" || fail "bud-a/50 does not match its own Event"
[ "$(cnt budget-bud-a-t80)" = 0 ] && [ "$(cnt budget-bud-b-t50)" = 0 ] && [ "$(cnt budget-bud-b-t80)" = 0 ] && pass "CONTROLS: the other threshold of the same budget and the same thresholds of another budget match nothing" || fail "an Alert matches an Event that is not its own"

echo "   crossing bud-a at 80 too, in the same window as 50 ($(ts))"
out=$(notify bud-a "$UIDA" 80 2); echo "$out" | grep -q "^ok " && pass "second threshold written (notice number 2)" || fail "notifier: $out"
# the second Event reaches otel_logs through the collector like the first: wait for its row before asking what the Alerts match
for i in $(seq 1 60); do [ "$(cnt budget-bud-a-t80)" = 1 ] && break; sleep 3; done
for a in budget-bud-a-t50 budget-bud-a-t80; do echo "   Alert $a: where matches $(cnt $a) row(s)"; done
[ "$(cnt budget-bud-a-t80)" = 1 ] && pass "the Alert of bud-a/80 matches its own Event" || fail "bud-a/80 does not match its Event"
echo "   waiting for HyperDX to fire (each Alert is evaluated on its COMPLETED 5 minute window; up to 12 min) ($(ts))"
fire_wait() { # alert seconds -> prints seconds until ALERT, returns 1 on timeout
  local t=$SECONDS; while [ $((SECONDS - t)) -lt $2 ]; do [ "$(state $1)" = ALERT ] && { echo $((SECONDS - t)); return 0; }; sleep 10; done; return 1
}
if s=$(fire_wait budget-bud-a-t50 720); then pass "bud-a/50 fired $(( $(date +%s) - tN )) s after its Event"; else fail "bud-a/50 did not fire within 12 min of its Event"; fi
if s=$(fire_wait budget-bud-a-t80 720); then pass "bud-a/80 fired, while bud-a/50 is $(state budget-bud-a-t50)"; else fail "bud-a/80 did not fire within 12 min"; fi
echo "   states: $(for a in $ALL; do printf '%s=%s ' ${a#budget-} "$(state $a)"; done)"
[ "$(state budget-bud-a-t50)" = ALERT ] && [ "$(state budget-bud-a-t80)" = ALERT ] && pass "BOTH thresholds of one budget are ALERT at the same moment: a second threshold is a firing of its own" || echo "NOTE  not both ALERT at once (state is per window): t50=$(state budget-bud-a-t50) t80=$(state budget-bud-a-t80)"
[ "$(state budget-bud-b-t50)" != ALERT ] && [ "$(state budget-bud-b-t80)" != ALERT ] && pass "CONTROLS: the other budget's Alerts stayed quiet" || fail "the other budget's Alert fired"
echo "   HyperDX's view of bud-a/80: $(k -n krateo-system get alert budget-bud-a-t80 -o jsonpath='{.status.state} lastPushedAt={.status.lastPushedAt}')"
# armed again (a raised limit): the Alert returns to OK when its Event leaves the window, and a new notice of the same threshold fires it again
echo "   waiting for bud-a/50 to return to OK ($(ts))"
t=$SECONDS; while [ "$(state budget-bud-a-t50)" = ALERT ] && [ $((SECONDS - t)) -lt 720 ]; do sleep 10; done
[ "$(state budget-bud-a-t50)" = OK ] && pass "bud-a/50 returned to OK after $((SECONDS - t)) s, when its Event left the window" || fail "bud-a/50 stays $(state budget-bud-a-t50)"
out=$(notify bud-a "$UIDA" 50 3); echo "$out" | grep -q "^ok " && pass "bud-a/50 noticed again with notice number 3" || fail "notifier: $out"
if s=$(fire_wait budget-bud-a-t50 720); then pass "bud-a/50 fired again for notice number 3"; else fail "the second notice of bud-a/50 did not fire"; fi
[ "$(k -n krateo-system get events --field-selector reason=BudgetThresholdCrossed -o name | wc -l)" = 3 ] && pass "three notices, three Events (the repeat of notice 1 made none)" || fail "Event count is $(k -n krateo-system get events --field-selector reason=BudgetThresholdCrossed -o name | wc -l), not 3"
ni=$(k get incidents -A --no-headers 2>/dev/null | wc -l)
[ "$ni" = 0 ] && pass "no Incident was opened by a budget notice" || { fail "$ni Incident(s) exist"; k get incidents -A | head -5; }
echo "   conditions of bud-a/50: $(k -n krateo-system get alert budget-bud-a-t50 -o jsonpath='{range .status.conditions[*]}{.type}={.status}/{.reason} {end}')"

echo; echo "== $N checks, $FAILS failed ($(ts))"
exit $FAILS
