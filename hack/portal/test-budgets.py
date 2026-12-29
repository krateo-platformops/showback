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
check((na, nt) == (8, 5), f"admin page: 8 widgets (page, header, table, empty, retry, create button, add form, change form); tenant page: 5 (page, header, table, empty, retry): {na}, {nt}")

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
check("decimalValue" not in cell(rows[3], "spent") and cell(rows[3], "spent")["stringValue"] == "—", "a budget not evaluated yet shows a dash (—) for spent, not 0")
check([cell(r, "status")["stringValueKey"] for r in rows] == ["app.showback.budgets.status.limit-reached", "app.showback.budgets.status.reached", "app.showback.budgets.status.ok", "app.showback.budgets.status.pending", "app.showback.budgets.status.ok", "app.showback.budgets.status.limit-reached"], "the status tags: limit reached (also at exactly 100 %), threshold reached, within, not evaluated")
check([cell(r, "data").get("stringValueKey") for r in rows] == ["app.showback.budgets.data.complete", "app.showback.budgets.data.gap", "app.showback.budgets.data.late", None, "app.showback.budgets.data.other-currency", "app.showback.budgets.data.complete"], "the data tags: complete, price gap, late, a dash while not evaluated, cost in another currency")
check(cell(rows[3], "data")["stringValue"] == "—", "PLANTED: a budget not evaluated yet is not shown as Complete")
check([cell(rows[i], "data")["kind"] for i in (0, 5)] == ["jsonSchemaType", "jsonSchemaType"] and all(cell(rows[i], "data")["kind"] == "tag" for i in (1, 2, 4)), "Complete is plain text; only a gap (price gap, late, another currency) is a coloured tag")
check(cell(rows[4], "data")["stringValue"] == "Cost in another currency isn’t counted", "the tenant page says cost in another currency is not counted (planted: b-cur)")
check(cell(rows[0], "crossed")["stringValue"] == "80 %, 100 %" and cell(rows[2], "crossed")["stringValue"] == "—" and cell(rows[3], "used")["stringValue"] == "—", "thresholds reached are listed; nothing reached or not evaluated shows a dash (—)")
check(not any("name" in c and c["valueKey"] != "name" and "globex" in json.dumps(c) for r in rows for c in r), "no foreign tenant name in the cells")
flex = next(w for w in tenant if w["kind"] == "Flex")
chosen = lambda o: [i["resourceRefId"] for i in L.resolve(flex, o)[0]["items"]]
check(chosen(out) == ["header", "table"], "with budgets the page shows the header and the table")
check(chosen({"items": [], "error": None}) == ["header", "empty"], "without a budget: header and the empty widget")
check(chosen({"items": [], "error": "x"}) == ["header", "empty", "retry"], "a failed read: the failure notice and the Try again button")
check(chosen({"items": [], "error": None}) == ["header", "empty"], "no budget and no failure: no Try again button")
empty = next(w for w in tenant if w["kind"] == "Result")
fe, ok_ = L.resolve(empty, {"items": [], "error": "x"})[0], L.resolve(empty, {"items": [], "error": None})[0]
check(fe["subTitle"] == "" and fe["subTitleKey"] == "" and ok_["subTitleKey"] == "app.showback.budgets.empty.tenant", "PLANTED: a failed read is a title only, no second sentence; an empty list keeps its sentence")
retry = next(w for w in tenant if w["kind"] == "Button")
rw = retry["spec"]["widgetData"]
rr = retry["spec"]["resourcesRefs"]["items"][0]
check(rw["labelKey"] == "app.common.action.retry" and rw["type"] == "default" and "navigate" not in rw["actions"] and rw["actions"]["rest"][0]["resourceRefId"] == rr["id"] and rr["verb"] == "GET" and rr["resource"] == "restactions" and rr["name"] == "showback-tenant-budgets", "the failed state has a Try again button that reads the page's own RESTAction again (a GET; opening the page again would show the answer kept for 30 seconds)")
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
check(colkeys(atbl) == ["name", "status", "used", "spent", "limit", "currency", "kind", "scopeName", "crossed", "data"], f"admin table: Used right after Status (also on a narrow screen), then the money, then Counts and Name ({colkeys(atbl)})")
check([c.get("numberFormat") for c in atbl["spec"]["widgetData"]["columns"] if c["valueKey"] in ("spent", "limit")] == ["grouped", "grouped"] and [c.get("numberFormat") for c in tbl["spec"]["widgetData"]["columns"] if c["valueKey"] in ("spent", "limit")] == ["grouped", "grouped"], "money columns are grouped (9.000,00 in Italian, 9,000.00 in English)")
check(all([c["valueKey"] for c in r] == colkeys(atbl) for r in awd["dataSource"]) and all([c["valueKey"] for c in r] == colkeys(tbl) for r in rows), "every row has one cell for each column, in the order of the columns (so the export matches)")
check(next(c for c in atbl["spec"]["widgetData"]["columns"] if c["valueKey"] == "scopeName")["titleKey"] == "app.showback.budgets.col.scope-name", "the Name column has its own key")
check(cell(awd["dataSource"][1], "data")["stringValue"] == "Cost in another currency isn’t counted" and cell(awd["dataSource"][0], "data")["stringValue"] == "—" and cell(awd["dataSource"][0], "spent")["stringValue"] == "—", "the admin table: another currency is named, a budget not evaluated shows dashes (—)")
form = next(w for w in admin if w["kind"] == "Form")
spec = form["spec"]["widgetData"]["actions"]["rest"][0]["payloadToOverride"]
payload = L.jq(spec[1]["value"], {"json": {"scopeKind": "tag", "tagKey": "team", "tagValue": "blue", "limit": 250.5, "currency": "EUR", "thresholds": "50, 80,100", "description": ""}})
check(payload == {"scope": {"kind": "tag", "tagKey": "team", "tagValue": "blue"}, "limit": "250.5", "currency": "EUR", "thresholds": [50, 80, 100]}, f"the form's spec: a tag scope, the limit as a decimal text, thresholds as numbers ({payload})")
props = form["spec"]["widgetData"]["schema"]["properties"]
cur = props["currency"]
check("default" not in cur and re.fullmatch(cur["pattern"], "EUR") and not any(re.fullmatch(cur["pattern"], v) for v in ("eur", "EU", "EURO", "")), "the currency has no fixed preset in the schema and must be three capital letters")
labels = {o["value"]: o["label"] for o in form["spec"]["widgetData"]["optionLabels"][0]["options"]}
check(labels == {"org": "Organization", "tenant": "Tenant", "blueprint": "Blueprint", "tag": "Tag"}, f"the scope choices have capitals ({labels})")
th = re.compile(props["thresholds"]["pattern"])
check(all(th.fullmatch(x) for x in ("50,80,100", "50, 80 , 100", " 100 ", "1")) and not any(th.fullmatch(x) for x in ("12.5", "-5", "abc", "50,,80", "1,2,3,4,5,6", "")), "PLANTED: the thresholds field refuses 12.5, -5, abc, an empty item and six items; it accepts spaces")
check(props["limit"]["type"] == "number" and props["limit"]["minimum"] > 0 and props["limit"]["descriptionKey"] == "app.showback.budgets.form.help.limit" and props["limit"]["description"] == "The most you want to spend in a month.", "the limit is a number field (above zero) with the help text 'The most you want to spend in a month.'")
for typed, bad in (("12.5", [12.5]), ("-5", [-5]), ("abc", ["abc"])):
    got = L.jq(spec[1]["value"], {"json": {"scopeKind": "org", "limit": 1, "currency": "EUR", "thresholds": typed}})["thresholds"]
    check(got == bad and got not in ([125], [5], []), f"wrong thresholds {typed!r} are handed on unchanged, so the cluster refuses them with its own text ({got})")
check(L.jq(spec[1]["value"], {"json": {"scopeKind": "org", "limit": 9000, "currency": "EUR", "thresholds": "100"}})["limit"] == "9000", "a whole limit is sent as 9000, not 9000.0 or 9e3")
payload2 = L.jq(spec[1]["value"], {"json": {"scopeKind": "tenant", "tenantName": "acme", "orgName": "x", "blueprintName": "y", "limit": 1, "currency": "EUR", "thresholds": "100", "description": "note", "tagKey": "", "tagValue": ""}})
payload3 = L.jq(spec[1]["value"], {"json": {"scopeKind": "org", "orgName": "", "tagKey": "", "tagValue": "", "limit": 1, "currency": "EUR", "thresholds": "100", "description": ""}})
check(payload3 == {"scope": {"kind": "org"}, "limit": "1", "currency": "EUR", "thresholds": [100]}, f"an empty optional field is left out completely, not sent as an empty string ({payload3})")
for kind, field in (("org", "orgName"), ("tenant", "tenantName"), ("blueprint", "blueprintName")):
    pk = L.jq(spec[1]["value"], {"json": {"scopeKind": kind, "orgName": "O", "tenantName": "T", "blueprintName": "B", "limit": 1, "currency": "EUR", "thresholds": "100"}})
    check(pk["scope"] == {"kind": kind, "name": {"org": "O", "tenant": "T", "blueprint": "B"}[kind]}, f"the {kind} choice sends the name from its own field ({pk['scope']})")
sch = form["spec"]["widgetData"]["schema"]
deps = {d["name"]: (d["dependsOn"]["name"], d["dependsOn"]["value"]["stringValue"]) for d in form["spec"]["widgetData"]["displayingDependencies"]}
check(deps == {"orgName": ("scopeKind", "org"), "tenantName": ("scopeKind", "tenant"), "blueprintName": ("scopeKind", "blueprint"), "tagKey": ("scopeKind", "tag"), "tagValue": ("scopeKind", "tag")}, f"each name field shows only for its choice ({deps})")
check({"budgetName", "orgName", "tenantName", "blueprintName", "tagKey", "tagValue"} <= set(sch["required"]) and "scopeName" not in sch["properties"], "the name and tag fields are required, so none sits under the optional settings; a hidden one is not asked for")
check(list(sch["properties"])[:2] == ["budgetName", "scopeKind"] and list(sch["properties"])[2:7] == ["orgName", "tenantName", "blueprintName", "tagKey", "tagValue"] and "name" not in sch["properties"], "they sit right below Counts, and no field is called name (it would be drawn as a section of its own: the form is one section)")
check(sch["properties"]["tenantName"]["descriptionKey"] == "app.showback.budgets.form.help.scope-name" and sch["properties"]["tagKey"]["descriptionKey"] == "app.showback.budgets.form.help.tag" and "descriptionKey" not in sch["properties"]["tagValue"] and "description" not in sch["properties"]["tagValue"], "the name fields and the tag key have help; the tag help (no list is offered) stands under the tag key only")
check(payload_missing := L.jq(spec[1]["value"], {"json": {"scopeKind": "tenant", "tenantName": "", "limit": 1, "currency": "EUR", "thresholds": "100"}})["scope"] == {"kind": "tenant"}, "a tenant without a name is sent without one (so the cluster refuses it)")
crds_text = open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "helm", "showback", "templates", "crds.yaml")).read()
check("An org, tenant or blueprint scope needs a name and no tag fields." in " ".join(crds_text.split()) or "an org, tenant or blueprint scope needs a name and no tag fields." in " ".join(crds_text.split()), "the cluster's own sentence for a missing name is in the Budget CRD")
check(payload2["scope"] == {"kind": "tenant", "name": "acme"} and payload2["description"] == "note" and payload2["thresholds"] == [100], "a tenant scope has a name and no tag; a description is kept")
check(L.jq(spec[0]["value"], {"json": {"budgetName": "b1"}}) == {"name": "b1", "namespace": "krateo-system"}, "the Budget is created in the platform namespace")


# 4b. the menu of each row, the Create button, the lists, the change form
wda = atbl["spec"]["widgetData"]
check([r["actionId"] for r in wda["rowActions"]] == ["change", "delete"] and wda["rowActions"][1].get("danger") is True and "rowActions" not in tbl["spec"]["widgetData"], "the admin table has a row menu with Change and Delete (red); the tenant table has none")
dele = wda["actions"]["rest"][0]
check(dele["target"] == {"verb": "DELETE", "apiVersion": "showback.krateo.io/v1alpha1", "resource": "budgets", "name": "${name}", "namespace": "krateo-system"} and dele["requireConfirmation"] is True and dele["confirmation"]["titleKey"] == "app.showback.budgets.delete.title", "Delete removes the Budget of the row in the platform namespace, after a confirmation")
chg = wda["actions"]["openDrawer"][0]
check(chg["extras"] == {"rowName": "name"} and chg["resourceRefId"] == "edit-form" and wda["allowedResources"] == [], "Change opens the change form in a side panel with the budget of the row as rowName")
check("changed on the resource itself" not in json.dumps(widgets) and "Budget resource itself" not in json.dumps(widgets), "the sentence 'a budget is changed on the resource itself' is gone")
hdr = next(w for w in admin if w["kind"] == "PageHeader")
btn = next(w for w in admin if w["kind"] == "Button" and w["metadata"]["name"] == "budgets-admin-create")
check(hdr["spec"]["widgetData"]["items"] == [{"resourceRefId": "create"}] and btn["spec"]["widgetData"]["actions"]["openDrawer"][0]["resourceRefId"] == "add-form" and btn["spec"]["widgetData"]["labelKey"] == "app.showback.budgets.create.button", "the Create budget button sits at the right of the page header and opens the add form in a side panel")
aflex = next(w for w in admin if w["kind"] == "Flex")
achosen = lambda o: [i["resourceRefId"] for i in L.resolve(aflex, o)[0]["items"]]
check(L.resolve(aflex, {"items": [], "error": "x"})[0]["align"] == "center" and L.resolve(aflex, aout)[0]["align"] == "stretch" and L.resolve(next(w for w in tenant if w["kind"] == "Flex"), {"items": [], "error": "x"})[0]["align"] == "center", "a failed read centres the notice and its button; the table page is full width")
check(achosen(aout) == ["header", "table"] and achosen({"items": [], "error": "x"}) == ["header", "empty", "retry"] and "form" not in achosen(aout), "the admin page no longer holds the form below the table")
fa = next(w for w in admin if w["kind"] == "Form" and w["metadata"]["name"] == "budgets-add")
refs = {r["id"]: r["name"] for r in fa["spec"]["resourcesRefs"]["items"]}
auto = {a["name"]: a for a in fa["spec"]["widgetData"]["autocomplete"]}
check(set(auto) == {"orgName", "tenantName", "blueprintName"} and all(a["resourceRefId"] in refs and a["closed"] is False for a in auto.values()), "organization, tenant and blueprint are chosen from a list that also accepts a typed name")
opts = {d["metadata"]["name"]: d for d in docs if d["kind"] == "RESTAction" and d["metadata"]["name"].startswith("showback-budgets-options-")}
cur_ra = opts.pop("showback-budgets-options-currency")
check(set(opts) == set(refs.values()), f"each list is a RESTAction of the chart ({sorted(opts)})")
check(fa["spec"]["apiRef"]["name"] == "showback-budgets-options-currency" and cur_ra["spec"]["api"][0].get("exportJwt") is True and cur_ra["spec"]["api"][0].get("verb") == "GET" and cur_ra["spec"]["api"][0].get("continueOnError") is True, "the add form reads the currencies as the signed-in person, and opens even if that read fails")
def prefill(rows):
    out = json.loads(L.run("jq", "-c", cur_ra["spec"]["filter"], inp=json.dumps({"overview": {"items": rows}})).stdout)
    return L.resolve(fa, out)[0]["initialValues"]
check(prefill([{"currency": "EUR"}, {"currency": "EUR"}, {"currency": ""}]) == {"thresholds": "50,80,100", "currency": "EUR"}, "exactly one currency among the costs: the add form starts with it")
check(all(prefill(r) == {"thresholds": "50,80,100"} for r in ([], [{"currency": "EUR"}, {"currency": "USD"}])) and L.resolve(fa, {})[0]["initialValues"] == {"thresholds": "50,80,100"}, "no costs, two currencies or a failed read: the currency stays empty")
ov = {"overview": {"items": [{"org": "o1", "tenant": "t1", "blueprint": "b1"}, {"org": "o1", "tenant": "t2", "blueprint": "b1"}, {"org": "", "tenant": "*", "blueprint": ""}]}}
got = {n.rsplit("-", 1)[1]: json.loads(L.run("jq", "-c", d["spec"]["filter"], inp=json.dumps(ov)).stdout) for n, d in opts.items()}
check(got == {"org": [{"label": "o1", "value": "o1"}], "tenant": [{"label": "t1", "value": "t1"}, {"label": "t2", "value": "t2"}], "blueprint": [{"label": "b1", "value": "b1"}]}, f"the lists give the names that already have costs, once each, without empty names or the all-tenants row ({got})")
check(all(d["spec"]["api"][0].get("exportJwt") is True and d["spec"]["api"][0]["endpointRef"]["namespace"] == NS and d["spec"]["api"][0].get("verb") == "GET" for d in opts.values()), "each list reads as the signed-in person, a GET to the showback endpoint from the showback namespace (the guard's rule)")
check(all(d["spec"]["api"][0]["path"] == "/v1/showback?granularity=monthly" for d in opts.values()), "PLANTED: none of the lists reads a tenant's data by a path of its own")
fe_ = next(w for w in admin if w["kind"] == "Form" and w["metadata"]["name"] == "budgets-edit")
bud = [{"name": "b1", "currency": "EUR", "scopeKind": "tag", "scope": "team=blue", "limit": "320.50", "thresholds": [50, 80], "description": "x"}, {"name": "b2", "currency": "EUR", "scopeKind": "org", "scope": "acme", "limit": "9000", "thresholds": [100], "description": ""}]
iv = L.resolve(fe_, {"items": bud, "rowName": "b2"})[0]["initialValues"]
check(iv == {"limit": 9000, "thresholds": "100", "description": ""} and L.resolve(fe_, {"items": bud, "rowName": "b1"})[0]["initialValues"] == {"limit": 320.5, "thresholds": "50,80", "description": "x"}, f"the change form starts as the budget of the row is now ({iv})")
check(set(fe_["spec"]["widgetData"]["schema"]["properties"]) == {"limit", "thresholds", "description"} and fe_["spec"]["widgetData"]["submitDisabledWhenPristine"] is True and fe_["spec"]["keyExtras"] == ["rowName"], "the change form offers only the limit, the thresholds and the note (the rest is fixed), and Save stays off until something differs")
pt = fe_["spec"]["widgetData"]["actions"]["rest"][0]
ptv = L.jq(pt["payloadToOverride"][1]["value"], {"json": {"limit": 120, "thresholds": "60,90", "description": ""}})
rv = lambda row: L.resolve(fe_, {"items": bud, "rowName": row})[0]
check(pt["payloadToOverride"][0] == {"name": "metadata", "value": "${ { resourceVersion: .read.budget.metadata.resourceVersion } }"} and [p["name"] for p in pt["payloadToOverride"]] == ["metadata", "spec"], "the change carries the version of the read it makes just before writing")
rf = rv("b2")["actions.rest[0].readFirst"]
check(rf["reads"] == [{"name": "budget", "path": "/call?resource=budgets&apiVersion=showback.krateo.io/v1alpha1&namespace=krateo-system&name=b2"}] and len(rf["mustHold"]) == 1, f"the save reads the budget of the row first ({rf['reads']})")
hold = lambda row, rd: L.jq(rv(row)["actions.rest[0].readFirst"]["mustHold"][0]["that"].strip()[2:-1].strip(), {"read": {"budget": rd}})
sp = {"scope": {"kind": "org", "name": "acme"}, "limit": "9000", "currency": "EUR", "thresholds": [100]}
check(hold("b2", {"metadata": {"resourceVersion": "5"}, "spec": sp}) is True, "the save goes on when the budget is as the panel was opened")
check(hold("b2", {"metadata": {"resourceVersion": "9"}, "spec": sp, "status": {"spent": "1.00"}}) is True, "a status written meanwhile (another version, another status) stops nobody")
check(hold("b2", {"metadata": {"resourceVersion": "5"}, "spec": {**sp, "limit": "9500"}}) is False and hold("b2", {"metadata": {"resourceVersion": "5"}, "spec": {**sp, "thresholds": [90]}}) is False and hold("b2", {"metadata": {"resourceVersion": "5"}, "spec": {**sp, "description": "n"}}) is False and hold("b2", {"metadata": {"resourceVersion": "5"}, "spec": {**sp, "currency": "USD"}}) is False and hold("b2", {"metadata": {"resourceVersion": "5"}, "spec": {**sp, "scope": {"kind": "org", "name": "other"}}}) is False, "PLANTED: a change of the limit, the thresholds, the note, the currency or the scope by someone else stops the save")
check(hold("b2", {"metadata": {}, "spec": sp}) is False and hold("b2", {"metadata": {"resourceVersion": ""}, "spec": sp}) is False, "PLANTED: a read without a version stops the save (it never saves unprotected)")
tagsp = {"scope": {"kind": "tag", "tagKey": "team", "tagValue": "blue"}, "limit": "320.50", "currency": "EUR", "thresholds": [50, 80], "description": "x"}
check(hold("b1", {"metadata": {"resourceVersion": "5"}, "spec": tagsp}) is True and hold("b1", {"metadata": {"resourceVersion": "5"}, "spec": {**tagsp, "scope": {"kind": "tag", "tagKey": "team", "tagValue": "red"}}}) is False, "a tag budget is compared by key and value")
# a note that looks like the expression's own syntax stays text: unchanged it holds, changed by someone else it stops the save
odd = 'a } "x" \\(1) ${name} \\ é'
ob = [{**bud[1], "name": "b3", "description": odd}]
ohold = lambda note: L.jq(L.resolve(fe_, {"items": ob, "rowName": "b3"})[0]["actions.rest[0].readFirst"]["mustHold"][0]["that"].strip()[2:-1].strip(), {"read": {"budget": {"metadata": {"resourceVersion": "5"}, "spec": {**sp, "description": note}}}})
check(ohold(odd) is True and ohold(odd + " ") is False and ohold("a } \"x\"") is False, "PLANTED: a note with braces, quotes, backslashes and ${ } is compared as text")
mh = rf["mustHold"][0]
check(mh["messageKey"] == "app.showback.budgets.edit.changed-meanwhile" and mh["message"] == pt["errorMessageCases"][0]["fallback"] == "This budget has changed since you opened this panel. Close it and open it again to see the current values.", "a stopped save and a 409 say the same sentence")
check("submitDisabled" not in rv("b2") and "payloadToOverride" not in json.dumps([t["forPath"] for t in fe_["spec"]["widgetDataTemplate"]]), "no Save lock from a missing version: the read decides")
cs = pt["errorMessageCases"]
check(cs[0] == {"status": "409", "key": "app.showback.budgets.edit.changed-meanwhile", "fallback": "This budget has changed since you opened this panel. Close it and open it again to see the current values."}, "a 409 is answered with its own sentence")
# every write of the page answers its expected refusals with its own sentence, as rendered
P = "app.showback.budgets."
created = [a for w in widgets for a in (w["spec"].get("widgetData", {}).get("actions", {}) or {}).get("rest", []) if a["id"] == "create-budget"]
got = {name: [(c["status"], c["key"], c["fallback"]) for c in a["errorMessageCases"]] for name, a in (("delete", dele), ("create", created[0]), ("change", pt))}
check(got == {
    "delete": [("404", P + "delete.gone", "This budget no longer exists: somebody has already deleted it."), ("400", P + "delete.not-allowed", "The platform’s policy doesn’t allow this deletion. The reason is under Details.")],
    "create": [("409", P + "form.name-taken", "A budget with this name already exists. Choose another name."), ("400", P + "not-accepted", "This budget wasn’t accepted. The reason is under Details."), ("422", P + "not-accepted", "This budget wasn’t accepted. The reason is under Details.")],
    "change": [("409", P + "edit.changed-meanwhile", "This budget has changed since you opened this panel. Close it and open it again to see the current values."), ("404", P + "edit.gone", "This budget no longer exists: somebody has deleted it. Close this panel."), ("400", P + "not-accepted", "This budget wasn’t accepted. The reason is under Details."), ("422", P + "not-accepted", "This budget wasn’t accepted. The reason is under Details.")],
}, f"refusals have their own sentences ({got})")
check(all("try again" not in f.lower() for v in got.values() for _, _, f in v), "none of them says to try again")
fh = rv("b2")["fieldHelp"]
check(fh == [{"name": "limit", "text": "The most you want to spend in a month, in EUR.", "textKey": "app.showback.budgets.form.help.limit-in", "textParams": {"currency": "EUR"}}] and "description" not in fe_["spec"]["widgetData"]["schema"]["properties"]["limit"], "the change form says the currency in the help line of the limit, once")
check(fe_["spec"]["widgetData"]["buttonConfig"]["primary"]["labelKey"] == "app.showback.budgets.edit.save" and form["spec"]["widgetData"]["buttonConfig"]["primary"]["labelKey"] == "app.showback.budgets.create.button", "the buttons read Save when changing and Create budget when creating")
check(ptv == {"limit": "120", "thresholds": [60, 90], "description": ""} and pt["headers"] == ["Content-Type: application/merge-patch+json"], f"the change is a merge patch of the spec ({ptv})")
prefs = {r["id"]: r for r in L.resolve(fe_, {"items": bud, "rowName": "b2"})[1]}
check(prefs["budget-to-patch"]["name"] == "b2" and prefs["budget-to-patch"]["namespace"] == "krateo-system" and prefs["budget-to-patch"]["verb"] == "PATCH", "the change goes to the budget of the row, in the platform namespace, as a PATCH")

# 5. every text has its key
TEXT = {"Button": ["label"], "PageHeader": ["title", "subtitle"], "Paragraph": ["text"], "Result": ["title", "subTitle"], "Table": [], "Form": [], "Flex": []}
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
