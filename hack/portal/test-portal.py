#!/usr/bin/env python3
"""The Cost showback portal page: widgets against the real frontend CRDs at the chart's floor, the RESTAction, the states.

1. The default render (portal.enabled=false) renders no widget, no RESTAction and no Role of the page set.
2. Every rendered widget validates against its CRD at the floor (Chart.yaml krateo.io/requires-frontend-crd), strictly: a
   field the CRD does not declare is an error. A PLANTED CONTROL (the same widget with one undeclared field) must fail.
3. The widgets as the frontend receives them (every widgetDataTemplate applied over recorded-shape RESTAction output) validate
   too, in each page state: usage, no usage, usage but no price list.
4. The RESTAction: read-only GET paths, month turned into from/to, _gateway first, and the guard policy's rule for it holds.
5. The page root carries the nav annotations; RBAC is a namespaced Role, never a ClusterRole.

Requires: helm, jq, python3 with PyYAML and jsonschema.  env FRONTEND_CRDS_DIR: an unpacked frontend-crds chart of the floor version.
"""
import copy, json, os, shutil, sys, tempfile
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import portal_lib as L
import fixtures as F

fails = []


def check(cond, msg):
    print(("PASS  " if cond else "FAIL  ") + msg)
    if not cond:
        fails.append(msg)


tmp = tempfile.mkdtemp()
try:
    ver = L.floor()
    schemas = L.crd_schemas(tmp, ver)
    check(len(schemas) > 20, f"loaded {len(schemas)} widget CRD schemas from frontend-crds {ver} (the chart's floor)")
    off = L.render(tmp, "--set", "tenantView.enabled=true")
    on = L.render(tmp, "--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "portal.tenant.namespaces={acme}")
finally:
    shutil.rmtree(tmp)

NS = "krateo-showback"
check(not [d for d in off if d["apiVersion"].startswith(("widgets.templates", "templates.krateo")) or (d["kind"] in ("Role", "RoleBinding") and "page-reader" in d["metadata"]["name"])],
      "portal.enabled=false (the default) renders no widget, no RESTAction and no page Role")

widgets = [d for d in on if d["apiVersion"].startswith(L.GROUP)]
plat = [d for d in widgets if d["metadata"]["namespace"] == NS]
ten = [d for d in widgets if d["metadata"]["namespace"] == "acme"]
check(len(plat) == 14, f"platform page: 14 widgets ({len(plat)})")
check(len(ten) == 9, f"tenant page: 9 widgets, no filters, no price states ({len(ten)})")

# 2. CRD validation, strict, plus the planted control
for d in widgets:
    errs = L.validate(d, schemas)
    check(not errs, f"{d['kind']}/{d['metadata']['name']} ({d['metadata']['namespace']}) validates against its CRD" + (f": {errs[:2]}" if errs else ""))
control = copy.deepcopy(next(d for d in plat if d["kind"] == "Table"))
control["spec"]["widgetData"]["notDeclaredByTheCRD"] = True
check(bool(L.validate(control, schemas)), "PLANTED CONTROL: a Table with an undeclared widgetData field FAILS validation")
control2 = copy.deepcopy(next(d for d in plat if d["kind"] == "Statistic"))
control2["spec"]["widgetData"]["alignRight"] = True
check(bool(L.validate(control2, schemas)), "PLANTED CONTROL: a Statistic with an undeclared field FAILS validation")

# 5. nav annotations on the page root, RBAC
for group in (plat, ten):
    roots = [d for d in group if d["metadata"]["name"] == "page-showback"]
    a = roots[0]["metadata"]["annotations"] if roots else {}
    check(len(roots) == 1 and roots[0]["kind"] == "Flex", "one page root Flex")
    check(a.get("krateo.io/nav-path") == "/showback" and a.get("krateo.io/nav-label") == "Cost showback" and a.get("krateo.io/nav-group") == "Administration" and a.get("krateo.io/nav-order") == "35",
          "nav-path, nav-label=Cost showback, nav-group=Administration, nav-order are on the root Flex")
    others = [d for d in group if d is not roots[0] and any(k.startswith("krateo.io/nav-") for k in d["metadata"].get("annotations", {}))]
    check(not others, "no other widget carries a nav annotation")
check(not [d for d in on if d["kind"] in ("ClusterRole", "ClusterRoleBinding") and "page-reader" in d["metadata"]["name"]], "no ClusterRole for the page")
rb = next(d for d in on if d["kind"] == "RoleBinding" and "page-reader" in d["metadata"]["name"])
check(rb["metadata"]["namespace"] == NS and [s["name"] for s in rb["subjects"]] == ["admins"], "the Role is bound in the showback namespace to group admins only")
check(not any(d["metadata"].get("namespace") == "acme" and d["kind"] in ("Role", "RoleBinding") for d in on), "nothing is granted in a tenant namespace")

# 4. the RESTAction
ra = next(d for d in on if d["kind"] == "RESTAction" and d["metadata"]["name"] == "showback-platform")
api = {s["name"]: s for s in ra["spec"]["api"]}
check(ra["metadata"]["namespace"] == NS, "the platform RESTAction is in the showback namespace (what the guard policy allows by design)")
check(all(s.get("verb") == "GET" and s["endpointRef"] == {"name": "showback-endpoint", "namespace": NS} for s in ra["spec"]["api"]), "every stage is a GET through the showback endpoint of that namespace")
check(api["prices"]["path"] == "/v1/pricelists" and api["overview"]["path"].startswith("/v1/showback?"), "price list and overview paths")
p = L.jq(api["showback"]["path"], {"month": "2026-12", "tenant": "acme", "metric": "cpu hours"})
check(p == "/v1/showback?granularity=daily&from=2026-12-01&to=2027-01-01&tenant=acme&blueprint=&metric=cpu%20hours", f"December: month becomes from/to across the year end, extras are encoded ({p})")
p = L.jq(api["showback"]["path"], {"month": "2026-03"})
check("from=2026-03-01&to=2026-04-01" in p and "tenant=&" in p, f"March: {p}")
p = L.jq(api["showback"]["path"], {"month": "../../x", "tenant": "a&tenant=b"})
check(p.startswith("/v1/showback?granularity=daily&from=") and "tenant=a%26tenant%3Db" in p and p.count("tenant=") == 1, f"a malformed month falls back to this month, an extra cannot add a parameter ({p})")
out = L.jq("${ . }", {}) if False else json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps(F.stages())).stdout)
check(out["items"][0]["blueprint"] == "_gateway" and out["items"][0]["metric"] == "llm_cost_usd", "_gateway / llm_cost_usd rows come first")
check(out["tenants"] == ["acme", "globex", "sandbox-test"] and out["months"][0] >= "2026-11" and F.THIS in out["months"], f"filters: tenants {out['tenants']}, months {out['months']}")
check(out["prices"] == 1 and len(out["items"]) == len(F.DAILY), "rows are raw (not totalled), prices counted")

# guard policy: the stages above are exactly what its first and third rules allow
guard = next(d for d in on if d["kind"] == "ValidatingPolicy" and d["metadata"]["name"] == "showback-endpoint-guard")
exprs = " ".join(v["expression"] for v in guard["spec"]["validations"])
check('object.metadata.namespace == "krateo-showback"' in exprs and 'in ["", "GET", "get"]' in exprs, "the guard (unchanged) admits a GET RESTAction in the showback namespace, which is how the platform view is allowed")

# 3. resolved widgets in each state
def page(group, stage_out, label, expect_ids):
    by = {d["metadata"]["name"]: d for d in group}
    root = by["page-showback"]
    wd, refs = L.resolve(root, stage_out)
    ids = [i["resourceRefId"] for i in wd["items"]]
    check(ids == expect_ids, f"{label}: page shows {ids}")
    check(ids == [r["id"] for r in refs], f"{label}: the items and the resolved refs name the same widgets")
    for r in refs:
        check(r["name"] in by, f"{label}: ref {r['id']} -> {r['name']} is rendered")
    res = {}
    shown = set(r["name"] for r in refs) | {"showback-ai-cost", "showback-not-billed", "showback-month", "showback-tenant-filter"} & set(by) if "tiles" in ids or "filters" in ids else set(r["name"] for r in refs)
    for name in sorted(shown):
        w = by[name]
        r = {"name": name}
        d2, _ = L.resolve(w, stage_out)
        w2 = copy.deepcopy(w)
        w2["spec"]["widgetData"] = d2
        w2["spec"].pop("widgetDataTemplate", None)
        errs = L.validate(w2, schemas)
        check(not errs, f"{label}: resolved {w['kind']}/{r['name']} validates" + (f": {errs[:2]}" if errs else ""))
        res[r["name"]] = d2
    return res

shell = ["header", "filters"]
data = page(plat, json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps(F.stages())).stdout), "usage", shell + ["month-heading", "tiles", "usage-heading", "usage"])
check(data["showback-ai-cost"]["value"] == 2.0 and data["showback-not-billed"]["value"] == 1, f"tiles: AI cost 2.0 USD, 1 metric not billed ({data['showback-ai-cost']['value']}, {data['showback-not-billed']['value']})")
rows = data["showback-usage"]["dataSource"]
tags = [c for r in rows for c in r if c["kind"] == "tag"]
check(len(rows) == 6 and [c["stringValue"] for c in tags] == ["Measured, not billed"] and tags[0]["color"] == "info", "table: 6 rows, the not-billed cost is an info tag")
check(rows[0][1]["stringValue"] == "_gateway" and rows[0][0]["valueKey"] == "tenant" and any(r[0]["stringValue"] == "sandbox-test" for r in rows), "table: _gateway first, Tenant column, sandbox-test row visible to platform admins")
check(len(data["showback-month"]["options"]) >= 2 and len(data["showback-tenant-filter"]["options"]) == 3, "filters: month and tenant options come from the RESTAction")
ra_out = lambda **k: json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps(F.stages(**k))).stdout)
empty = page(plat, ra_out(items=[]), "no usage", shell + ["empty"])
check(empty["showback-empty"]["title"] == "No usage recorded yet" and empty["showback-empty"]["subTitle"].endswith("Nothing has been recorded for " + __import__("time").strftime("%B %Y", __import__("time").gmtime()) + "."), f"empty state names the month: {empty['showback-empty']['subTitle']}")
noprice = page(plat, ra_out(items=[], prices=[]), "no price list", shell + ["no-price", "no-priced-rows"])
check(noprice["showback-no-price"]["title"] == "No price list is loaded yet" and noprice["showback-no-priced-rows"]["title"].startswith("No priced rows for "), "no-price state: the alert and the result")

tby = {d["metadata"]["name"]: d for d in ten}
check(tby["showback-usage"]["spec"]["apiRef"] == {"name": "showback-tenant", "namespace": "acme"}, "tenant widgets are bound to showback-tenant in the tenant namespace")
check(not any(c["valueKey"] == "tenant" for c in tby["showback-usage"]["spec"]["widgetData"]["columns"]), "tenant table has no Tenant column")
check("showback-filters" not in tby and "showback-tenant-filter" not in tby, "tenant page has no tenant Select")
tdata = page(ten, {"items": F.TENANT_MONTHLY, "error": None}, "tenant usage", ["header", "month-heading", "tiles", "usage-heading", "usage"])
check(tdata["showback-ai-cost"]["value"] == 4.5, "tenant tile: this month's AI cost")
page(ten, {"items": [], "error": None}, "tenant no usage", ["header", "empty"])

print(f"\n{len(fails)} failure(s)")
sys.exit(1 if fails else 0)
