#!/usr/bin/env python3
"""Writes the page as the frontend receives it, for the frontend's e2e harness (hack/portal/showbackPage.spec.ts).

Renders the chart, resolves every widget over recorded-shape RESTAction output (what snowplow does) and writes, per page state, a JSON
object { <widget name>: <widget as /call answers it> }. Usage: render-fixtures.py <out.json>   env FRONTEND_CRDS_DIR as test-portal.py."""
import json, os, shutil, sys, tempfile
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import portal_lib as L
import fixtures as F

API = "widgets.templates.krateo.io/v1beta1"


def call_path(r):
    return f"/call?resource={r['resource']}&apiVersion={r.get('apiVersion', API)}&name={r['name']}&namespace={r['namespace']}"


def build(group, stage_out):
    by = {d["metadata"]["name"]: d for d in group}
    out = {}
    for name, w in by.items():
        wd, refs = L.resolve(w, stage_out)
        out[name] = {"apiVersion": API, "kind": w["kind"], "metadata": {"name": name, "namespace": w["metadata"]["namespace"], "uid": "uid-" + name},
                     "spec": {"widgetData": wd},
                     "status": {"resourcesRefs": {"items": [{"allowed": True, "id": r["id"], "path": call_path(r), "payload": {}, "verb": "GET"} for r in refs]}, "widgetData": wd}}
    return out


tmp = tempfile.mkdtemp()
try:
    docs = L.render(tmp, "--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "portal.tenant.namespaces={acme}", "--set", "portal.tenant.users.acme=acme")
finally:
    shutil.rmtree(tmp)
widgets = [d for d in docs if d["apiVersion"].startswith(L.GROUP)]
plat = [d for d in widgets if d["metadata"]["namespace"] == "krateo-showback"]
ten = [d for d in widgets if d["metadata"]["namespace"] == "acme"]
ra = next(d for d in docs if d["kind"] == "RESTAction" and d["metadata"]["name"] == "showback-platform")
flt = lambda **k: json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps(F.stages(**k))).stdout)
scen = {
    "platform-usage": build(plat, flt()),
    "platform-empty": build(plat, flt(items=[])),
    "platform-no-price": build(plat, flt(items=[], prices=[])),
    "tenant-usage": build(ten, L.tenant_out(docs, F.TENANT_DAILY, F.THIS)),
}
json.dump(scen, open(sys.argv[1], "w"), indent=1)
print("wrote", sys.argv[1], {k: len(v) for k, v in scen.items()})
