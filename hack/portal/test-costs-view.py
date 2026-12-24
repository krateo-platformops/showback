#!/usr/bin/env python3
"""The "Costs" tab of the admin Showback page: the selection (organization, tenant, service, period). Its export is the Table widget's own.

1. The widgets validate strictly against the frontend CRDs (at the chart's floor); a PLANTED CONTROL (one undeclared field) must fail.
2. The read: the window (the Month select, or the RangePicker's days, which win), every selection value @uri-encoded so a value can never add a
   parameter, "*" and empty mean "all", a bad range falls back to the month, and the API is always asked at daily grain.
3. The numbers: the table, the totals and the cost column are written from the same integers (ten-thousandths), so what an export of the table
   holds (its cost cells, the very ones the table shows) adds up to the total the page shows, to the last digit, per currency, per day and per month.
   The cost and quantity cells are numbers (decimal cells), never text, so the export's formula guard (text cells starting with = + - @) cannot
   alter a negative cost, and a text cell that starts like a formula is left to that guard (the table itself is not exportable=false).
4. More rows than the cap are not cut: no table, a notice; a failed read is the error notice, never an empty table.
5. The Role names every object the tab reads.

Requires: helm, jq, python3 with PyYAML and jsonschema (frontend-crds are pulled anonymously unless FRONTEND_CRDS_DIR is set).
"""
import copy, json, os, shutil, sys, tempfile
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import portal_lib as L

fails = []


def check(cond, msg):
    print(("PASS  " if cond else "FAIL  ") + msg)
    if not cond:
        fails.append(msg)


NS = "krateo-showback"
BASE = ["--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "compositionShowback.enabled=true", "--set", "portal.composition.enabled=true"]
tmp = tempfile.mkdtemp()
try:
    floor = L.floor()
    schemas = L.crd_schemas(tmp, floor)
    docs = L.render(tmp, *BASE)
finally:
    shutil.rmtree(tmp)


def costs(docs):
    return [d for d in docs if d["apiVersion"].startswith(L.GROUP) and d["metadata"]["namespace"] == NS and d["metadata"]["name"].startswith("sbc-")]


def by(docs, name):
    return next(d for d in docs if d["metadata"]["name"] == name)


# ---- 1. widgets
widgets = costs(docs)
check(len(widgets) == 10, f"widgets: the tab, filters, 4 selects, note, narrow notice and 2 tables ({len(widgets)})")
bad = [(d["metadata"]["name"], e) for d in widgets for e in L.validate(d, schemas)]
check(not bad, f"every widget validates against frontend-crds {floor} (the chart's floor): {bad[:3]}")
planted = copy.deepcopy(by(widgets, "sbc-rows")); planted["spec"]["widgetData"]["notAField"] = 1
check(L.validate(planted, schemas) != [], "PLANTED CONTROL: an undeclared field fails validation")
check(sum(1 for d in widgets if d["kind"] == "Select" and "defaultValue" in d["spec"]["widgetData"]) == 0,
      "no Select of the tab carries a defaultValue (a page holds at most one URL-bound preset: the month's)")
check(all(d["spec"]["widgetData"].get("exportable", True) is not False for d in widgets if d["kind"] == "Table" and d["metadata"]["name"] == "sbc-rows"),
      "the rows table keeps the Export control (exportable is not false)")
check(not any(d["kind"] == "Markdown" for d in widgets), "no hand-made file widget: the table's own export serves CSV, JSON and PDF")

# ---- 2. the read
ra = by(docs, "showback-costs-platform")
check(ra["kind"] == "RESTAction" and all(s.get("exportJwt") is True for s in ra["spec"]["api"]), "the RESTAction reads showback with the admin's own JWT (exportJwt on every stage)")
path_expr = ra["spec"]["api"][0]["path"]
path = lambda extras: L.run("jq", "-r", path_expr.strip()[2:-1], inp=json.dumps(extras)).stdout.strip()
p = path({"month": "2026-12"})
check(p == "/v1/showback?granularity=daily&from=2026-12-01&to=2027-01-01", f"month: the days of the month, daily grain ({p})")
check(path({"month": "2026-02"}).endswith("from=2026-02-01&to=2026-03-01"), "month: February")
check(path({"month": "2026-12", "grain": "monthly"}).startswith("/v1/showback?granularity=daily"), "per-month rows are made from daily rows: the API is still asked daily")
p = path({"month": "2026-12", "from": "2026-12-03T00:00:00+01:00", "to": "2026-12-05T23:59:59+01:00"})
check(p == "/v1/showback?granularity=daily&from=2026-12-03&to=2026-12-06", f"a range wins over the month: the picked days, end exclusive ({p})")
p = path({"month": "2026-12", "from": "2026-12-05T00:00:00Z", "to": "2026-12-05T23:59:59Z"})
check(p.endswith("from=2026-12-05&to=2026-12-06"), "one day picked twice is one day")
for bad_range in ({"from": "x", "to": "y"}, {"from": "2026-12-09T00:00:00Z", "to": "2026-12-01T23:59:59Z"}, {"from": "2026-12-09T00:00:00Z"}):
    check(path({"month": "2026-12", **bad_range}).endswith("from=2026-12-01&to=2027-01-01"), f"a bad range falls back to the month: {bad_range}")
p = path({"month": "2026-12", "org": "a b&tenant=other", "tenant": "t/1", "blueprint": "web app"})
check(p.endswith("&org=a%20b%26tenant%3Dother&tenant=t%2F1&blueprint=web%20app") and p.count("tenant=") == 1 and p.count("&org=") == 1,
      f"a value is encoded and can never add a parameter ({p})")
p = path({"month": "2026-12", "org": "*", "tenant": "*", "blueprint": "*"})
check("org=" not in p and "tenant=" not in p and "blueprint=" not in p, "\"*\" and empty mean all: no filter is sent")
check(ra["spec"]["api"][1]["path"] == "/v1/showback?granularity=monthly", "the option lists come from the all-time monthly overview")

# ---- 3, 4, 5. the numbers, the CSV, the notices
FILT = ra["spec"]["filter"]
filt = lambda data: json.loads(L.run("jq", "-c", FILT, inp=json.dumps(data)).stdout)


def row(day, org, tenant, bp, metric, cur, q, c):
    return {"period": day + "T00:00:00Z", "org": org, "tenant": tenant, "blueprint": bp, "metric": metric, "currency": cur, "quantity": q, "cost": c}


ITEMS = [row("2026-12-01", "acme", "t1", "web", "cpu", "USD", 1.5, 0.123456), row("2026-12-02", "acme", "t1", "web", "cpu", "USD", 2.25, 0.2),
         row("2026-12-02", "acme", "t2", "db", "mem", "USD", 10, 3.14159), row("2026-12-03", "globex", "t3", "web", "cpu", "EUR", 4, 0.00005),
         row("2026-12-04", "globex", "t3", "web", "cpu", "EUR", 4, 7.00005), row("2026-12-05", "globex", "t3", "web", "disk", "EUR", 1, -1.5)]
OVER = {"items": [{"org": "acme", "tenant": "t1", "blueprint": "web"}, {"org": "globex", "tenant": "t3", "blueprint": "db"}, {"org": "acme", "tenant": "*", "blueprint": "web"}]}


def ints(s):
    """A decimal text with four decimals as whole ten-thousandths (exact)."""
    neg = s.startswith("-")
    a, b = s.lstrip("-").split(".")
    assert len(b) == 4, s
    return (-1 if neg else 1) * (int(a) * 10000 + int(b))


def cells(table):
    return [{c["valueKey"]: c["stringValue"] for c in r} for r in table["dataSource"]]


tab = {n: by(widgets, n) for n in ("sbc-rows", "sbc-totals", "sbc-tab", "sbc-org", "sbc-tenant", "sbc-service")}
COLS = ("period", "organization", "tenant", "service", "metric", "quantity", "cost", "currency")
for grain in ("daily", "monthly"):
    out = filt({"month": "2026-12", "grain": grain, "costs": {"items": ITEMS}, "overview": OVER})
    rows_w, _ = L.resolve(tab["sbc-rows"], out)
    tot_w, _ = L.resolve(tab["sbc-totals"], out)
    check([c["valueKey"] for c in rows_w["columns"]] == list(COLS), f"{grain}: the columns of the table, in order")
    src = rows_w["dataSource"]
    check(len(src) == (6 if grain == "daily" else 4), f"{grain}: one table row per selected row ({len(src)})")
    check(all(c["type"] == "decimal" for r in src for c in r if c["valueKey"] in ("quantity", "cost")), f"{grain}: quantity and cost are decimal cells (numbers, never text)")
    sums = {}
    for r in src:
        m = {c["valueKey"]: c.get("decimalValue", c.get("stringValue")) for c in r}
        sums[m["currency"]] = sums.get(m["currency"], 0) + round(m["cost"] * 10000)
    page = {next(c["stringValue"] for c in t if c["valueKey"] == "currency"): ints(next(c["stringValue"] for c in t if c["valueKey"] == "cost")) for t in tot_w["dataSource"]}
    check(page == sums, f"{grain}: the cost cells add up, per currency, to the total the page shows ({sums})")
    if grain == "monthly":
        t1 = [{c["valueKey"]: c.get("decimalValue", c.get("stringValue")) for c in r} for r in src]
        usd = [m for m in t1 if m["currency"] == "USD" and m["tenant"] == "t1"][0]
        check(usd["period"] == "2026-12" and round(usd["cost"] * 10000) == 1235 + 2000 and round(usd["quantity"] * 10000) == 37500, "monthly: the days of a month are one row (added as whole ten-thousandths)")
neg = filt({"month": "2026-12", "costs": {"items": [row("2026-12-05", "o", "t", "web", "disk", "USD", 1, -1.5)]}, "overview": OVER})
cell = next(c for c in L.resolve(tab["sbc-rows"], neg)[0]["dataSource"][0] if c["valueKey"] == "cost")
check(cell["type"] == "decimal" and cell["decimalValue"] == -1.5, "a negative cost is a number cell")
odd = filt({"month": "2026-12", "costs": {"items": [row("2026-12-05", "=SUM(1)", "@t", "-web", "+m", "USD", 1, 1)]}, "overview": OVER})
text = [c["stringValue"] for c in L.resolve(tab["sbc-rows"], odd)[0]["dataSource"][0] if c["type"] == "string"]
check("=SUM(1)" in text and "@t" in text, "a text cell is passed on as it is (the export's own guard prefixes cells that start like a formula)")

# more rows than the cap are not cut
many = [row("2026-12-01", "o", "t%d" % i, "web", "cpu", "USD", 1, 1) for i in range(2001)]
out = filt({"month": "2026-12", "costs": {"items": many}, "overview": OVER})
ids = lambda o: [r["resourceRefId"] for r in L.resolve(tab["sbc-tab"], o)[0]["items"]]
check(out["tooMany"] is True and out["rows"] == [] and ids(out) == ["filters", "note", "narrow"],
      "2001 rows: no table, no file, the notice to narrow the selection (a cut list would not add up)")
out = filt({"month": "2026-12", "costs": {"items": many[:2000]}, "overview": OVER})
check(out["tooMany"] is False and len(out["rows"]) == 2000 and ids(out)[-1] == "rows", "2000 rows is the most shown and exported")
out = filt({"month": "2026-12", "costs": {"items": ITEMS}, "overview": OVER})
check(ids(out) == ["filters", "note", "totals", "rows"], "the tab: filters, note, totals, rows")
out = filt({"month": "2026-12", "costsError": "boom", "overview": OVER})
check(ids(out) == ["filters", "note", "errors"] and out["rows"] == [] and out["error"] == "boom", "a failed read is the error notice, never an empty table")
out = filt({"month": "2026-12", "costs": {"items": []}, "overview": OVER})
check(out["rows"] == [] and out["totals"] == [] and out["tooMany"] is False and out["error"] is None, "a selection with no rows is an empty table (no error)")
out = filt({"month": "2026-12", "costs": {"items": ITEMS}, "overview": OVER})
opts = lambda n: [o["value"] for o in L.resolve(tab[n], out)[0]["options"]]
check(opts("sbc-org") == ["acme", "globex"] and opts("sbc-tenant") == ["t1", "t3"] and opts("sbc-service") == ["db", "web"], "the three option lists are the organizations, tenants and services found (the \"*\" tenant is not offered)")

# ---- 6. the Role
role = next(d for d in docs if d["kind"] == "Role" and d["metadata"]["name"].endswith("-composition-page-reader") and d["metadata"]["namespace"] == NS)
named = {(g, r, n) for rule in role["rules"] for g in rule["apiGroups"] for r in rule["resources"] for n in rule.get("resourceNames", [])}
plural = lambda k: "flexes" if k == "Flex" else k.lower() + "s"
need = {(d["apiVersion"].split("/")[0], plural(d["kind"]), d["metadata"]["name"]) for d in widgets}
need.add(("templates.krateo.io", "restactions", "showback-costs-platform"))
check(need <= named, f"the Role names every object of the tab (missing: {sorted(need - named)})")
check(all(rule["verbs"] == ["get"] or rule["verbs"] == ["list"] for rule in role["rules"]) and not any(d["kind"] == "ClusterRole" and "costs" in d["metadata"]["name"] for d in docs),
      "read-only, namespaced, no ClusterRole for the tab")

print()
if fails:
    print(f"{len(fails)} failed")
    sys.exit(1)
print("all passed")
