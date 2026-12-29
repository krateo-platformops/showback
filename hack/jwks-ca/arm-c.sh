#!/bin/bash
# Does agentgateway honour a Gateway API BackendTLSPolicy? Uses the kind cluster of run.sh (KUBECONFIG set) and the test CAs in $1.
# Cases: no policy, right CA + right name (must be 200), wrong name (must fail), wrong CA (must fail).
set -u
A=$1; R=$2; F=0
ok() { echo "PASS $1"; }; bad() { echo "FAIL $1"; F=$((F+1)); }
kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.1/standard-install.yaml >/dev/null 2>&1 \
  || kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.4.0/standard-install.yaml >/dev/null || { echo "FAIL gateway-api-crds"; exit 1; }
echo "BackendTLSPolicy versions served: $(kubectl get crd backendtlspolicies.gateway.networking.k8s.io -o jsonpath='{.spec.versions[*].name}')"
inst=0
for v in v1.4.1 1.4.1; do
  helm upgrade --install agentgateway-crds oci://cr.agentgateway.dev/charts/agentgateway-crds --version $v -n agentgateway-system --create-namespace \
   && helm upgrade --install agentgateway oci://cr.agentgateway.dev/charts/agentgateway --version $v -n agentgateway-system --wait --timeout 240s && { inst=1; break; }
done
[ $inst = 1 ] && ok agentgateway-installed || { bad agentgateway-installed; kubectl get pods -A | tail -20; exit 1; }
kubectl create ns bt >/dev/null
kubectl -n bt create secret tls be-tls --cert=$A/srv.crt --key=$A/srv.key >/dev/null
kubectl -n bt create configmap be-ca --from-file=ca.crt=$A/ca.crt >/dev/null
kubectl -n bt create configmap be-wrong-ca --from-file=ca.crt=$A/wrong.crt >/dev/null
cat > /tmp/s.py <<'PY'
import http.server, ssl
c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); c.load_cert_chain("/tls/tls.crt", "/tls/tls.key")
s = http.server.ThreadingHTTPServer(("0.0.0.0", 8443), http.server.SimpleHTTPRequestHandler)
s.socket = c.wrap_socket(s.socket, server_side=True); s.serve_forever()
PY
kubectl -n bt create configmap be-code --from-file=s.py=/tmp/s.py >/dev/null
cat <<Y | kubectl apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata: {name: be, namespace: bt}
spec:
  replicas: 1
  selector: {matchLabels: {app: be}}
  template:
    metadata: {labels: {app: be}}
    spec:
      containers:
      - {name: be, image: "mirror.gcr.io/library/python:3.12-alpine@sha256:3ed2b2d6f92e4b4fce1ae0ea0e6759f05799626387ec288962e947565ab7d3dc", command: ["python","/code/s.py"], ports: [{containerPort: 8443}], volumeMounts: [{name: tls, mountPath: /tls}, {name: code, mountPath: /code}]}
      volumes: [{name: tls, secret: {secretName: be-tls}}, {name: code, configMap: {name: be-code}}]
---
apiVersion: v1
kind: Service
metadata: {name: be, namespace: bt}
spec: {selector: {app: be}, ports: [{name: https, port: 8443, targetPort: 8443, appProtocol: https}]}
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: gw, namespace: bt}
spec: {gatewayClassName: agentgateway, listeners: [{name: http, port: 80, protocol: HTTP}]}
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: r, namespace: bt}
spec: {parentRefs: [{name: gw}], rules: [{backendRefs: [{name: be, port: 8443}]}]}
Y
kubectl -n bt rollout status deploy/be --timeout=180s && kubectl -n bt wait gateway/gw --for=condition=Programmed --timeout=180s && ok backend-and-gateway-ready || { bad backend-and-gateway-ready; kubectl -n bt get all,gateway,httproute -o wide; exit 1; }
code() { sleep 12; kubectl -n bt port-forward svc/gw 18080:80 >/dev/null 2>&1 & local P=$!; sleep 3; curl -s -o /dev/null -w '%{http_code}' --max-time 8 http://127.0.0.1:18080/; kill $P 2>/dev/null; }
policy() { cat <<Y | kubectl apply -f - >/dev/null
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata: {name: p, namespace: bt}
spec:
  targetRefs: [{group: "", kind: Service, name: be, sectionName: https}]
  validation: {caCertificateRefs: [{group: "", kind: ConfigMap, name: $1}], hostname: $2}
Y
}
c0=$(code); echo "no policy: http_code=$c0 (observed)"
[ "$c0" != 200 ] && ok no-policy-not-200 || bad no-policy-not-200
policy be-ca authn.krateo-system.svc; c1=$(code); echo "right CA, right name: $c1"
[ "$c1" = 200 ] && ok policy-right-ca-right-name-200 || bad policy-right-ca-right-name-200
policy be-ca other.example.svc; c2=$(code); echo "right CA, wrong name: $c2"
[ "$c2" != 200 ] && ok policy-wrong-name-refused || bad policy-wrong-name-refused
policy be-wrong-ca authn.krateo-system.svc; c3=$(code); echo "wrong CA, right name: $c3"
[ "$c3" != 200 ] && ok policy-wrong-ca-refused || bad policy-wrong-ca-refused
kubectl -n bt get backendtlspolicy p -o yaml > $R/agw-policy-status.txt 2>&1
kubectl -n agentgateway-system logs deploy/agentgateway --tail=40 > $R/agw-controller.log 2>&1
exit $F
