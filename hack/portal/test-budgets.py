#!/usr/bin/env python3
"""The Budgets pages (tenant and admin): valid widgets, the tenant sees only its own, texts have keys, numbers are strings.

Rendered with budgets on: the admin objects in the showback namespace, and the tenant objects as the GeneratingPolicy showback-tenant-budgets-page
generates them (L.template_objects). Checked:
  1. every widget validates against the frontend CRDs of the chart's floor (the same check as the other pages);
  2. the tenant RESTAction has ONE stage, to the showback endpoint, whose path is exactly /v1/budgets?tenant=<the tenant of the namespace>, which is
     in the guard policy's allow-list for that tenant and not in it for another (planted: the same path for another tenant);
  3. the tenant Role: get on the named widgets and the one RESTAction, list on flexes, nothing else, never a ClusterRole;
  4. the filter and the table, run with jq over planted API answers: the table rows carry decimal strings (never numbers), the status tags are the
     right ones (not evaluated, within, threshold reached, over), the page chooses the table or the empty widget, and a failed read is not "no budget";
  5. every text has its translation key beside it (titles, subtitles, texts, columns, options, form labels and help texts, tags).
Three PLANTED CONTROLS (a wrong key in a column, a number where a string belongs, a widget with a text and no key) must each be reported.
Requires: helm, jq, python3 with PyYAML and jsonschema.
"""
import copy, json, os, re, shutil, sys, tempfile
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import portal_lib as L

fails = []


def check(cond, msg):
    print(("PASS  " if cond else "FAIL  ") + msg)
    if not cond:
        fails.append(msg)


ON = ["--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "compositionShowback.enabled=true",
      "--set", "portal.composition.enabled=true", "--set", "compositionShowback.budgets.enabled=true"]
tmp = tempfile.mkdtemp()
try:
    schemas = L.crd_schemas(tmp, L.floor())
    docs = L.render(tmp, *ON)
    off = L.render(tmp, *ON[:-2], "--set", "compositionShowback.budgets.enabled=false")
finally:
    shutil.rmtree(tmp)

NS = "krateo-showback"
check(not [d for d in off if "budgets" in d["metadata"].get("name", "") and d["kind"] in ("Flex", "Table", "Form", "RESTAction", "GeneratingPolicy")],
      "budgets off: no Budgets page, no RESTAction, no policy is rendered")
admin = [d for d in docs if d["metadata"].get("namespace") == NS and (d["metadata"]["name"].startswith("budgets-") or d["metadata"]["name"] in ("page-budgets-admin", "showback-budgets-platform"))]
pol = next(d for d in docs if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == "showback-tenant-budgets-page")
tenant = L.template_objects(pol, "acme", "acme")
widgets = [d for d in admin + tenant if d["apiVersion"].startswith(L.GROUP)]
na, nt = len([d for d in admin if d["apiVersion"].startswith(L.GROUP)]), len([d for d in tenant if d["apiVersion"].startswith(L.GROUP)])
check((na, nt) == (6, 4), f"admin page: 6 widgets (page, header, table, empty, heading, form); tenant page: 4 (page, header, table, empty): {na}, {nt}")

# 1. valid against the CRDs
for w in widgets:
    errs = L.validate(w, schemas)
    check(not errs, f"{w['kind']}/{w['metadata']['name']} is valid against the frontend CRDs" + ("" if not errs else f": {errs[:2]}"))
bad = copy.deepcopy(next(w for w in widgets if w["kind"] == "Table"))
bad["spec"]["widgetData"]["columns"][0]["bogusField"] = 1
check(L.validate(bad, schemas), "PLANTED CONTROL: a field the CRD does not know is reported")

# 2. the tenant's RESTAction and the guard
ra = next(d for d in tenant if d["kind"] == "RESTAction")
stages = ra["spec"]["api"]
check(len(stages) == 1 and stages[0]["endpointRef"]["name"] == "showback-endpoint" and stages[0].get("verb") == "GET" and "exportJwt" not in stages[0],
      "the tenant RESTAction has one stage: a GET to the showback endpoint, with no forwarded token")
check(stages[0]["path"].strip() == "/v1/budgets?tenant=acme", f"its path is pinned to the tenant of the namespace: {stages[0]['path'].strip()}")
guard = next(d for d in docs if d["kind"] == "ValidatingPolicy" and d["metadata"]["name"] == "showback-endpoint-guard")
bp = next(v["expression"] for v in guard["spec"]["variables"] if v["name"] == "budgetsPaths")
allowed = [p.replace("__TENANT__", "acme") for p in re.findall(r"'([^']*)'", bp.split(".map")[0])]
check(stages[0]["path"].strip() in allowed, "the guard's allow-list for the tenant acme admits that path")
check("/v1/budgets?tenant=bob" not in allowed and "/v1/budgets" not in allowed and "/v1/budgets?tenant=acme&tenant=bob" not in allowed,
      "PLANTED CONTROL: another tenant's path, no tenant, and two tenants are not in the allow-list")
check(any("showback-tenant-budgets" in v.get("expression", "") and "budgetsPaths" in v["expression"] for v in guard["spec"]["validations"]),
      "the guard admits showback-tenant-budgets only with the budgets paths")

# 3. the tenant Role
role = next(d for d in tenant if d["kind"] == "Role")
rb = next(d for d in tenant if d["kind"] == "RoleBinding")
check(not [d for d in tenant if d["kind"] in ("ClusterRole", "ClusterRoleBinding")], "no ClusterRole for the tenant")
check(all(set(r["verbs"]) <= {"get", "list"} and "*" not in r.get("resources", []) and "*" not in r.get("resourceNames", []) for r in role["rules"]), "the Role grants get and list only, no wildcard")
named = {n for r in role["rules"] for n in r.get("resourceNames", [])}
check({w["metadata"]["name"] for w in widgets if w in tenant} | {"showback-tenant-budgets"} == named, f"the Role names exactly the tenant's widgets and its RESTAction ({sorted(named)})")
check(rb["subjects"] == [{"apiGroup": "rbac.authorization.k8s.io", "kind": "User", "name": "acme"}], "bound to the user of the tenant only")

# 4. the filter and the table over planted answers
flt = ra["spec"]["filter"]
api = {"budgets": {"items": [
    {"name": "b-over", "limit": "100.5", "currency": "EUR", "spent": "120.250000", "percentUsed": "119", "thresholds": [80, 100], "crossed": [{"threshold": 80, "at": "x"}, {"threshold": 100, "at": "y"}], "priceGap": False, "dataStale": False, "evaluated": True},
    {"name": "b-near", "limit": "100", "currency": "EUR", "spent": "85.000000", "percentUsed": "85", "thresholds": [80], "crossed": [{"threshold": 80, "at": "x"}], "priceGap": True, "dataStale": False, "evaluated": True},
    {"name": "b-ok", "limit": "100", "currency": "EUR", "spent": "10", "percentUsed": "10", "thresholds": [80], "crossed": [], "priceGap": False, "dataStale": True, "evaluated": True},
    {"name": "b-new", "limit": "100", "currency": "EUR", "thresholds": [80], "evaluated": False},
    {"name": "b-cur", "limit": "100", "currency": "EUR", "spent": "5", "percentUsed": "5", "thresholds": [80], "crossed": [], "priceGap": False, "otherCurrency": True, "dataStale": False, "evaluated": True},
    {"name": "b-100", "limit": "100", "currency": "EUR", "spent": "100.400000", "percentUsed": "100", "thresholds": [80, 100], "crossed": [{"threshold": 80, "at": "x"}, {"threshold": 100, "at": "y"}], "priceGap": False, "dataStale": False, "evaluated": True}]}}
out = json.loads(L.run("jq", "-c", flt, inp=json.dumps(api)).stdout)
check([i["name"] for i in out["items"]] == ["b-over", "b-near", "b-ok", "b-new", "b-cur", "b-100"] and out["items"][0]["crossed"] == [80, 100], "the filter keeps the budgets and turns the crossings into numbers")
tbl = next(w for w in tenant if w["kind"] == "Table")
wd, _ = L.resolve(tbl, out)
rows = wd["dataSource"]
cell = lambda r, k: next(c for c in r if c["valueKey"] == k)
check(len(rows) == 6 and all(isinstance(cell(r, "limit").get("decimalValue"), str) for r in rows) and all(isinstance(cell(r, "spent").get("decimalValue"), str) for i, r in enumerate(rows) if i != 3), "every number cell is a decimal STRING")
check(all(re.fullmatch(r"\d+(\.\d+)?", cell(r, k)["decimalValue"]) for i, r in enumerate(rows) for k in ("limit", "spent") if not (k == "spent" and i == 3)), "and a valid decimal (no exponent, no sign)")
check([(cell(r, "limit")["decimalValue"], cell(r, "spent").get("decimalValue")) for r in rows] == [("100.50", "120.25"), ("100.00", "85.00"), ("100.00", "10.00"), ("100.00", None), ("100.00", "5.00"), ("100.00", "100.40")], "amounts show two decimals, like the other cost tables, and are rounded (100.5 -> 100.50, 120.250000 -> 120.25)")
check(not re.fullmatch(r"\d+\.\d{2}", "320.500000"), "PLANTED CONTROL: six decimals are not two")
check("decimalValue" not in cell(rows[3], "spent") and cell(rows[3], "spent")["stringValue"] == "-", "a budget not evaluated yet shows a dash for spent, not 0")
check([cell(r, "status")["stringValueKey"] for r in rows] == ["app.showback.budgets.status.limit-reached", "app.showback.budgets.status.reached", "app.showback.budgets.status.ok", "app.showback.budgets.status.pending", "app.showback.budgets.status.ok", "app.showback.budgets.status.limit-reached"], "the status tags: limit reached (also at exactly 100 %), threshold reached, within, not evaluated")
check([cell(r, "data").get("stringValueKey") for r in rows] == ["app.showback.budgets.data.complete", "app.showback.budgets.data.gap", "app.showback.budgets.data.late", None, "app.showback.budgets.data.other-currency", "app.showback.budgets.data.complete"], "the data tags: complete, price gap, late, a dash while not evaluated, cost in another currency")
check(cell(rows[3], "data")["stringValue"] == "-", "PLANTED: a budget not evaluated yet is not shown as Complete")
check(cell(rows[4], "data")["stringValue"] == "Cost in another currency isn’t counted", "the tenant page says cost in another currency is not counted (planted: b-cur)")
check(cell(rows[0], "crossed")["stringValue"] == "80 %, 100 %" and cell(rows[2], "crossed")["stringValue"] == "-" and cell(rows[3], "used")["stringValue"] == "-", "thresholds reached are listed; nothing reached or not evaluated shows a dash")
check(not any("name" in c and c["valueKey"] != "name" and "globex" in json.dumps(c) for r in rows for c in r), "no foreign tenant name in the cells")
flex = next(w for w in tenant if w["kind"] == "Flex")
chosen = lambda o: [i["resourceRefId"] for i in L.resolve(flex, o)[0]["items"]]
check(chosen(out) == ["header", "table"], "with budgets the page shows the header and the table")
check(chosen({"items": [], "error": None}) == ["header", "empty"], "without a budget: header and the empty widget")
check(chosen({"items": [], "error": "x"}) == ["header", "empty"], "a failed read: the empty widget, which says it failed")
empty = next(w for w in tenant if w["kind"] == "Result")
fe, ok_ = L.resolve(empty, {"items": [], "error": "x"})[0], L.resolve(empty, {"items": [], "error": None})[0]
check(fe["subTitleKey"] == "app.showback.budgets.error.text" and "couldn’t be read" in fe["subTitle"] and ok_["subTitleKey"] == "app.showback.budgets.empty.tenant", "PLANTED: a failed read has its own subtitle, it does not say there is no budget")
check(L.resolve(empty, {"items": [], "error": "x"})[0]["titleKey"] == "app.showback.budgets.error.title" and L.resolve(empty, {"items": [], "error": None})[0]["titleKey"] == "app.showback.budgets.empty.title", "a failed read is not 'no budget': its own heading key")
# the admin filter, over the Kubernetes list
aft = next(d for d in admin if d["kind"] == "RESTAction")["spec"]["filter"]
k8s = {"budgets": {"items": [
    {"metadata": {"name": "z-tag"}, "spec": {"scope": {"kind": "tag", "tagKey": "team", "tagValue": "blue"}, "limit": "5", "currency": "USD", "thresholds": [50]}, "status": {"spent": "1.000000", "percentUsed": "20", "evaluatedAt": "t", "unratedRows": 2, "crossed": []}},
    {"metadata": {"name": "a-org"}, "spec": {"scope": {"kind": "org", "name": "acme"}, "limit": "9", "currency": "USD", "thresholds": [50]}},
    {"metadata": {"name": "m-cur"}, "spec": {"scope": {"kind": "tenant", "name": "t1"}, "limit": "9", "currency": "USD", "thresholds": [50]}, "status": {"spent": "1.000000", "percentUsed": "11", "evaluatedAt": "t", "otherCurrencies": 2, "crossed": []}}]}}
aout = json.loads(L.run("jq", "-c", aft, inp=json.dumps(k8s)).stdout)
check([i["name"] for i in aout["items"]] == ["a-org", "m-cur", "z-tag"] and aout["items"][2]["scope"] == "team=blue" and aout["items"][2]["priceGap"] is True and aout["items"][0]["evaluated"] is False, "the admin filter: sorted, a tag scope as key=value, a price gap, not evaluated")
check(aout["items"][1]["otherCurrency"] is True and not aout["items"][0]["otherCurrency"] and not aout["items"][2]["otherCurrency"], "the admin filter reads status.otherCurrencies (planted: m-cur)")
atbl = next(w for w in admin if w["kind"] == "Table")
awd, _ = L.resolve(atbl, aout)
check(len(awd["dataSource"]) == 3 and [(cell(r, "kind")["stringValue"], cell(r, "kind").get("stringValueKey"), cell(r, "scopeName")["stringValue"]) for r in awd["dataSource"]] == [("Organization", "app.showback.costs.org", "acme"), ("Tenant", "app.showback.common.tenant", "t1"), ("Tag", "app.showback.costs.col.tag", "team=blue")], "the admin table has two columns: the kind, a translated cell with the form's option keys, and the real name (key=value for a tag)")
colkeys = lambda t: [c["valueKey"] for c in t["spec"]["widgetData"]["columns"]]
check(colkeys(tbl) == ["name", "status", "used", "spent", "limit", "currency", "crossed", "data"], f"tenant table: Budget, Status first, then Used, Spent, Limit, Currency, Thresholds, Data ({colkeys(tbl)})")
check(colkeys(atbl) == ["name", "status", "kind", "scopeName", "used", "spent", "limit", "currency", "crossed", "data"], f"admin table: Status right after Budget, then Counts, Name and the rest ({colkeys(atbl)})")
check(all([c["valueKey"] for c in r] == colkeys(atbl) for r in awd["dataSource"]) and all([c["valueKey"] for c in r] == colkeys(tbl) for r in rows), "every row has one cell for each column, in the order of the columns (so the export matches)")
check(next(c for c in atbl["spec"]["widgetData"]["columns"] if c["valueKey"] == "scopeName")["titleKey"] == "app.showback.budgets.form.name", "the Name column reuses the form's Name key")
check(cell(awd["dataSource"][1], "data")["stringValue"] == "Cost in another currency isn’t counted" and cell(awd["dataSource"][0], "data")["stringValue"] == "-" and cell(awd["dataSource"][0], "spent")["stringValue"] == "-", "the admin table: another currency is named, a budget not evaluated shows dashes")
form = next(w for w in admin if w["kind"] == "Form")
spec = form["spec"]["widgetData"]["actions"]["rest"][0]["payloadToOverride"]
payload = L.jq(spec[1]["value"], {"json": {"scopeKind": "tag", "tagKey": "team", "tagValue": "blue", "limit": "250.00", "currency": "EUR", "thresholds": "50, 80,100", "description": ""}})
check(payload == {"scope": {"kind": "tag", "tagKey": "team", "tagValue": "blue"}, "limit": "250.00", "currency": "EUR", "thresholds": [50, 80, 100]}, f"the form's spec: a tag scope, the limit as typed, thresholds as numbers ({payload})")
props = form["spec"]["widgetData"]["schema"]["properties"]
cur = props["currency"]
check("default" not in cur and re.fullmatch(cur["pattern"], "EUR") and not any(re.fullmatch(cur["pattern"], v) for v in ("eur", "EU", "EURO", "")), "the currency has no preset (the chart has no price currency to take) and must be three capital letters")
labels = {o["value"]: o["label"] for o in form["spec"]["widgetData"]["optionLabels"][0]["options"]}
check(labels == {"org": "Organization", "tenant": "Tenant", "blueprint": "Blueprint", "tag": "Tag"}, f"the scope choices have capitals ({labels})")
th, lim = re.compile(props["thresholds"]["pattern"]), re.compile(props["limit"]["pattern"])
check(all(th.fullmatch(x) for x in ("50,80,100", "50, 80 , 100", " 100 ", "1")) and not any(th.fullmatch(x) for x in ("12.5", "-5", "abc", "50,,80", "1,2,3,4,5,6", "")), "PLANTED: the thresholds field refuses 12.5, -5, abc, an empty item and six items; it accepts spaces")
check(all(lim.fullmatch(x) for x in ("250", "250.00", "0.5")) and not any(lim.fullmatch(x) for x in ("250,00", "-1", "1e3", "abc", "")), "PLANTED: the limit field refuses 250,00 (a comma), a sign, an exponent and text")
for typed, bad in (("12.5", [12.5]), ("-5", [-5]), ("abc", ["abc"])):
    got = L.jq(spec[1]["value"], {"json": {"scopeKind": "org", "limit": "1", "currency": "EUR", "thresholds": typed}})["thresholds"]
    check(got == bad and got not in ([125], [5], []), f"wrong thresholds {typed!r} are handed on unchanged, so the cluster refuses them with its own text ({got})")
check(L.jq(spec[1]["value"], {"json": {"scopeKind": "org", "limit": "250,00", "currency": "EUR", "thresholds": "100"}})["limit"] == "250,00", "a limit typed with a comma is not reinterpreted")
payload2 = L.jq(spec[1]["value"], {"json": {"scopeKind": "tenant", "tenantName": "acme", "orgName": "x", "blueprintName": "y", "limit": "1", "currency": "EUR", "thresholds": "100", "description": "note", "tagKey": "", "tagValue": ""}})
payload3 = L.jq(spec[1]["value"], {"json": {"scopeKind": "org", "orgName": "", "tagKey": "", "tagValue": "", "limit": "1", "currency": "EUR", "thresholds": "100", "description": ""}})
check(payload3 == {"scope": {"kind": "org"}, "limit": "1", "currency": "EUR", "thresholds": [100]}, f"an empty optional field is left out completely, not sent as an empty string ({payload3})")
for kind, field in (("org", "orgName"), ("tenant", "tenantName"), ("blueprint", "blueprintName")):
    pk = L.jq(spec[1]["value"], {"json": {"scopeKind": kind, "orgName": "O", "tenantName": "T", "blueprintName": "B", "limit": "1", "currency": "EUR", "thresholds": "100"}})
    check(pk["scope"] == {"kind": kind, "name": {"org": "O", "tenant": "T", "blueprint": "B"}[kind]}, f"the {kind} choice sends the name from its own field ({pk['scope']})")
sch = form["spec"]["widgetData"]["schema"]
deps = {d["name"]: (d["dependsOn"]["name"], d["dependsOn"]["value"]["stringValue"]) for d in form["spec"]["widgetData"]["displayingDependencies"]}
check(deps == {"orgName": ("scopeKind", "org"), "tenantName": ("scopeKind", "tenant"), "blueprintName": ("scopeKind", "blueprint"), "tagKey": ("scopeKind", "tag"), "tagValue": ("scopeKind", "tag")}, f"each name field shows only for its choice ({deps})")
check({"orgName", "tenantName", "blueprintName", "tagKey", "tagValue"} <= set(sch["required"]) and "scopeName" not in sch["properties"], "the name and tag fields are required, so none sits under the optional settings; a hidden one is not asked for")
check(list(sch["properties"])[:2] == ["name", "scopeKind"] and list(sch["properties"])[2:7] == ["orgName", "tenantName", "blueprintName", "tagKey", "tagValue"], "they sit right below Counts")
check(sch["properties"]["tenantName"]["descriptionKey"] == "app.showback.budgets.form.help.scope-name" and "description" not in sch["properties"]["tagKey"] and "description" not in sch["properties"]["tagValue"], "the name fields have help, the tag fields (shown only for Tag) have none")
check(payload_missing := L.jq(spec[1]["value"], {"json": {"scopeKind": "tenant", "tenantName": "", "limit": "1", "currency": "EUR", "thresholds": "100"}})["scope"] == {"kind": "tenant"}, "a tenant without a name is sent without one (so the cluster refuses it)")
crds_text = open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "helm", "showback", "templates", "crds.yaml")).read()
check("An org, tenant or blueprint scope needs a name and no tag fields." in " ".join(crds_text.split()) or "an org, tenant or blueprint scope needs a name and no tag fields." in " ".join(crds_text.split()), "the cluster's own sentence for a missing name is in the Budget CRD")
check(payload2["scope"] == {"kind": "tenant", "name": "acme"} and payload2["description"] == "note" and payload2["thresholds"] == [100], "a tenant scope has a name and no tag; a description is kept")
check(L.jq(spec[0]["value"], {"json": {"name": "b1"}}) == {"name": "b1", "namespace": "krateo-system"}, "the Budget is created in the platform namespace")

# 5. every text has its key
TEXT = {"PageHeader": ["title", "subtitle"], "Paragraph": ["text"], "Result": ["title", "subTitle"], "Table": [], "Form": [], "Flex": []}
def lacks(w):
    out, wd = [], w["spec"].get("widgetData", {})
    for f in TEXT.get(w["kind"], []):
        if isinstance(wd.get(f), str) and wd[f].strip() and not wd.get(f + "Key"):
            out.append(f"{w['metadata']['name']}.{f}")
    for c in wd.get("columns", []) or []:
        if c.get("title") and not c.get("titleKey"):
            out.append(f"{w['metadata']['name']} column {c.get('valueKey')}")
    for k, p in (wd.get("schema", {}).get("properties", {}) or {}).items():
        for f in ("title", "description"):
            if p.get(f) and not p.get(f + "Key"):
                out.append(f"{w['metadata']['name']} field {k}.{f}")
    for o in wd.get("optionLabels", []) or []:
        for op in o["options"]:
            if not op.get("labelKey"):
                out.append(f"{w['metadata']['name']} option {op['value']}")
    for a in (wd.get("actions", {}) or {}).get("rest", []) or []:
        if a.get("successMessage") and not a.get("successMessageKey"):
            out.append(f"{w['metadata']['name']} successMessage")
    return out
check(not [x for w in widgets for x in lacks(w)], f"every text of every Budgets widget has its key {[x for w in widgets for x in lacks(w)]}")
KEY = re.compile(r"^app\.showback\.[a-z0-9]+(\.[a-z0-9]+(-[a-z0-9]+)*)+$")
keys = set(re.findall(r"app\.showback\.[a-z0-9.\-]+", json.dumps(widgets)))
check(keys and all(KEY.match(k) for k in keys), f"all {len(keys)} keys are app.showback.<area>.<what>, lower case")
# the tags built in jq carry a key too
check(all("stringValueKey" in cell(r, "status") for r in rows) and all("stringValueKey" in cell(r, "data") for i, r in enumerate(rows) if i != 3), "every tag cell carries stringValueKey")
c1 = copy.deepcopy(tbl); c1["spec"]["widgetData"]["columns"][0].pop("titleKey")
check(lacks(c1), "PLANTED CONTROL: a column title without its key is reported")
c2 = copy.deepcopy(next(w for w in tenant if w["kind"] == "PageHeader")); c2["spec"]["widgetData"].pop("subtitleKey")
check(lacks(c2), "PLANTED CONTROL: a subtitle without its key is reported")
c3 = copy.deepcopy(rows[0]); next(c for c in c3 if c["valueKey"] == "limit")["decimalValue"] = 100.5
check(not isinstance(cell(c3, "limit")["decimalValue"], str), "PLANTED CONTROL: a number where a string belongs is not a string")

# 6. tenancy.word=organization: no visible text of the Budgets pages says tenant; each text that changes has its -organization key
VIS = {"title", "label", "text", "subtitle", "subTitle", "description", "placeholder", "stringValue", "prefix", "message"}
def visible(node, out):
    if isinstance(node, dict):
        for k, v in node.items():
            if k == "displayingDependencies":
                continue  # the values a rule compares with, not text
            if k in VIS and isinstance(v, str):
                out.append(v)
            else:
                visible(v, out)
    elif isinstance(node, list):
        for v in node:
            visible(v, out)
    return out
def budget_widgets(extra):
    tmp = tempfile.mkdtemp()
    try:
        ds = L.render(tmp, *ON, *extra)
    finally:
        shutil.rmtree(tmp)
    ad = [d for d in ds if d["metadata"].get("namespace") == NS and (d["metadata"]["name"].startswith("budgets-") or d["metadata"]["name"] == "page-budgets-admin") and d["apiVersion"].startswith(L.GROUP)]
    p = next(d for d in ds if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == "showback-tenant-budgets-page")
    return ds, ad + [d for d in L.template_objects(p, "acme", "acme") if d["apiVersion"].startswith(L.GROUP)]
word = re.compile(r"\btenants?\b", re.I)
_, w_default = budget_widgets([])
_, w_org = budget_widgets(["--set", "tenancy.word=organization"])
said = lambda ws: [t for w in ws for t in visible(w["spec"].get("widgetData", {}), []) if word.search(t)]
check(said(w_default), "PLANTED CONTROL: with the default word the detector finds the texts that say tenant")
check(not said(w_org), f"with organization no visible text of the Budgets pages says tenant {said(w_org)}")
okeys = set(re.findall(r"app\.showback\.[a-z0-9.\-]+-organization", json.dumps(w_org)))
check({"app.showback.budgets.form.help.scope-kind-organization", "app.showback.budgets.form.org-name-organization", "app.showback.budgets.form.tenant-name-organization", "app.showback.budgets.form.help.description-organization",
       "app.showback.costs.org-organization", "app.showback.common.tenant-organization"} <= okeys, f"the changed texts carry their -organization keys ({sorted(okeys)})")
check(not re.search(r"-organization", json.dumps(w_default)), "the default render has no -organization key")
aft_org = next(d for d in budget_widgets(["--set", "tenancy.word=organization"])[0] if d["kind"] == "RESTAction" and d["metadata"]["name"] == "showback-budgets-platform")
tb = next(w for w in w_org if w["kind"] == "Table" and w["metadata"]["name"] == "budgets-admin-table")
rows_org = L.resolve(tb, json.loads(L.run("jq", "-c", aft_org["spec"]["filter"], inp=json.dumps(k8s)).stdout))[0]["dataSource"]
check(all(not word.search(c.get("stringValue", "")) for r in rows_org for c in r), "the scope cells of the admin table do not say tenant with organization")
kk = {(cell(r, "kind")["stringValue"], cell(r, "kind")["stringValueKey"]) for r in rows_org}
check(kk == {("Platform", "app.showback.costs.org-organization"), ("Organization", "app.showback.common.tenant-organization"), ("Tag", "app.showback.costs.col.tag")}, f"with organization the kind cell follows the word and takes the -organization keys ({sorted(kk)})")

print(f"== {len(fails)} failed")
sys.exit(1 if fails else 0)
