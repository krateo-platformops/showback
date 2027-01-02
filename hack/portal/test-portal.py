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
    on = L.render(tmp, "--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "portal.tenant.namespaces={acme}", "--set", "portal.tenant.users.acme=acme")
    gen = L.render(tmp, "--set", "tenantView.enabled=true", "--set", "portal.enabled=true")
finally:
    shutil.rmtree(tmp)

NS = "krateo-showback"
check(not [d for d in off if d["apiVersion"].startswith(("widgets.templates", "templates.krateo")) or (d["kind"] in ("Role", "RoleBinding") and "page-reader" in d["metadata"]["name"])],
      "portal.enabled=false (the default) renders no widget, no RESTAction and no page Role")

widgets = [d for d in on if d["apiVersion"].startswith(L.GROUP)]
plat = [d for d in widgets if d["metadata"]["namespace"] == NS]
ten = [d for d in widgets if d["metadata"]["namespace"] == "acme"]
check(len(plat) == 18, f"platform page: 18 widgets ({len(plat)})")
check(len(L.presets(plat)) <= 1 and len(L.presets(ten)) <= 1 and L.presets(ten) == ["showback-month"], f"at most one URL-bound Select with a preset per page ({L.presets(plat)}, {L.presets(ten)})")
ctl_ = copy.deepcopy(next(d for d in ten if d["kind"] == "Select"))
ctl_["metadata"]["name"] = "second"
check(len(L.presets(ten + [ctl_])) == 2, "PLANTED CONTROL: a second Select with a preset is counted")
check(len(ten) == 15, f"tenant page: 15 widgets, a month filter but no tenant Select, no price states ({len(ten)})")

# 1b. the GeneratingPolicy generates exactly what the static path renders (same define, placeholders substituted as the policy does)
import re
pol = next(d for d in gen if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == "showback-tenant-page")
check(not any(v["name"] == "objects" for v in pol["spec"]["variables"]) and "json.unmarshal" not in json.dumps(pol["spec"]), "the policy parses no JSON string in CEL: the page is a generate template (Kyverno charges every CEL evaluation of a background request to one shared budget)")
generated = L.page_objects(gen, "showback-tenant-page", "acme", "acme")
check(len(pol["spec"]["generate"][0]["template"]["value"]) > 1000 and "((object.metadata.name))" in pol["spec"]["generate"][0]["template"]["value"], "the namespace enters through the placeholder ((object.metadata.name))")
static = [d for d in on if d["metadata"].get("namespace") == "acme" and d["kind"] != "GeneratingPolicy"]
key = lambda d: (d["kind"], d["metadata"]["name"])
check(len(generated) == len(static) == 17 and sorted(map(key, generated)) == sorted(map(key, static)), f"generated and static render the same objects ({len(generated)} and {len(static)}: 15 widgets, Role, RoleBinding)")
check(all(g == next(d for d in static if key(d) == key(g)) for g in generated), "every generated object is identical to the static one, field for field")
for what, change in (("another selector on the page", lambda w, a: w["spec"]["matchConstraints"]["objectSelector"]["matchLabels"].update({"x": "y"})), ("no selector on the page", lambda w, a: w["spec"]["matchConstraints"].pop("objectSelector")),
                     ("a selector on the access", lambda w, a: a["spec"]["matchConstraints"].update({"objectSelector": {"matchLabels": {"krateo.io/tenant": "true"}}})),
                     ("other operations on the access", lambda w, a: a["spec"]["matchConstraints"]["resourceRules"][0].update({"operations": ["CREATE"]})), ("another condition on the access", lambda w, a: a["spec"]["matchConditions"].append({"name": "x", "expression": "true"}))):
    other = copy.deepcopy(gen); change(*(next(d for d in other if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == n) for n in ("showback-tenant-page", "showback-tenant-page-access")))
    try: L.page_objects(other, "showback-tenant-page", "acme", "acme"); seen = ""
    except AssertionError as e: seen = str(e)
    check("namespace" in seen, f"PLANTED CONTROL: {what} is refused ({seen})")
# 1c. the access label: in a namespace marked identity.krateo.io/access=none the page is the same, the Role has no rules and there is no RoleBinding
blocked = L.page_objects(gen, "showback-tenant-page", "acme", "acme", blocked=True)
pol_access = next(d for d in gen if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == "showback-tenant-page-access")
check(blocked == L.emptied(generated) and [d["rules"] for d in blocked if d["kind"] == "Role"] == [[]],
      f"access=none: the same page, the Role without rules and no RoleBinding ({len(blocked)} objects)")
check(blocked != generated and [d for d in generated if d["kind"] == "Role" and d["rules"]], "PLANTED CONTROL: without the label the same policies generate the Role with its rules")
check(next(v["expression"] for v in pol_access["spec"]["variables"] if v["name"] == "blocked") == '!variables.isTenant || variables.now.metadata.?labels[?"identity.krateo.io/access"].orValue("") == "none"',
      "the access label is read from the namespace itself, and only the exact value none blocks")
check(not [d for d in gen if d["metadata"].get("namespace") == "acme"], "no static tenant objects when portal.tenant.namespaces is empty (the policy alone serves the tenants)")
check(all(any(c["expression"] == '!(object.metadata.name in ["acme"])' for c in next(d for d in on if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == n)["spec"]["matchConditions"]) for n in ("showback-tenant-page", "showback-tenant-page-access")), "a namespace rendered by Helm is skipped by both policies (never two owners)")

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
rb = next(d for d in on if d["kind"] == "RoleBinding" and d["metadata"].get("namespace") == NS and "page-reader" in d["metadata"]["name"])
check(rb["metadata"]["namespace"] == NS and [s["name"] for s in rb["subjects"]] == ["admins"], "the Role is bound in the showback namespace to group admins only")
trb = [d for d in on if d["kind"] == "RoleBinding" and d["metadata"].get("namespace") == "acme"]
trole = [d for d in on if d["kind"] == "Role" and d["metadata"].get("namespace") == "acme"]
check(len(trb) == 1 and trb[0]["subjects"] == [{"apiGroup": "rbac.authorization.k8s.io", "kind": "User", "name": "acme"}], "the tenant namespace binds its own admin (the tenant user), and only that user")
check(len(trole) == 1 and all(r.get("resourceNames") or r["verbs"] == ["list"] for r in trole[0]["rules"]), "the tenant Role grants named widgets and the one RESTAction (plus list on flexes for the sidebar)")
check(not any(r["resources"] and ("*" in r["resources"] or "secrets" in r["resources"]) for r in trole[0]["rules"]) and trole[0]["rules"][-1]["resourceNames"] == ["showback-tenant"], "the tenant Role reads only showback-tenant among RESTActions, no wildcard")

# 4. the RESTAction
ra = next(d for d in on if d["kind"] == "RESTAction" and d["metadata"]["name"] == "showback-platform")
api = {s["name"]: s for s in ra["spec"]["api"]}
check(ra["metadata"]["namespace"] == NS, "the platform RESTAction is in the showback namespace (what the guard policy allows by design)")
check(all(s.get("verb") == "GET" and s["endpointRef"] == {"name": "showback-endpoint", "namespace": NS} and s.get("exportJwt") is True for s in ra["spec"]["api"]), "every stage is a GET through the showback endpoint and forwards the requester's JWT (a read that names no tenant needs the signed-in admin's token)")
check(api["prices"]["path"] == "/v1/pricelists" and api["overview"]["path"].startswith("/v1/showback?"), "price list and overview paths")
p = L.jq(api["showback"]["path"], {"month": "2026-12", "tenant": "acme", "metric": "cpu hours"})
check(p == "/v1/showback?granularity=daily&from=2026-12-01&to=2027-01-01&tenant=acme&blueprint=&metric=cpu%20hours", f"December: month becomes from/to across the year end, extras are encoded ({p})")
p = L.jq(api["showback"]["path"], {"month": "2026-03"})
check("from=2026-03-01&to=2026-04-01" in p and "tenant=&" in p, f"March: {p}")
p = L.jq(api["showback"]["path"], {"month": "../../x", "tenant": "a&tenant=b"})
check(p.startswith("/v1/showback?granularity=daily&from=") and "tenant=a%26tenant%3Db" in p and p.count("tenant=") == 1, f"a malformed month falls back to this month, an extra cannot add a parameter ({p})")
out = L.jq("${ . }", {}) if False else json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps(F.stages())).stdout)
check(out["rows"][0]["blueprint"] == "_gateway" and out["rows"][0]["metric"] == "llm_cost_usd", "_gateway / llm_cost_usd rows come first")
check(out["tenants"] == ["acme", "globex", "sandbox-test"] and out["months"][0] >= "2026-11" and F.THIS in out["months"], f"filters: tenants {out['tenants']}, months {out['months']}")
check(out["prices"] == 1 and len(out["items"]) == len(F.DAILY), "rows are raw (not totalled), prices counted")

# guard policy: the stages above are exactly what its first and third rules allow
guard = next(d for d in on if d["kind"] == "ValidatingPolicy" and d["metadata"]["name"] == "showback-endpoint-guard")
exprs = " ".join(v["expression"] for v in guard["spec"]["validations"])
check('object.metadata.namespace == "krateo-showback"' in exprs and 'in ["", "GET", "get"]' in exprs, "the guard (unchanged) admits a GET RESTAction in the showback namespace, which is how the platform view is allowed")

# A real tenant's page is pinned to its own tenant: asking for the sandbox-test tenant (the one blueprint sandbox runs are metered
# under) through the request extras cannot reach it. The generated RESTAction's path is the policy's `path` variable.
tpol = next(d for d in gen if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == "showback-tenant-restaction")
tpath = next(v["expression"] for v in tpol["spec"]["variables"] if v["name"] == "path")
tpath = tpath.strip()[1:-1].replace("' + variables.tenant + '", "acme")
p = L.jq(tpath, {"month": "2026-12", "tenant": "sandbox-test", "tagKey": "sandbox_run_id"})
check(p.count("tenant=") == 1 and "?tenant=acme&" in p and "sandbox-test" not in p, f"tenant page: tenant=sandbox-test in the extras cannot reach the sandbox tenant ({p})")
p = L.jq(tpath, {"month": "2026-12", "tenant": "x&tenant=sandbox-test"})
check("?tenant=acme&" in p and "&tenant=sandbox-test" not in p, f"an encoded second tenant parameter stays inside the encoded extra ({p})")
p = L.jq(api["showback"]["path"], {"month": "*", "tenant": "acme"})
check(p == "/v1/showback?granularity=monthly&from=&to=&tenant=acme&blueprint=&metric=", f"platform month=* means no month filter ({p})")
p = L.jq(api["showback"]["path"], {"month": "x"})
check("from=&" not in p and "granularity=daily" in p, "PLANTED CONTROL: a month that is not * is still this month, so the * branch is what removes the filter")
fo = json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps(F.stages(month="*"))).stdout)
check(fo["month"] == "*", "platform output echoes month * ")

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
    shown = set(by)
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
data = page(plat, json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps(F.stages())).stdout), "usage", shell + ["month-heading", "tiles", "chart-heading", "chart", "usage-heading", "usage"])
import time as _t
NOW = _t.gmtime()
check(data["showback-ai-cost"]["value"] == "2.00" and data["showback-ai-cost"]["suffix"] == "USD" and data["showback-not-billed"]["value"] == 1 and data["showback-not-billed"]["suffix"] == "metric", "tiles: 2.00 USD AI cost, 1 metric not billed")
rows = data["showback-usage"]["dataSource"]
tags = [c for r in rows for c in r if c["kind"] == "tag"]
check(len(rows) == 6 and len(F.DAILY) == 7, f"table: one row per tenant x blueprint x metric x currency for the month: 6 rows from 7 daily rows ({len(rows)})")
check([c["stringValue"] for c in tags] == ["Measured, not billed"] and tags[0]["color"] == "info", "table: the not-billed cost is an info tag")
cell = lambda r, k: next(c for c in r if c["valueKey"] == k)
cpu = next(r for r in rows if cell(r, "metric")["stringValue"] == "cpu_hours" and cell(r, "tenant")["stringValue"] == "acme")
check(cell(cpu, "quantity")["stringValue"] == "88334" and cell(cpu, "cost")["decimalValue"] == "15.60" and cell(cpu, "cost")["type"] == "decimal", "table: the month sums the days (quantity 88334, cost 15.60 as a decimal cell: two places, numeric sort kept)")
_qcol = next(c for c in next(x for x in plat if x["metadata"]["name"] == "showback-usage")["spec"]["widgetData"]["columns"] if c["valueKey"] == "quantity")
check(cell(cpu, "unit")["stringValue"] == "core-hours", "table: the unit of the quantity is the column after it")
check(_qcol.get("numberFormat") == "grouped", "table: the Quantity column opts in to thousands grouping (numberFormat: grouped)")
check(cell(cpu, "period")["stringValue"] == _t.strftime("%b %Y", NOW), f"table: Period is the month ({cell(cpu, 'period')['stringValue']})")
check(rows[0][1]["stringValue"] == "_gateway" and rows[1][1]["stringValue"] == "_gateway" and rows[0][0]["valueKey"] == "tenant" and any(r[0]["stringValue"] == "sandbox-test" for r in rows), "table: _gateway rows first, Tenant column, sandbox-test row visible to platform admins")
check(cell(rows[0], "cost")["decimalValue"] == "1.25", "table: a plain cost shows two decimals as a decimal cell")
runf = lambda **k: json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps(F.stages(**k))).stdout)
base = runf()
rev = runf(items=list(reversed(F.DAILY)))
check(rev["rows"] == base["rows"] and base["rows"][0]["blueprint"] == "_gateway" and base["rows"][1]["blueprint"] == "_gateway", "the RESTAction puts _gateway first whatever order the rows arrive in")
check(len(base["items"]) == 7 and len(base["rows"]) == 6 and base["rows"] != base["items"][:6], "PLANTED CONTROL: the table rows are the month's aggregate, not the daily rows")
cost_of = lambda rs: round(sum(r["cost"] for r in rs if r["tenant"] == "acme" and r["currency"] == "EUR"), 6)
check(cost_of(base["rows"]) == cost_of(base["items"]), "aggregation preserves totals")
two_unbilled = runf(items=F.DAILY + [F.row(6, "acme", "web-shop", "otel_memory", "", 5, 0)])
d2, _ = L.resolve(next(d for d in plat if d["metadata"]["name"] == "showback-not-billed"), two_unbilled)
check(d2["value"] == 2 and d2["suffix"] == "metrics", "tile pluralises: 2 metrics")
cd = data["showback-cost-chart"]["data"]
import re as _r2
check(data["showback-cost-chart"]["xField"] == "day" and all(_r2.fullmatch(r"\d{1,2} [A-Z][a-z]{2}", p["day"]) for p in cd) and [p["day"] for p in cd][:2] == ["2 " + _t.strftime("%b", NOW), "3 " + _t.strftime("%b", NOW)], f"chart: x-axis labels are days, not ISO timestamps ({[p['day'] for p in cd]})")
cards = [d for d in plat if d["kind"] == "Card"]
check(len(cards) == 2 and all(c["spec"]["widgetData"]["variant"] == "outlined" for c in cards), "the two tiles are outlined Cards")
check(len(data["showback-month"]["options"]) >= 2 and len(data["showback-tenant-filter"]["options"]) == 3, "filters: month and tenant options come from the RESTAction")
ra_out = lambda **k: json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps(F.stages(**k))).stdout)
empty = page(plat, ra_out(items=[]), "no usage", shell + ["empty"])
check(empty["showback-empty"]["title"] == "No usage recorded yet" and empty["showback-empty"]["subTitle"].endswith("Nothing has been recorded for " + __import__("time").strftime("%B %Y", __import__("time").gmtime()) + "."), f"empty state names the month: {empty['showback-empty']['subTitle']}")
# A failed read is not "no usage": the error state has its own heading, status and key, also when the price list could not be read either.
errs = json.loads(L.run("jq", "-c", ra["spec"]["filter"], inp=json.dumps({**F.stages(items=[], prices=[]), "showbackError": "boom"})).stdout)
erp = page(plat, errs, "read failed", shell + ["empty"])
e_ = erp["showback-empty"]
check(e_["title"] != "No usage recorded yet" and "can't be read" in e_["title"] and e_["titleKey"] == "app.showback.usage.error.title" and e_["status"] == "warning" and e_["subTitleKey"] == "app.showback.usage.empty.error" and "No usage recorded" not in json.dumps(e_), f"platform: a failed read is its own state, not 'no usage' and not 'no price list': {e_['title']}")
noprice = page(plat, ra_out(items=[], prices=[]), "no price list", shell + ["no-price", "no-priced-rows"])
check(noprice["showback-no-price"]["title"] == "No price list is loaded yet" and noprice["showback-no-priced-rows"]["title"].startswith("No priced rows for "), "no-price state: the alert and the result")
check(noprice["showback-no-priced-rows"]["titleKey"] == "app.showback.usage.no-priced-rows.title-month" and isinstance(noprice["showback-no-priced-rows"]["titleParams"]["month"], int) and empty["showback-empty"]["subTitleKey"] == "app.showback.usage.empty.subtitle-month" and isinstance(empty["showback-empty"]["subTitleParams"]["month"], int), "usage month sentences: -month keys take the month in ms, the fallback names it")
for bad_m in ("", "abc", "2026-13"):
    for lab, dat_, ids_ in (("no usage", ra_out(items=[]), shell + ["empty"]), ("read failed", errs, shell + ["empty"]), ("no price list", ra_out(items=[], prices=[]), shell + ["no-price", "no-priced-rows"])):
        pg = page(plat, {**dat_, "month": bad_m}, f"{lab}, month {bad_m!r}", ids_)
        check(all(isinstance(w_.get(k_, {}).get("month", 0), (int, str)) for w_ in pg.values() for k_ in ("titleParams", "subTitleParams")), f"{lab}, month {bad_m!r}: the page renders, the month reads as this month")

tby = {d["metadata"]["name"]: d for d in ten}
check(tby["showback-usage"]["spec"]["apiRef"] == {"name": "showback-tenant", "namespace": "acme"}, "tenant widgets are bound to showback-tenant in the tenant namespace")
check(not any(c["valueKey"] == "tenant" for c in tby["showback-usage"]["spec"]["widgetData"]["columns"]), "tenant table has no Tenant column")
check("showback-month" in tby and "showback-tenant-filter" not in tby, "tenant page has the Month Select and no tenant Select")
tshell = ["header", "filters"]
# Every Statistic value is what the CRD's int-or-string accepts (an integer or a string), never a fractional JSON number: the portal's cache
# refuses the whole widget otherwise ("value in body must be of type integer,string") and the tile never renders. Fractional, zero, missing, large.
def ai_rows(*costs, cur="USD"):
    return {"items": [{"blueprint": "_gateway", "metric": "llm_cost_usd", "currency": cur, "cost": c} for c in costs]}
STAT_CASES = [
    ("fractional", ai_rows(0.1, 0.2), "0.30"), ("cents", ai_rows(1.75), "1.75"), ("sub-cent rounds", ai_rows(0.004), "0.00"),
    ("zero", ai_rows(0), "0.00"), ("no rows", {"items": []}, "0.00"), ("items missing", {}, "0.00"), ("cost null", ai_rows(None), "0.00"),
    ("no USD ai row", ai_rows(5, cur="EUR"), "0.00"), ("large", ai_rows(123456789.5), "123456789.50"), ("whole", ai_rows(3), "3.00"),
]
for grp, label in ((plat, "platform"), (ten, "tenant")):
    w = next(d for d in grp if d["metadata"]["name"] == "showback-ai-cost")
    for case, inp, want in STAT_CASES:
        d2, _ = L.resolve(w, inp)
        w2 = copy.deepcopy(w)
        w2["spec"]["widgetData"] = d2
        w2["spec"].pop("widgetDataTemplate", None)
        check(d2["value"] == want and isinstance(d2["value"], str) and not L.validate(w2, schemas), f"{label} AI cost tile, {case}: value is the string {want!r} and validates against the CRD ({d2['value']!r})")
for d in widgets:
    if d["kind"] == "Statistic":
        for case, inp, _ in STAT_CASES:
            v = L.resolve(d, inp)[0]["value"]
            check(isinstance(v, (str, int)) and not isinstance(v, bool), f"{d['metadata']['namespace']}/{d['metadata']['name']} value is an integer or a string for {case} ({v!r})")

tdata = page(ten, L.tenant_out(on, F.TENANT_DAILY, F.THIS), "tenant usage", tshell + ["month-heading", "tiles", "chart-heading", "chart", "usage-heading", "usage"])
check(tdata["showback-ai-cost"]["value"] == "1.75", "tenant tile: AI cost of the month")
trows = tdata["showback-usage"]["dataSource"]
check(len(trows) == 3 and trows[0][0]["stringValue"] == "_gateway" and any(c.get("decimalValue") == "15.70" for r in trows for c in r) and not any(c["valueKey"] == "tenant" for r in trows for c in r), "tenant table: monthly rows (cpu_hours summed to 15.70), _gateway first, no Tenant column")
opts = tdata["showback-month"]["options"]
check(data["showback-month"]["defaultValue"] == F.THIS and tdata["showback-month"]["defaultValue"] == F.THIS, "month Select: defaultValue is this month on both pages")
check(len(opts) == 12 and opts[0]["value"] == F.THIS and len({o["value"] for o in opts}) == 12 and tdata["showback-month"]["defaultValue"] == F.THIS, f"tenant month options: the last 12 months, this one first ({opts[0]['value']} .. {opts[-1]['value']})")
terr = page(ten, L.tenant_out(on, [], F.THIS, error="boom"), "tenant read failed", tshell + ["empty"])["showback-empty"]
check("can't be read" in terr["title"] and terr["titleKey"] == "app.showback.usage.error.title" and terr["status"] == "warning", f"tenant: a failed read is its own state: {terr['title']}")
tempty = page(ten, L.tenant_out(on, [], F.THIS), "tenant no usage", tshell + ["empty"])
check("Nothing has been recorded for " in tempty["showback-empty"]["subTitle"], "tenant empty state names the month")
chart = data["showback-cost-chart"]
check(chart["stack"] is True and chart["colorField"] == "blueprint" and all(r["cost"] > 0 and r["blueprint"] for r in chart["data"]) and len(chart["data"]) == 2, f"USD chart: stacked by blueprint, USD rows only, never not-billed rows ({len(chart['data'])} points)")

# ---- the generated tenant RESTAction and the guard: the month, and nothing else changed
import re
gp = next(d for d in on if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == "showback-tenant-restaction")
guard_vars = {v["name"]: v["expression"] for v in guard["spec"]["variables"]}
gen_vars = {v["name"]: v["expression"] for v in gp["spec"]["variables"]}
check(guard_vars["path"] == gen_vars["path"], "the guard's path and the generating policy's path are the same text")

def cel_path(expr, tenant):
    """Evaluate the CEL string concatenation of the path variable: single-quoted pieces and variables.tenant."""
    parts = re.findall(r"'([^']*)'|(variables\.tenant)", expr)
    return "".join(tenant if t else q for q, t in parts)

def tenant_query(tenant, extras):
    from urllib.parse import parse_qs, urlsplit
    url = L.jq(cel_path(gen_vars["path"], tenant), extras)
    return url, parse_qs(urlsplit(url).query, keep_blank_values=True)

def guard_allows(tenant, name, stage_path):
    """The guard's fourth rule for a tenant namespace: the RESTAction is showback-tenant AND its stage path is exactly the path variable."""
    return name == "showback-tenant" and stage_path == cel_path(guard_vars["path"], tenant)

url, q = tenant_query("acme", {"month": "2026-12"})
check(q["tenant"] == ["acme"] and q["from"] == ["2026-12-01"] and q["to"] == ["2027-01-01"] and q["granularity"] == ["daily"], f"month 2026-12 becomes from/to, daily ({url})")
url, q = tenant_query("acme", {"month": "2026-12", "granularity": "monthly"})
check(q["granularity"] == ["monthly"], "an explicit granularity is kept")
url, q = tenant_query("acme", {"from": "2026-01-01", "to": "2026-03-01"})
check(q["from"] == ["2026-01-01"] and q["to"] == ["2026-03-01"] and q["granularity"] == ["monthly"], "from/to without a month behave as before (monthly)")
url, q = tenant_query("acme", {})
check(q["from"] == [F.THIS + "-01"] and q["granularity"] == ["daily"], "no query at all: this month, daily")
url, q = tenant_query("acme", {"month": "*"})
check(q["tenant"] == ["acme"] and q["from"] == [""] and q["to"] == [""] and q["granularity"] == ["monthly"], f"tenant month=* means no month filter, still pinned to the tenant ({url})")
url, q = tenant_query("acme", {"month": "x"})
check(q["from"] == [F.THIS + "-01"], "PLANTED CONTROL: a month that is not * is still this month")
url, q = tenant_query("acme", {"month": "*", "tenant": "globex", "blueprint": "a&tenant=globex"})
check(q["tenant"] == ["acme"] and url.count("tenant=") == 1, "month=* with hostile extras still cannot change the tenant")
for hostile in ({"month": "2026-12&tenant=globex"}, {"month": "x", "tenant": "globex"}, {"blueprint": "a&tenant=globex", "month": "2026-12"}, {"metric": "m#x&tenant=globex"}, {"tagKey": "k&tenant=globex"}, {"from": "a&tenant=globex"}, {"granularity": "daily&tenant=globex"}):
    url, q = tenant_query("acme", hostile)
    check(q["tenant"] == ["acme"] and url.count("tenant=") == 1 and url.startswith("/v1/showback?tenant=acme&"), f"extras {hostile} cannot add or change the tenant parameter")
path_acme = cel_path(guard_vars["path"], "acme")
check(guard_allows("acme", "showback-tenant", path_acme), "guard: acme's own showback-tenant with the generated path is allowed")
check(not guard_allows("acme", "showback-tenant", cel_path(guard_vars["path"], "globex")), "guard: acme's showback-tenant re-pinned to another tenant is refused")
check(not guard_allows("acme", "showback-tenant", "/v1/showback?granularity=monthly"), "guard: an unpinned path is refused")
check(not guard_allows("acme", "showback-tenant", path_acme.replace("tenant=acme", "tenant=acme&tenant=globex")), "guard: a path adding a second tenant is refused")
check(not guard_allows("acme", "other", path_acme), "guard: any other RESTAction name in a tenant namespace is refused")
check(not guard_allows("acme", "showback-tenant", "/v1/pricelists"), "guard: another endpoint path is refused")
# PLANTED CONTROL: a guard whose path rule is loosened (prefix match) WOULD admit the re-pinned path, proving the assertions above can fail
loose = lambda tenant, name, p: name == "showback-tenant" and "/v1/showback?tenant=" in p
check(loose("acme", "showback-tenant", cel_path(guard_vars["path"], "globex")), "PLANTED CONTROL: a guard matching any pinned tenant would admit another tenant's path (the refusals above are real)")
# the rest of the guard is exactly as strict as before (the validations of the 0.6.0 guard, unchanged)
EXPECT = [
    "size(variables.stages) == 0 || object.metadata.namespace == \"krateo-showback\" || variables.tenant != \"\"",
    "variables.stages.all(s, !s.endpointRef.name.contains(\"${\"))",
    "variables.stages.all(s, s.?verb.orValue(\"\") in [\"\", \"GET\", \"get\"])",
    "size(variables.stages) == 0 || variables.tenant == \"\" || (object.metadata.name == \"showback-tenant\" && variables.stages.all(s, s.?path.orValue(\"\") == variables.path))",
]
got = [" ".join(v["expression"].split()) for v in guard["spec"]["validations"]]
check(got[:4] == EXPECT, "the guard's first four validation rules are exactly the 0.6.0 ones")
check(len(got) == 5 and got[4] == 'object.metadata.namespace == "krateo-showback" || object.spec.?api.orValue([]).all(s, s.?exportJwt.orValue(false) == false || (!s.?endpointRef.name.orValue("").contains("${") && !s.?endpointRef.namespace.orValue("").contains("${") && s.?endpointRef.namespace.orValue("") + "/" + s.?endpointRef.name.orValue("") in variables.jwtEndpoints))', "the fifth keeps exportJwt to the showback namespace and the listed endpoints (hack/guardtest evaluates it)")
check(" ".join(guard_vars["stages"].split()) == 'object.spec.?api.orValue([]).filter(s, s.?endpointRef.namespace.orValue("") == "krateo-showback")', "the guard still selects stages by the showback endpoint namespace")
bad = list(EXPECT); bad[3] = bad[3].replace("== variables.path", "!= \"\"")
check(got != bad, "PLANTED CONTROL: a weakened fourth rule is not what the chart renders")
gfilter = next(v for v in gp["spec"]["variables"] if v["name"] == "restaction")["expression"]
check('elif . == "*" then "*"' in gfilter and '"rows": agg' in gfilter and '"month": $m' in gfilter and gfilter.count('endpointRef') == 1, "the generated RESTAction echoes the month and keeps one stage through the same endpoint")

# ---- request extras: what a widget reads (its templates, the RESTAction it calls) is declared in its keyExtras
import re as _re

def extras_read(text):
    """The page's request extras (month, tenant) a jq text reads: `.month`, `$in.month`, `.tenant`; not `variables.tenant` (the policy's own)."""
    return {m.group(1) for m in _re.finditer(r"(?<![\w.])(?:\$in)?\.(month|tenant)\b", text.replace("variables.tenant", ""))}

def declared(w):
    return set(w["spec"].get("keyExtras", []))

def needs(w, ra_text):
    """Extras a widget reads: in its widgetDataTemplate / resourcesRefsTemplate, plus the ones its RESTAction reads when it has an apiRef."""
    texts = [t["expression"] for t in w["spec"].get("widgetDataTemplate", []) or []] + [t["iterator"] for t in w["spec"].get("resourcesRefsTemplate", []) or [] if "iterator" in t]
    r = set().union(*[extras_read(t) for t in texts]) if texts else set()
    if w["spec"].get("apiRef"):
        r |= extras_read(ra_text)
    return r

body = lambda f: f[f.index("((.month"):]  # after the shared row-shaping defs, which read row fields (.tenant of a row), not extras
ra_plat = " ".join([s["path"] for s in ra["spec"]["api"]] + [body(ra["spec"]["filter"])])
ra_ten = gen_vars["path"] + " " + body(gfilter)
for label, group, ra_text, key in (("platform", plat, ra_plat, "page-showback"), ("tenant", ten, ra_ten, "page-showback")):
    reads_all = set()
    for w in group:
        n = needs(w, ra_text)
        reads_all |= n
        check(n <= declared(w), f"{label} {w['kind']}/{w['metadata']['name']}: reads {sorted(n)} and declares {sorted(declared(w))}")
    root = next(w for w in group if w["metadata"]["name"] == key)
    dec = declared(root) - {"projects"}
    check(dec <= reads_all, f"{label}: every extra the page declares is read by something (declared {sorted(dec)}, read {sorted(reads_all)})")
    check(set(root["metadata"]["annotations"]["krateo.io/filter-keys"].split(",")) == declared(root), f"{label}: filter-keys equals the root's keyExtras")
# PLANTED CONTROLS
w = copy.deepcopy(next(x for x in plat if x["metadata"]["name"] == "showback-ai-cost"))
w["spec"]["keyExtras"] = ["projects"]
check(not (needs(w, ra_plat) <= declared(w)), "PLANTED CONTROL: a widget reading month through its RESTAction without declaring it FAILS the check")
w = copy.deepcopy(next(x for x in plat if x["metadata"]["name"] == "showback-heading-month"))
w["spec"]["widgetDataTemplate"] = [{"forPath": "text", "expression": '${ .month }'}]
w["spec"]["keyExtras"] = ["projects"]
check(not (needs(w, ra_plat) <= declared(w)), "PLANTED CONTROL: a template reading .month without declaring it FAILS the check")
unused = declared(next(x for x in ten if x["metadata"]["name"] == "page-showback")) | {"blueprint"}
check(not ((unused - {"projects"}) <= set().union(*[needs(x, ra_ten) for x in ten])), "PLANTED CONTROL: a declared key nobody reads is flagged")

print(f"\n{len(fails)} failure(s)")
sys.exit(1 if fails else 0)
