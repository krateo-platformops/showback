#!/bin/bash
# The JWKS CA option end to end, on a disposable Linux machine: unit tests, chart tests, then the real call against (A) a small https server
# with a private CA and (B) authn's https port in kind. Every step prints PASS or FAIL; one FAIL makes the script end red.
# usage: bash run.sh <dir holding showback.tgz>
# CI mode (the workflow .github/workflows/jwks-ca-e2e.yml): E2E_ONLY=1 SRC=<checkout> bash run.sh <work dir>. Only the steps that need the private CA and
# authn run (A, B, D); the unit, chart and arm C steps are the ci workflow's and the OVH run's. Go, helm, docker, kind and kubectl come from the runner.
set -u
W=${1:-/tmp/w}; R=$W/results; mkdir -p $R; FAILS=0
LAST=0
step() { local n=$1; shift; LAST=0; if "$@" >$R/$n.log 2>&1; then echo "PASS $n"; else LAST=1; echo "FAIL $n (see $n.log)"; tail -15 $R/$n.log; FAILS=$((FAILS+1)); fi; }
# a step the later ones cannot do without: when it is red the script ends there with one line, not with a dozen follow-up FAILs
need() { step "$@"; [ $LAST = 0 ] || { echo "STOP: $1 is red; every later step needs it"; echo "SUMMARY fails=$FAILS"; exit 1; }; }
planted() { false; }
step planted-failure-must-be-red planted   # proves a red step turns the script red; subtracted below
FAILS=$((FAILS-1)); echo "(the line above is the planted failure: expected FAIL)"

E2E_ONLY=${E2E_ONLY:-0}
if [ -n "${SRC:-}" ]; then cd $SRC || exit 2; else cd $W && tar xzf showback.tgz && cd showback || exit 2; fi
SHB=$(pwd)
# the test must have RUN once (not skipped, not twice) and passed: the count of its PASS line in the log is exactly 1
ran_once() { [ "$(grep -c -e '--- PASS: TestJWKSCAEndToEnd' "$1")" = 1 ] && ! grep -q -e '--- SKIP: TestJWKSCAEndToEnd' "$1"; }
: > $R/empty.log
step gate-control-empty-log-must-be-red bash -c '! { [ "$(grep -c -e "--- PASS: TestJWKSCAEndToEnd" '$R'/empty.log)" = 1 ]; }'
if [ $E2E_ONLY = 0 ]; then
step apt bash -c 'sudo apt-get update -qq && sudo apt-get install -y -qq docker.io python3 openssl git curl'
# Go and the modules come from go.dev and the module proxy (a region those addresses answer from: EU-WEST-PAR)
step go-install bash -c 'curl -fsSL https://go.dev/dl/go1.26.12.linux-amd64.tar.gz | sudo tar -C /usr/local -xz'
export PATH=/usr/local/go/bin:$PATH:$HOME/go/bin GOTOOLCHAIN=local GOPROXY=https://proxy.golang.org
step go-version go version
step go-build go build ./...
step go-vet go vet ./...
step go-test-auth go test -count=1 -run 'JWKS|JWT' -v ./internal/auth/
step go-test-all go test -count=1 ./...
step helm-install bash -c 'curl -fsSL https://get.helm.sh/helm-v3.19.0-linux-amd64.tar.gz | sudo tar -xz -C /usr/local/bin --strip-components=1 linux-amd64/helm'
step helm-unittest-plugin helm plugin install https://github.com/helm-unittest/helm-unittest --version v1.2.1
cp helm/showback/Chart.yaml /tmp/Chart.bak; sed -i 's/CHART_VERSION/0.0.0-ci/g' helm/showback/Chart.yaml helm/showback/values.yaml
step helm-unittest helm unittest helm/showback
step helm-lint helm lint helm/showback -f helm/showback/ci/render-values.yaml
fi

# ---- A: a small https server with a private CA, same path as authn
A=$W/a; mkdir -p $A; cd $A
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout ca.key -out ca.crt -subj /CN=e2e-ca -days 2 2>/dev/null
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout wrong.key -out wrong.crt -subj /CN=other-ca -days 2 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -keyout srv.key -out srv.csr -subj /CN=authn 2>/dev/null
printf 'subjectAltName=DNS:authn.krateo-system.svc\nextendedKeyUsage=serverAuth\n' > ext
openssl x509 -req -in srv.csr -CA ca.crt -CAkey ca.key -CAcreateserial -out srv.crt -days 2 -extfile ext 2>/dev/null
N=$(openssl rand -hex 128 | python3 -c 'import sys,base64;print(base64.urlsafe_b64encode(bytes.fromhex(sys.stdin.read().strip())).decode().rstrip("="))')
echo "{\"keys\":[{\"kty\":\"RSA\",\"use\":\"sig\",\"kid\":\"k1\",\"alg\":\"RS256\",\"n\":\"$N\",\"e\":\"AQAB\"}]}" > jwks.json
mkdir -p www/.well-known && cp jwks.json www/.well-known/jwks.json
cat > srv.py <<'PY'
import http.server, ssl, sys, threading, functools
h = functools.partial(http.server.SimpleHTTPRequestHandler, directory="www")
def run(port, tls):
    s = http.server.ThreadingHTTPServer(("127.0.0.1", port), h)
    if tls:
        c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); c.load_cert_chain("srv.crt", "srv.key"); s.socket = c.wrap_socket(s.socket, server_side=True)
    s.serve_forever()
threading.Thread(target=run, args=(8082, False), daemon=True).start()
run(8443, True)
PY
echo "127.0.0.1 authn.krateo-system.svc" | sudo tee -a /etc/hosts >/dev/null
nohup python3 srv.py > srv.log 2>&1 &
SRV=$!
for i in $(seq 1 20); do curl -sk https://authn.krateo-system.svc:8443/.well-known/jwks.json >/dev/null && break; sleep 0.5; done
cd $SHB
export JWKS_E2E_CA=$A/ca.crt JWKS_E2E_WRONG_CA=$A/wrong.crt JWKS_E2E_URL=https://authn.krateo-system.svc:8443/.well-known/jwks.json JWKS_E2E_HTTP_URL=http://authn.krateo-system.svc:8082/.well-known/jwks.json
step e2e-A-small-https-server go test -count=1 -run TestJWKSCAEndToEnd -v ./internal/auth/
step e2e-A-test-ran-once ran_once $R/e2e-A-small-https-server.log
kill $SRV; wait $SRV 2>/dev/null   # its port is free again: the cluster below publishes its own port there
step e2e-A-curl-without-ca-fails bash -c '! curl -sf --max-time 3 https://authn.krateo-system.svc:8443/ >/dev/null'

# ---- B: authn 0.95.0 in kind, tls.issuerRef from a cert-manager CA issuer
unset JWKS_E2E_HTTP_URL
need kind-install bash -c 'curl -fsSL -o /tmp/kind https://kind.sigs.k8s.io/dl/v0.33.0/kind-linux-amd64 && sudo install /tmp/kind /usr/local/bin/kind && curl -fsSL -o /tmp/kubectl https://dl.k8s.io/release/v1.36.0/bin/linux/amd64/kubectl && sudo install /tmp/kubectl /usr/local/bin/kubectl'
# node image: the digest the repository's other kind jobs use (the node image must be one the installed kind knows; v0.33.0 does)
# authn is reached through a fixed path: 127.0.0.1:8443 is published by the node and ends at the NodePort Service made below. A kubectl port-forward can end
# by itself, and then "no fetch may fail during a renewal" can't be told from a broken test.
cat > $W/kind.yaml <<Y
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
  extraPortMappings: [{containerPort: 30443, hostPort: 8443, listenAddress: "127.0.0.1", protocol: TCP}]
Y
need kind-create sudo kind create cluster --name e2e --config $W/kind.yaml --image mirror.gcr.io/kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5 --wait 120s
sudo kind get kubeconfig --name e2e > $W/kubeconfig; export KUBECONFIG=$W/kubeconfig
# cert-manager SERVES when its three Deployments are Available, the webhook has a ready endpoint and it answers a dry run (hack/wait-cert-manager-ready.sh): the Issuer and Certificate below go through that webhook.
need cert-manager bash -c "kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.21.1/cert-manager.yaml && bash $SHB/hack/wait-cert-manager-ready.sh kubectl"
need ca-issuer bash -c 'kubectl create ns krateo-system && cat <<Y | kubectl apply -f -
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata: {name: selfsigned}
spec: {selfSigned: {}}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: e2e-ca, namespace: cert-manager}
spec: {isCA: true, commonName: e2e-ca, secretName: e2e-ca, privateKey: {algorithm: ECDSA, size: 256}, issuerRef: {name: selfsigned, kind: ClusterIssuer}}
---
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata: {name: e2e-ca}
spec: {ca: {secretName: e2e-ca}}
Y
sleep 5; kubectl -n cert-manager wait certificate/e2e-ca --for=condition=Ready --timeout=60s'
need authn-signing-key bash -c 'openssl genrsa 2048 2>/dev/null > /tmp/private.pem && kubectl -n krateo-system create secret generic authn-jwt-signing-key --from-file=private.pem=/tmp/private.pem >/dev/null && rm -f /tmp/private.pem'
need authn-install bash -c 'helm upgrade --install authn-crds oci://ghcr.io/krateo-platformops/charts/authn-crds --version 0.95.0 -n krateo-system && helm upgrade --install authn oci://ghcr.io/krateo-platformops/charts/authn --version 0.95.0 -n krateo-system --set tls.issuerRef.kind=ClusterIssuer --set tls.issuerRef.name=e2e-ca --wait --timeout 240s'
kubectl -n krateo-system get pods,svc,certificate > $R/authn-state.txt 2>&1; kubectl -n krateo-system logs deploy/authn --tail=40 >> $R/authn-state.txt 2>&1
kubectl -n krateo-system get secret authn-tls -o jsonpath='{.data.ca\.crt}' | base64 -d > $W/authn-ca.crt 2>/dev/null
need authn-ca-extracted test -s $W/authn-ca.crt
# the NodePort Service takes its selector and target port from authn's own Service
need authn-nodeport bash -c 'kubectl -n krateo-system get svc authn -o json | python3 -c "
import json, sys
s = json.load(sys.stdin)[\"spec\"]; p = [x for x in s[\"ports\"] if x[\"port\"] == 8443]
assert len(p) == 1, s[\"ports\"]
print(json.dumps({\"apiVersion\": \"v1\", \"kind\": \"Service\", \"metadata\": {\"name\": \"authn-e2e\", \"namespace\": \"krateo-system\"}, \"spec\": {\"type\": \"NodePort\", \"selector\": s[\"selector\"], \"ports\": [{\"port\": 8443, \"targetPort\": p[0][\"targetPort\"], \"nodePort\": 30443}]}}))" | kubectl apply -f -'
export JWKS_E2E_CA=$W/authn-ca.crt JWKS_E2E_URL=https://authn.krateo-system.svc:8443/.well-known/jwks.json
# once, after the Service is made: wait (30 s at most) until authn answers TLS with its CA. From here on nothing waits or tries again.
tls_up() { for i in $(seq 1 60); do curl -sf --max-time 2 --cacert $W/authn-ca.crt $JWKS_E2E_URL >/dev/null && return 0; sleep 0.5; done; echo "authn did not answer TLS on 8443 within 30 s"; return 1; }
need wait-tls tls_up
step e2e-B-authn-0.95.0 go test -count=1 -run TestJWKSCAEndToEnd -v ./internal/auth/
step e2e-B-test-ran-once ran_once $R/e2e-B-authn-0.95.0.log
# planted control against authn itself: the wrong CA must not verify its certificate
step e2e-B-curl-wrong-ca-fails bash -c '! curl -sf --max-time 5 --cacert '$A'/wrong.crt https://authn.krateo-system.svc:8443/.well-known/jwks.json >/dev/null'
step e2e-B-curl-right-ca-works curl -sf --max-time 5 --cacert $W/authn-ca.crt https://authn.krateo-system.svc:8443/.well-known/jwks.json
# renewal while a verifier keeps fetching (same process, no restart): serials seen from outside must change, no fetch may fail
step cmctl-install bash -c 'curl -fsSL https://github.com/cert-manager/cmctl/releases/download/v2.7.0/cmctl_linux_amd64.tar.gz | sudo tar -xz -C /usr/local/bin cmctl'
POD0=$(kubectl -n krateo-system get pod -l app.kubernetes.io/name=authn -o jsonpath='{.items[0].metadata.uid}.{.items[0].status.containerStatuses[0].restartCount}')
( for i in $(seq 1 60); do echo | openssl s_client -connect authn.krateo-system.svc:8443 -servername authn.krateo-system.svc 2>/dev/null | openssl x509 -noout -serial; sleep 3; done > $R/serials.txt ) &
SER=$!
export JWKS_E2E_WATCH_SECONDS=150
( sleep 20; sudo cmctl renew authn-tls -n krateo-system > $R/renew.log 2>&1 ) &
step e2e-B-renewal-watch go test -count=1 -run TestJWKSCAEndToEnd -v ./internal/auth/
step e2e-B-renewal-test-ran-once ran_once $R/e2e-B-renewal-watch.log
wait $SER 2>/dev/null
unset JWKS_E2E_WATCH_SECONDS
step renewal-new-serial-served bash -c 'test $(sort -u '$R'/serials.txt | wc -l) -ge 2'
step authn-pod-not-restarted bash -c 'test "$(kubectl -n krateo-system get pod -l app.kubernetes.io/name=authn -o jsonpath="{.items[0].metadata.uid}.{.items[0].status.containerStatuses[0].restartCount}")" = "'$POD0'"'
# planted control: a path that breaks during the watch must turn it red, as a failed fetch of the watch and not as a failed start
( sleep 12; kubectl -n krateo-system scale deploy/authn --replicas=0 > $R/interrupt.log 2>&1 ) &
step planted-interruption-turns-the-watch-red bash -c '! JWKS_E2E_WATCH_SECONDS=40 go test -count=1 -run TestJWKSCAEndToEnd -v ./internal/auth/ > '$R'/interrupted-watch.txt 2>&1 && cat '$R'/interrupted-watch.txt && grep -qE "fetch [1-9][0-9]* during the watch failed" '$R'/interrupted-watch.txt'
[ $E2E_ONLY = 0 ] && cp /tmp/Chart.bak $SHB/helm/showback/Chart.yaml

# ---- D: a changed ConfigMap reaches a running pod that mounts it the way the chart does (a directory, items, no subPath)
step D-configmap-update-reaches-pod bash -c '
kubectl create ns cmu >/dev/null && cat > /tmp/ca-v1.pem <<Y
v1
Y
kubectl -n cmu create configmap ca --from-file=ca.crt=/tmp/ca-v1.pem >/dev/null
cat <<Y | kubectl apply -f - >/dev/null
apiVersion: v1
kind: Pod
metadata: {name: reader, namespace: cmu}
spec:
  containers:
  - {name: r, image: mirror.gcr.io/library/busybox:1.37@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028, command: ["sleep","3600"], volumeMounts: [{name: ca, mountPath: /etc/showback/jwks-ca, readOnly: true}]}
  volumes: [{name: ca, configMap: {name: ca, items: [{key: ca.crt, path: ca.crt}]}}]
Y
kubectl -n cmu wait pod/reader --for=condition=Ready --timeout=120s >/dev/null || exit 1
UID0=$(kubectl -n cmu get pod reader -o jsonpath="{.metadata.uid}")
[ "$(kubectl -n cmu exec reader -- cat /etc/showback/jwks-ca/ca.crt)" = v1 ] || { echo "first content wrong"; exit 1; }
echo v2 > /tmp/ca-v2.pem
kubectl -n cmu create configmap ca --from-file=ca.crt=/tmp/ca-v2.pem --dry-run=client -o yaml | kubectl apply -f - >/dev/null
T0=$(date +%s)
for i in $(seq 1 90); do
  c=$(kubectl -n cmu exec reader -- cat /etc/showback/jwks-ca/ca.crt)
  [ "$c" = v2 ] && { echo "new content in the running pod after $(( $(date +%s) - T0 )) s"; break; }
  sleep 3
done
[ "$c" = v2 ] || { echo "NOT updated after 270 s"; exit 1; }
[ "$(kubectl -n cmu get pod reader -o jsonpath="{.metadata.uid}")" = "$UID0" ] && echo "same pod (uid $UID0), restartCount $(kubectl -n cmu get pod reader -o jsonpath="{.status.containerStatuses[0].restartCount}")"
'

# ---- C (own verdicts, see arm-c.sh): does agentgateway honour BackendTLSPolicy? wrong CA and wrong name must fail
if [ $E2E_ONLY = 0 ]; then cd $SHB && step C-agentgateway-backendtlspolicy bash hack/jwks-ca/arm-c.sh $A $R; fi
echo "SUMMARY fails=$FAILS"; [ $FAILS -eq 0 ]
