#!/usr/bin/env bash
# Checks the Budget CRD against a real API server: what is accepted, what is refused, what cannot be changed. Needs kubectl on a cluster
# (a throw-away kind cluster) and helm, python3 with PyYAML. Usage: hack/budgets/admission.sh   (KUBECONFIG set)
# The refusals come from the CRD's own rules; this script also looks at whether a typed value comes back in the message.
set -u
cd "$(dirname "$0")/../.."
fails=0
SENT="SENTINEL-4c1e"
WORK=$(mktemp -d); trap 'rm -rf "$WORK"' EXIT
helm template t helm/showback --set clickhouse.address=ch.example.test:9000 --set compositionShowback.enabled=true --show-only templates/crds.yaml > "$WORK/crds-all.yaml" 2>"$WORK/helm.err" || { cat "$WORK/helm.err"; exit 1; }
python3 - "$WORK" <<'PY'
import sys, yaml
d = sys.argv[1]
docs = [x for x in yaml.safe_load_all(open(d + "/crds-all.yaml")) if x]
b = [x for x in docs if x["metadata"]["name"] == "budgets.showback.krateo.io"]
assert len(b) == 1, len(docs)
yaml.safe_dump(b[0], open(d + "/budget-crd.yaml", "w"))
PY
kubectl apply -f "$WORK/budget-crd.yaml" >"$WORK/crd.out" 2>&1 || { cat "$WORK/crd.out"; echo "FAIL the CRD itself is refused (a rule may exceed the cost budget)"; exit 1; }
kubectl wait --for=condition=Established crd/budgets.showback.krateo.io --timeout=60s >/dev/null
kubectl create namespace krateo-system >/dev/null 2>&1 || true

# $1 name  $2 'ok' or 'refused'  $3 manifest spec (yaml under spec:)  [$4 a typed text that must NOT come back in the refusal]
try() {
  local name=$1 want=$2 spec=$3 marker=${4:-}
  local out rc
  out=$(printf 'apiVersion: showback.krateo.io/v1alpha1\nkind: Budget\nmetadata: {name: %s, namespace: krateo-system}\nspec:\n%s\n' "$name" "$spec" | kubectl apply -f - 2>&1); rc=$?
  if [ "$want" = ok ] && [ $rc -eq 0 ]; then echo "PASS accepted: $name"
  elif [ "$want" = refused ] && [ $rc -ne 0 ]; then
    if [ -n "$marker" ] && printf '%s' "$out" | grep -qF -- "$marker"; then echo "FAIL refused but repeats the typed value: $name :: $out"; fails=$((fails+1))
    else echo "PASS refused: $name :: $(printf '%s' "$out" | tr '\n' ' ' | cut -c1-200)"; fi
  else echo "FAIL $name wanted $want, kubectl rc=$rc :: $out"; fails=$((fails+1)); fi
}
try tenant-ok ok "  scope: {kind: tenant, name: acme}
  limit: \"100\"
  currency: EUR
  thresholds: [50, 80, 100]"
try tag-ok ok "  scope: {kind: tag, tagKey: team, tagValue: blue}
  limit: \"10.5\"
  currency: USD
  thresholds: [100]"
try org-ok ok "  scope: {kind: org, name: default}
  limit: \"1\"
  currency: EUR
  thresholds: [1, 1000]"
try blueprint-ok ok "  scope: {kind: blueprint, name: web-app}
  limit: \"100\"
  currency: EUR
  thresholds: [50, 80, 100]"
try five-thresholds ok "  scope: {kind: tenant, name: five}
  limit: \"1\"
  currency: EUR
  thresholds: [10, 20, 30, 40, 50]"
try tag-no-value refused "  scope: {kind: tag, tagKey: $SENT}
  limit: \"100\"
  currency: EUR
  thresholds: [50]" "$SENT"
try tag-with-name refused "  scope: {kind: tag, name: $SENT, tagKey: k, tagValue: v}
  limit: \"100\"
  currency: EUR
  thresholds: [50]" "$SENT"
try tenant-no-name refused "  scope: {kind: tenant}
  limit: \"100\"
  currency: EUR
  thresholds: [50]"
# the sentence the cluster gives for a missing name (the portal form asks for it first, but the API is open to other clients)
msg=$(printf 'apiVersion: showback.krateo.io/v1alpha1\nkind: Budget\nmetadata: {name: tenant-no-name-msg, namespace: krateo-system}\nspec:\n  scope: {kind: tenant}\n  limit: "100"\n  currency: EUR\n  thresholds: [50]\n' | kubectl apply -f - 2>&1)
if printf '%s' "$msg" | grep -qF "an org, tenant or blueprint scope needs a name and no tag fields."; then echo "PASS tenant without a name: the cluster says 'A tag scope needs tagKey and tagValue and no name; an org, tenant or blueprint scope needs a name and no tag fields.'"; else echo "FAIL tenant without a name: unexpected sentence :: $msg"; fails=$((fails+1)); fi
try tenant-with-tag refused "  scope: {kind: tenant, name: acme, tagKey: $SENT, tagValue: v}
  limit: \"100\"
  currency: EUR
  thresholds: [50]" "$SENT"
try unknown-kind refused "  scope: {kind: $SENT, name: x}
  limit: \"100\"
  currency: EUR
  thresholds: [50]"
try limit-zero refused "  scope: {kind: tenant, name: zero}
  limit: \"0\"
  currency: EUR
  thresholds: [100]"
try limit-zero-decimal refused "  scope: {kind: tenant, name: zero2}
  limit: \"0.000\"
  currency: EUR
  thresholds: [100]"
try limit-negative refused "  scope: {kind: tenant, name: neg}
  limit: \"-7.77\"
  currency: EUR
  thresholds: [100]" "-7.77"
try limit-text refused "  scope: {kind: tenant, name: txt}
  limit: \"$SENT\"
  currency: EUR
  thresholds: [100]" "$SENT"
try currency-lower refused "  scope: {kind: tenant, name: cur}
  limit: \"1\"
  currency: xqz
  thresholds: [100]" "xqz"
try period-week refused "  scope: {kind: tenant, name: wk}
  period: week
  limit: \"1\"
  currency: EUR
  thresholds: [100]"
try no-thresholds refused "  scope: {kind: tenant, name: nt}
  limit: \"1\"
  currency: EUR
  thresholds: []"
try six-thresholds refused "  scope: {kind: tenant, name: six}
  limit: \"1\"
  currency: EUR
  thresholds: [10, 20, 30, 40, 50, 60]"
try threshold-zero refused "  scope: {kind: tenant, name: tz}
  limit: \"1\"
  currency: EUR
  thresholds: [0, 50]"
try threshold-high refused "  scope: {kind: tenant, name: th-high}
  limit: \"1\"
  currency: EUR
  thresholds: [50, 1731]" "1731"
try thresholds-descending refused "  scope: {kind: tenant, name: desc}
  limit: \"1\"
  currency: EUR
  thresholds: [191, 137]" "191"
try thresholds-repeated refused "  scope: {kind: tenant, name: rep}
  limit: \"1\"
  currency: EUR
  thresholds: [137, 137]" "137"

# The default period.
p=$(kubectl -n krateo-system get budget tenant-ok -o jsonpath='{.spec.period}')
if [ "$p" = month ]; then echo "PASS the period defaults to month"; else echo "FAIL the period is '$p'"; fails=$((fails+1)); fi

# Immutable: scope and currency. Changeable: limit, thresholds, description.
patch() { kubectl -n krateo-system patch budget "$1" --type merge -p "$2" 2>&1; }
o=$(patch tenant-ok '{"spec":{"scope":{"name":"other"}}}'); if [ $? -ne 0 ]; then echo "PASS scope.name cannot be changed :: $(echo "$o" | tr '\n' ' ' | cut -c1-160)"; else echo "FAIL scope.name was changed"; fails=$((fails+1)); fi
o=$(patch tag-ok '{"spec":{"scope":{"tagValue":"red"}}}'); if [ $? -ne 0 ]; then echo "PASS scope.tagValue cannot be changed"; else echo "FAIL scope.tagValue was changed"; fails=$((fails+1)); fi
o=$(patch tenant-ok '{"spec":{"currency":"USD"}}'); if [ $? -ne 0 ]; then echo "PASS currency cannot be changed :: $(echo "$o" | tr '\n' ' ' | cut -c1-160)"; else echo "FAIL currency was changed"; fails=$((fails+1)); fi
o=$(patch tenant-ok '{"spec":{"limit":"250","thresholds":[60,90],"description":"changed"}}'); if [ $? -eq 0 ]; then echo "PASS limit, thresholds and description can be changed"; else echo "FAIL a change of the limit was refused :: $o"; fails=$((fails+1)); fi
o=$(patch tenant-ok '{"spec":{"limit":"0"}}'); if [ $? -ne 0 ]; then echo "PASS an edit to a zero limit is refused"; else echo "FAIL a zero limit was accepted by an edit"; fails=$((fails+1)); fi

echo; echo "$fails failure(s)"; [ "$fails" -eq 0 ]
