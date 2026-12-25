#!/usr/bin/env bash
# Waits until cert-manager SERVES, not until its manifest is applied or its webhook Deployment is rolled out: the three
# Deployments are Available, the webhook Service (cert-manager-webhook) has a ready endpoint, and the validating webhook answers a
# server-side dry run of a self-signed ClusterIssuer (that also proves the cainjector has put the CA into the webhook
# configuration). A script that applies an Issuer or a Certificate right after the install otherwise races the webhook. Every
# wait is bounded and names what it waited for; nothing is retried.
#
# Usage: hack/wait-cert-manager-ready.sh <kubectl command and its global flags...>
#        hack/wait-cert-manager-ready.sh --self-test
set -uo pipefail

if [ "${1:-}" = "--self-test" ]; then
  d="$(mktemp -d)"; trap 'rm -rf "$d"' EXIT
  run() { CERT_MANAGER_WAIT_DEPLOYMENT_S=1 CERT_MANAGER_WAIT_ENDPOINT_S=1 CERT_MANAGER_WAIT_WEBHOOK_S=1 bash "$0" "$d/kubectl" 2>&1; }
  printf '#!/bin/sh\nexit 1\n' > "$d/kubectl"; chmod +x "$d/kubectl"
  if out=$(run); then echo "self-test: a kubectl that fails everywhere was accepted"; exit 1; fi
  case "$out" in *"is not Available"*) echo "self-test ok";; *) echo "self-test: wrong message: $out"; exit 1;; esac
  printf '#!/bin/sh\ncase "$*" in *"wait --for"*) exit 0;; *"get endpointslices"*) echo false;; *) exit 1;; esac\n' > "$d/kubectl"
  if out=$(run); then echo "self-test: an endpoint that is not ready was accepted"; exit 1; fi
  case "$out" in *"no ready endpoint"*) echo "self-test ok (endpoint)";; *) echo "self-test: wrong message: $out"; exit 1;; esac
  printf '#!/bin/sh\ncase "$*" in *"wait --for"*) exit 0;; *"get endpointslices"*) echo true;; *) echo "connection refused"; exit 1;; esac\n' > "$d/kubectl"
  if out=$(run); then echo "self-test: a webhook that refuses was accepted"; exit 1; fi
  case "$out" in *"webhook did not answer"*) echo "self-test ok (webhook)";; *) echo "self-test: wrong message: $out"; exit 1;; esac
  exit 0
fi

[ "$#" -ge 1 ] || { echo "usage: $0 <kubectl command and flags...> | --self-test" >&2; exit 2; }
KUBECTL=("$@")
dep_s="${CERT_MANAGER_WAIT_DEPLOYMENT_S:-240}"; ep_s="${CERT_MANAGER_WAIT_ENDPOINT_S:-120}"; wh_s="${CERT_MANAGER_WAIT_WEBHOOK_S:-180}"

for dep in cert-manager cert-manager-cainjector cert-manager-webhook; do
  "${KUBECTL[@]}" -n cert-manager wait --for=condition=Available "deployment/$dep" --timeout="${dep_s}s" >/dev/null 2>&1 \
    || { echo "FAIL cert-manager: deployment/$dep is not Available within ${dep_s}s"; exit 1; }
done
echo "PASS cert-manager: the controller, the cainjector and the webhook are Available"

end=$((SECONDS + ep_s))
until "${KUBECTL[@]}" -n cert-manager get endpointslices -l kubernetes.io/service-name=cert-manager-webhook \
        -o jsonpath='{.items[*].endpoints[*].conditions.ready}' 2>/dev/null | grep -q true; do
  [ "$SECONDS" -lt "$end" ] || { echo "FAIL cert-manager: cert-manager-webhook has no ready endpoint within ${ep_s}s"; exit 1; }
  sleep 2
done
echo "PASS cert-manager: cert-manager-webhook has a ready endpoint"

probe() {
  "${KUBECTL[@]}" apply --dry-run=server -f - 2>&1 <<'YAML'
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata: {name: readiness-probe}
spec: {selfSigned: {}}
YAML
}
end=$((SECONDS + wh_s)); n=0
until out=$(probe); do
  n=$((n + 1))
  [ "$SECONDS" -lt "$end" ] || { echo "FAIL cert-manager: the webhook did not answer a server-side dry run within ${wh_s}s: $(head -c 300 <<<"$out")"; exit 1; }
  sleep 2
done
echo "PASS cert-manager: the webhook answers (after $n refused probes)"
