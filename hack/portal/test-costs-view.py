#!/usr/bin/env python3
"""The "Costs" tab of the admin Showback page: the selection (organization, tenant, service, period). Its export is the Table widget's own.

1. The widgets validate strictly against the frontend CRDs (at the chart's floor); a PLANTED CONTROL (one undeclared field) must fail.
2. The read: the window (the Month select, or the RangePicker's days, which win), every selection value @uri-encoded so a value can never add a
   parameter, "*" and empty mean "all", a bad range falls back to the month, and the API is always asked at daily grain.
3. The numbers: the table, the totals and the cost column are written from the same integers (ten-thousandths), so what an export of the table
   holds (its cost cells, the very ones the table shows) adds up to the total the page shows, to the last digit, per currency, per day and per month.
   The cost and quantity cells are decimal cells whose decimalValue is a plain number written as text ("-1.5000"), as the widget definitions declare; every resolved
   table is validated against them. A text cell that starts like a formula is left to the export's guard (the table itself is not exportable=false).
4. More rows than the cap are not cut: no table, a notice; a failed read is the error notice, never an empty table.
5. The Role names every object the tab reads.

Requires: helm, jq, python3 with PyYAML and jsonschema (frontend-crds are pulled anonymously unless FRONTEND_CRDS_DIR is set).
"""
import copy, json, os, re, shutil, sys, tempfile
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
check(len(widgets) == 18, f"widgets: the tab, filters, 6 selects, 2 notes, 2 notices, 2 tables and the 4 coverage lines ({len(widgets)})")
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
p = path({"month": "2026-12", "dayFrom": "2026-12-03T00:00:00+01:00", "dayTo": "2026-12-05T23:59:59+01:00"})
check(p == "/v1/showback?granularity=daily&from=2026-12-03&to=2026-12-06", f"a range wins over the month: the picked days, end exclusive ({p})")
p = path({"month": "2026-12", "dayFrom": "2026-12-05T00:00:00Z", "dayTo": "2026-12-05T23:59:59Z"})
check(p.endswith("from=2026-12-05&to=2026-12-06"), "one day picked twice is one day")
for bad_range in ({"dayFrom": "x", "dayTo": "y"}, {"dayFrom": "2026-12-09T00:00:00Z", "dayTo": "2026-12-01T23:59:59Z"}, {"dayFrom": "2026-12-09T00:00:00Z"}):
    check(path({"month": "2026-12", **bad_range}).endswith("from=2026-12-01&to=2027-01-01"), f"a bad range falls back to the month: {bad_range}")
# the coverage stage (GET /v1/coverage): the same window as the cost read, as RFC 3339 midnights; a tenant picked is named and encoded
from urllib.parse import parse_qs as _pq, urlsplit as _us
cov = next(st for st in ra["spec"]["api"] if st["name"] == "coverage")
cpath = lambda extras: L.run("jq", "-r", cov["path"].strip()[2:-1], inp=json.dumps(extras)).stdout.strip()
check(cov["verb"] == "GET" and cov.get("continueOnError") is True and cov.get("errorKey") == "coverageError" and cov.get("exportJwt") is True, "the coverage stage is a GET that cannot fail the page, has its own error key and forwards the admin's JWT")
check(cpath({"month": "2026-12"}) == "/v1/coverage?from=2026-12-01T00:00:00Z&to=2027-01-01T00:00:00Z", f"coverage: the month window ({cpath({'month': '2026-12'})})")
check(cpath({"month": "2026-12", "dayFrom": "2026-12-03T00:00:00+01:00", "dayTo": "2026-12-05T23:59:59+01:00"}) == "/v1/coverage?from=2026-12-03T00:00:00Z&to=2026-12-06T00:00:00Z", "coverage: the picked days, end exclusive, the same as the cost read")
check(cpath({"month": "2026-12", "tenant": "acme"}).endswith("&tenant=acme") and cpath({"month": "2026-12", "tenant": "*"}) == cpath({"month": "2026-12"}), "coverage: a tenant picked is named, the cleared Select reads every tenant")
hq = _pq(_us(cpath({"month": "2026-12", "tenant": "a&tenant=b c"})).query)
check(hq["tenant"] == ["a&tenant=b c"] and set(hq) == {"from", "to", "tenant"}, "coverage: a hostile tenant stays one encoded value")
check(cpath({"month": "2026-12", "from": "2026-12-03T00:00:00Z", "to": "2026-12-05T23:59:59Z"}) == cpath({"month": "2026-12"}), "coverage: the Utilization tab's from/to left in the address change nothing")
# the two admin tabs never read what the other wrote: the Utilization tab leaves range=custom and from/to in SECONDS in the address, the Costs tab
# leaves dayFrom/dayTo; each ignores the other's
left = {"month": "2026-12", "range": "custom", "from": "1764547200", "to": "1765843199"}
check(path(left) == path({"month": "2026-12"}), "Costs tab: the Utilization tab's own dates left in the address (from/to in seconds, range=custom) change nothing")
left_rfc = {"month": "2026-12", "from": "2026-12-03T00:00:00+01:00", "to": "2026-12-05T23:59:59+01:00"}
check(path(left_rfc) == path({"month": "2026-12"}), "Costs tab: a from/to in RFC 3339 left by the old picker names are not read (only dayFrom/dayTo are)")
picker = next(d for d in docs if d["metadata"]["name"] == "sba-dates")["spec"]["widgetData"]
check(picker.get("queryParamFrom") == "dayFrom" and picker.get("queryParamTo") == "dayTo", "the Costs tab's date picker writes dayFrom and dayTo")
util_picker = next(d for d in docs if d["metadata"]["name"] == "sba-util-dates")["spec"]["widgetData"]
check("queryParamFrom" not in util_picker and "queryParamTo" not in util_picker, "the Utilization tab's picker names nothing: no name in common with the Costs tab")
# PLANTED CONTROL: the old state (the Costs tab reading from/to) must be caught by the same check
old_expr = path_expr.replace(".dayFrom", ".from").replace(".dayTo", ".to")
old_path = L.run("jq", "-r", old_expr.strip()[2:-1], inp=json.dumps({"month": "2026-12", "dayFrom": "2026-12-03T00:00:00Z", "dayTo": "2026-12-05T23:59:59Z", "from": "2026-12-03T00:00:00Z", "to": "2026-12-05T23:59:59Z"})).stdout.strip()
check(old_path != path({"month": "2026-12"}) and path({"month": "2026-12", "from": "2026-12-03T00:00:00Z", "to": "2026-12-05T23:59:59Z"}) == path({"month": "2026-12"}) and L.run("jq", "-r", old_expr.strip()[2:-1], inp=json.dumps(left_rfc)).stdout.strip() != path({"month": "2026-12"}),
      "PLANTED CONTROL: a Costs tab that reads from/to (the old state) reads the other tab's values, and the check above would go red")
p = path({"month": "2026-12", "org": "a b&tenant=other", "tenant": "t/1", "blueprint": "web app"})
check(p.endswith("&org=a%20b%26tenant%3Dother&tenant=t%2F1&blueprint=web%20app") and p.count("tenant=") == 1 and p.count("&org=") == 1,
      f"a value is encoded and can never add a parameter ({p})")
p = path({"month": "2026-12", "org": "*", "tenant": "*", "blueprint": "*"})
check("org=" not in p and "tenant=" not in p and "blueprint=" not in p, "\"*\" and empty mean all: no filter is sent")
check(next(st for st in ra["spec"]["api"] if st["name"] == "overview")["path"] == "/v1/showback?granularity=monthly", "the option lists come from the all-time monthly overview")

# ---- 3, 4, 5. the numbers, the CSV, the notices
FILT = ra["spec"]["filter"]
filt = lambda data: json.loads(L.run("jq", "-c", FILT, inp=json.dumps(data)).stdout)


def row(day, org, tenant, bp, metric, cur, q, c):
    return {"period": day + "T00:00:00Z", "org": org, "tenant": tenant, "blueprint": bp, "metric": metric, "currency": cur, "quantity": q * 12, "cost": c, "usage": q, "usageUnit": "core-hours", "usageState": "ok"}


ITEMS = [row("2026-12-01", "acme", "t1", "web", "cpu", "USD", 1.5, 0.123456), row("2026-12-02", "acme", "t1", "web", "cpu", "USD", 2.25, 0.2),
         row("2026-12-02", "acme", "t2", "db", "mem", "USD", 10, 3.14159), row("2026-12-03", "globex", "t3", "web", "cpu", "EUR", 4, 0.00005),
         row("2026-12-04", "globex", "t3", "web", "cpu", "EUR", 4, 7.00005), row("2026-12-05", "globex", "t3", "web", "disk", "EUR", 1, -1.5)]
OVER = {"items": [{"org": "acme", "tenant": "t1", "blueprint": "web"}, {"org": "globex", "tenant": "t3", "blueprint": "db"}, {"org": "acme", "tenant": "*", "blueprint": "web"}]}


val = lambda c: float(c["decimalValue"]) if "decimalValue" in c else c.get("stringValue")


def ints(s):
    """A decimal text with four decimals as whole ten-thousandths (exact)."""
    neg = s.startswith("-")
    a, b = s.lstrip("-").split(".")
    assert len(b) == 4, s
    return (-1 if neg else 1) * (int(a) * 10000 + int(b))


def cells(table):
    return [{c["valueKey"]: c["stringValue"] for c in r} for r in table["dataSource"]]


tab = {n: by(widgets, n) for n in ("sbc-rows", "sbc-totals", "sbc-tab", "sbc-org", "sbc-tenant", "sbc-service", "sbc-tagkey", "sbc-tagonly")}
COLS = ("period", "cost", "currency", "organization", "tenant", "service", "metric", "tag", "quantity", "unit")   # the cost and its currency come right after the period: on a phone it is in view
for grain in ("daily", "monthly"):
    out = filt({"month": "2026-12", "grain": grain, "costs": {"items": ITEMS}, "overview": OVER})
    rows_w, _ = L.resolve(tab["sbc-rows"], out)
    tot_w, _ = L.resolve(tab["sbc-totals"], out)
    check([c["valueKey"] for c in rows_w["columns"]] == [k for k in COLS if k != "tag"] and all(len(r) == len(COLS) - 1 for r in rows_w["dataSource"]), f"{grain}: the columns of the table, in order, without the Tag column when nothing is grouped (a cell for each column)")
    check(not any("stackBelow" in c for c in rows_w["columns"]) and [c["valueKey"] for c in rows_w["columns"]][:3] == ["period", "cost", "currency"] and [[c["valueKey"] for c in r] for r in rows_w["dataSource"]] == [[c["valueKey"] for c in rows_w["columns"]]] * len(rows_w["dataSource"]), f"{grain}: the cost and its currency are the 2nd and 3rd column, no column moves away, and every row writes its cells in the column order (so the export has the same order)")
    src = rows_w["dataSource"]
    check(len(src) == (6 if grain == "daily" else 4), f"{grain}: one table row per selected row ({len(src)})")
    check(all(c["type"] == "decimal" and isinstance(c["decimalValue"], str) and re.fullmatch(r"-?[0-9]+\.[0-9]{4}", c["decimalValue"]) for r in src for c in r if c["valueKey"] in ("quantity", "cost")), f"{grain}: quantity and cost are decimal cells holding a plain number as text (\"-1.5000\": the type the definitions declare)")
    sums = {}
    for r in src:
        m = {c["valueKey"]: val(c) for c in r}
        sums[m["currency"]] = sums.get(m["currency"], 0) + round(m["cost"] * 10000)
    page = {next(c["stringValue"] for c in t if c["valueKey"] == "currency"): ints(next(c["decimalValue"] for c in t if c["valueKey"] == "cost")) for t in tot_w["dataSource"]}
    check(page == sums, f"{grain}: the cost cells add up, per currency, to the total the page shows ({sums})")
    if grain == "monthly":
        t1 = [{c["valueKey"]: val(c) for c in r} for r in src]
        usd = [m for m in t1 if m["currency"] == "USD" and m["tenant"] == "t1"][0]
        check(usd["period"] == "2026-12" and round(usd["cost"] * 10000) == 1235 + 2000 and round(usd["quantity"] * 10000) == 37500, "monthly: the days of a month are one row (added as whole ten-thousandths)")
totc = L.resolve(tab["sbc-totals"], filt({"month": "2026-12", "grain": "daily", "costs": {"items": ITEMS}, "overview": OVER}))[0]["dataSource"]
check(all(next(c for c in t if c["valueKey"] == "cost")["type"] == "decimal" for t in totc), "the totals are decimal cells, formatted by the portal like the table next to them (one format on one page)")
neg = filt({"month": "2026-12", "costs": {"items": [row("2026-12-05", "o", "t", "web", "disk", "USD", 1, -1.5)]}, "overview": OVER})
cell = next(c for c in L.resolve(tab["sbc-rows"], neg)[0]["dataSource"][0] if c["valueKey"] == "cost")
check(cell["type"] == "decimal" and cell["decimalValue"] == "-1.5000", "a negative cost is a plain number text in a decimal cell")
odd = filt({"month": "2026-12", "costs": {"items": [row("2026-12-05", "=SUM(1)", "@t", "-web", "+m", "USD", 1, 1)]}, "overview": OVER})
text = [c["stringValue"] for c in L.resolve(tab["sbc-rows"], odd)[0]["dataSource"][0] if c["type"] == "string"]
check("=SUM(1)" in text and "@t" in text, "a text cell is passed on as it is (the export's own guard prefixes cells that start like a formula)")

# the quantity column: the usage the API states, with its unit in the column after it; a row without one says why and keeps its cost
def qcell(items, **extra):
    o = filt({"month": "2026-12", "costs": {"items": items}, "overview": OVER, **extra})
    r = L.resolve(tab["sbc-rows"], o)[0]["dataSource"]
    return [{c["valueKey"]: c for c in x} for x in r]


U = lambda day, usage, unit, state, metric="compute.cpu", c=1: {**row(day, "o", "t", "web", metric, "USD", 1, c), "usage": usage, "usageUnit": unit, "usageState": state}
r = qcell([U("2026-12-05", 2, "core-hours", "ok"), U("2026-12-05", 8, "GiB-hours", "ok", "compute.memory"), U("2026-12-05", 3, "widget-hours", "ok", "x")])
check([(x["quantity"]["decimalValue"], x["unit"]["stringValue"]) for x in r] == [("2.0000", "core-hours"), ("8.0000", "GiB-hours"), ("3.0000", "widget-hours")] and "24" not in json.dumps(r), "quantity: the usage and its unit, not the stored sum")
check(r[0]["unit"]["stringValueKey"] == "app.showback.usage.unit-core-hours" and "stringValueKey" not in r[2]["unit"], "unit: a known unit carries its text key, another one is written as it is")
for state, grain, text, key in (("unit-not-set", "daily", "unit not set", "unit-not-set"), ("mixed-units", "daily", "different units", "different-units"), ("not-available", "daily", "not available for this day", "not-available-day"), ("not-available", "monthly", "not complete for this month", "not-available-month")):
    r = qcell([U("2026-12-05", None, "", state, c=7)], grain=grain)[0]
    check(r["quantity"]["stringValue"] == text and r["quantity"]["stringValueKey"] == "app.showback.usage." + key and r["unit"]["stringValue"] == "" and r["cost"]["decimalValue"] == "7.0000", f"{state}, {grain}: the quantity says \"{text}\", the cost stays")
part = [U("2026-12-05", 2, "core-hours", "ok", c=3), U("2026-12-06", None, "", "not-available", c=4)]
r = qcell(part, grain="monthly")
check(len(r) == 1 and "decimalValue" not in r[0]["quantity"] and r[0]["cost"]["decimalValue"] == "7.0000", "a month with a day without hours: no partial sum, the cost of every day")
r = qcell([U("2026-12-05", None, "", "not-available", c=3), U("2026-12-06", None, "", "not-available", c=4)], grain="monthly")
check(len(r) == 1 and r[0]["quantity"]["stringValue"] == "not complete for this month" and r[0]["cost"]["decimalValue"] == "7.0000", "a month with no day that has hours: the same text, the cost stays")
r = qcell(part, grain="daily")
check(r[0]["quantity"]["decimalValue"] == "2.0000" and r[1]["quantity"]["stringValue"] == "not available for this day", "the same days one by one: the day that has hours shows them")
r = qcell([U("2026-12-05", 2, "core-hours", "ok"), U("2026-12-06", 2, "GiB-hours", "ok")], grain="monthly")
check(r[0]["quantity"]["stringValue"] == "different units", "two units in one row are not added")
r = qcell([U("2026-12-05", 0, "core-hours", "ok")])
check(r[0]["quantity"]["decimalValue"] == "0.0000", "zero hours is a figure, not a missing one")
broken = qcell([{**x, "usageState": "ok", "usage": x["usage"] or 0, "usageUnit": "core-hours"} for x in part], grain="monthly")
check("decimalValue" in broken[0]["quantity"], "PLANTED FAULT: a day without hours passed as 0 gives a partial sum (the check above can fail)")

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

# ---- 5b. tags: group by one or several tags, only some tags
from urllib.parse import parse_qs, urlsplit
q = lambda extras: parse_qs(urlsplit(path(extras)).query, keep_blank_values=True)
check(q({"month": "2026-12"}).keys() == {"granularity", "from", "to"}, "no tag chosen: no tag parameter is sent")
g = q({"month": "2026-12", "tagKey": "env,team", "tag": "env:prod,team:a"})
check(g["tagKey"] == ["env", "team"] and g["tag"] == ["env:prod", "team:a"], f"the comma-joined parameter of the Select becomes repeated parameters ({g})")
# a value can never add or change a parameter: comma (escaped by the widget as backslash-comma), ampersand, colon, percent, a backslash
nasty = q({"month": "2026-12", "org": "acme", "tenant": "t1", "tag": "env:a\\,b&org=other&tenant=x,team:50%:z=1,k:back\\\\slash"})
check(nasty["tag"] == ["env:a,b&org=other&tenant=x", "k:back\\slash", "team:50%:z=1"] and nasty["org"] == ["acme"] and nasty["tenant"] == ["t1"] and set(nasty) == {"granularity", "from", "to", "org", "tenant", "tag"},
      f"a comma, ampersand, colon, percent sign or backslash inside a value stays inside the value: org and tenant cannot be added or changed ({nasty})")
check(q({"month": "2026-12", "tagKey": "env,,env,team,"})["tagKey"] == ["env", "team"], "empty parts and repeated keys are dropped")
check("tag" not in q({"month": "2026-12", "tag": "novalue,:x,env:"}), "a choice without a key or without a value is not sent")
for extras in ({"tagKey": "a,b,c,d,e,f"}, {"tag": "a:1,b:1,c:1,d:1,e:1,f:1"}):
    check(set(q({"month": "2026-12", **extras})) == {"granularity", "from", "to"}, f"more than 5 tags: no tag parameter is sent ({list(extras)[0]})")
check(len(q({"month": "2026-12", "tagKey": "a,b,c,d,e"})["tagKey"]) == 5, "5 tags are the most and are sent")
# snowplow takes only the text written in a path as part of the address; anything computed (a join, a reduce, a format other than @uri) is escaped as
# ONE value, so a joined "&tagKey=team" lands inside the value of the parameter before it. jq alone does not show that: the rule is checked on the text.
looped = lambda p: bool(re.search(r"\bjoin\(|\breduce\b|\badd\b|\bmap\(|@(?!uri\b)[a-z]", p[p.index('"/v1/'):] if '"/v1/' in p else ""))
addresses = [(d["metadata"]["name"], s["name"], s["path"]) for d in docs if d["kind"] == "RESTAction" for s in d["spec"]["api"]]
check(len(addresses) > 8 and not [a[:2] for a in addresses if looped(a[2])], f"no address is put together in a loop: every parameter is written out ({len(addresses)} addresses, {[a[:2] for a in addresses if looped(a[2])]})")
written = '(if ($tk | length) > 0 then "&tagKey=" + ($tk[0] | @uri) else "" end)'
check(written in path_expr and looped(path_expr.replace(written, '([ $tk[] | "&tagKey=" + (. | @uri) ] | join(""))')), "PLANTED CONTROL: a tag parameter joined in a loop is found")
check(len(q({"month": "2026-12", "tag": "a:1,b:1,c:1,d:1,e:1"})["tag"]) == 5, "5 choices of \"Only this tag\" are all sent")
tp = urlsplit(L.run("jq", "-r", ra["spec"]["api"][1]["path"].strip()[2:-1], inp=json.dumps({"month": "2026-12", "org": "a&b", "tagKey": "env"})).stdout.strip())
check(tp.path == "/v1/tags" and parse_qs(tp.query) == {"from": ["2026-12-01"], "to": ["2027-01-01"], "org": ["a&b"]}, "the tag choices are read from /v1/tags for the same window and selection (and no tag parameter)")
check(all(s.get("exportJwt") is True for s in ra["spec"]["api"]) and [s["name"] for s in ra["spec"]["api"]] == ["costs", "tags", "coverage", "overview"], "the tag read is the admin's own JWT too")
for n in ("sbc-tagkey", "sbc-tagonly"):
    w = tab[n]["spec"]["widgetData"]
    check(w.get("mode") == "multiple" and "defaultValue" not in w and w["queryParam"] == {"sbc-tagkey": "tagKey", "sbc-tagonly": "tag"}[n], f"{n}: several values, URL-bound, no default")

# the same spend written by hand as records, then split by a tag: the cells of the grouped table must add up to the page total of the plain table
BASE_ROWS = [row("2026-12-01", "acme", "t1", "web", "cpu", "USD", 4, 3), row("2026-12-02", "acme", "t2", "db", "mem", "USD", 8, 6.5), row("2026-12-03", "globex", "t3", "web", "cpu", "EUR", 2, 1.25)]


def total(out):
    tot, _ = L.resolve(tab["sbc-totals"], out)
    return {next(c["stringValue"] for c in t if c["valueKey"] == "currency"): ints(next(c["decimalValue"] for c in t if c["valueKey"] == "cost")) for t in tot["dataSource"]}


def rows_of(out):
    return [{c["valueKey"]: val(c) for c in r} for r in L.resolve(tab["sbc-rows"], out)[0]["dataSource"]]


def cells_sum(out):
    s = {}
    for r in rows_of(out):
        s[r["currency"]] = s.get(r["currency"], 0) + round(r["cost"] * 10000)
    return s


plain = filt({"month": "2026-12", "costs": {"items": BASE_ROWS}, "overview": OVER})
PAGE = total(plain)
# one key: the values and the remainder (the API's own shape: tagKey, tagValue, untagged)


def keyed(r, key, value, share_q, share_c, untagged=False):
    return {**r, "quantity": r["quantity"] * share_q, "usage": r["usage"] * share_q, "cost": r["cost"] * share_c, "tagKey": key, "tagValue": value, **({"untagged": True} if untagged else {})}


ONE = []
for r in BASE_ROWS:
    ONE += [keyed(r, "env", "prod", 0.5, 0.5), keyed(r, "env", "dev", 0.25, 0.25), keyed(r, "env", "", 0.25, 0.25, True)]
one = filt({"month": "2026-12", "tagKey": "env", "costs": {"items": ONE}, "overview": OVER})
check(total(one) == PAGE and cells_sum(one) == PAGE, f"one tag: the cells of the grouped table add up to the page total of the plain table ({PAGE})")
check(sorted({r["tag"] for r in rows_of(one)}) == ["Untagged", "dev", "prod"], "one tag: the Tag column holds the values and \"Untagged\" for the remainder row")
check(len(rows_of(one)) == 9, "one tag: one table row per tag value, remainder included")
no_rem = filt({"month": "2026-12", "tagKey": "env", "costs": {"items": [r for r in ONE if not r.get("untagged")]}, "overview": OVER})
check(total(no_rem) != PAGE and cells_sum(no_rem) != PAGE, "PLANTED FAULT: the remainder row left out no longer adds up to the plain total (the check can fail)")
# two keys: the API's several-tag shape (tags map, "" when a row has none)
TWO = []
for r in BASE_ROWS:
    for ev, tv, sq in (("prod", "a", 0.25), ("prod", "", 0.25), ("", "a", 0.25), ("", "", 0.25)):
        TWO.append({**r, "quantity": r["quantity"] * sq, "usage": r["usage"] * sq, "cost": r["cost"] * sq, "tags": {"env": ev, "team": tv}, "untaggedKeys": [k for k, v in (("env", ev), ("team", tv)) if v == ""]})
two = filt({"month": "2026-12", "tagKey": "env,team", "costs": {"items": TWO}, "overview": OVER})
check(total(two) == PAGE and cells_sum(two) == PAGE, "two tags: the cells of the grouped table add up to the page total of the plain table")
check(sorted({r["tag"] for r in rows_of(two)}) == sorted(["env=–, team=–", "env=–, team=a", "env=prod, team=–", "env=prod, team=a"]), "two tags: key=value for each, a dash for a key the row has no value for (no English word in a cell that cannot be translated per key)")
no_both = filt({"month": "2026-12", "tagKey": "env,team", "costs": {"items": [r for r in TWO if r["untaggedKeys"] != ["env", "team"]]}, "overview": OVER})
check(total(no_both) != PAGE, "PLANTED FAULT: the row with no value for either tag left out no longer adds up (the check can fail)")
# the same rows without grouping are not changed by the grouping code: one row per key as before, and an empty Tag cell
check(all("tag" not in r for r in rows_of(plain)), "no grouping: there is no Tag column and no Tag cell")
# only some tags (no tagKey): the API gives rows with no tag fields
filt_only = filt({"month": "2026-12", "tag": "env:prod", "costs": {"items": BASE_ROWS}, "overview": OVER})
check(total(filt_only) == PAGE and all("tag" not in r for r in rows_of(filt_only)), "only this tag: the rows the API answers are shown, without a Tag column")
# the export is the table's own: the Tag column is a column of the table, and every row has the cell
cols = [c["valueKey"] for c in L.resolve(tab["sbc-rows"], one)[0]["columns"]]
check(cols == list(COLS) and all(len(r) == len(COLS) for r in L.resolve(tab["sbc-rows"], one)[0]["dataSource"]) and "tag" in cols and all("tag" in r for r in rows_of(one)), "export: the Tag column is a column of the table, with a cell in every row (so the file has it)")
# the cell of an untagged row: translated (key), muted; a real value that reads "Untagged" is another row with a plain cell; the key is absent, never null or empty, where it does not apply
RV = ONE[:3] + [keyed(BASE_ROWS[0], "env", "Untagged", 0.1, 0.1)]
rv = filt({"month": "2026-12", "tagKey": "env", "costs": {"items": RV}, "overview": OVER})
rw = L.resolve(tab["sbc-rows"], rv)[0]
resolved = lambda name, wd: {**tab[name], "spec": {**{k: v for k, v in tab[name]["spec"].items() if k != "widgetDataTemplate"}, "widgetData": wd}}
tcells = [next(c for c in r if c["valueKey"] == "tag") for r in rw["dataSource"]]
marked = [c for c in tcells if "stringValueKey" in c]
check(len(tcells) == 4 and len(marked) == 1 and marked[0]["stringValueKey"] == "app.showback.costs.untagged" and marked[0]["stringValue"] == "Untagged" and marked[0]["color"] == "gray", "an untagged row: the Tag cell carries the key, the English fallback and the muted colour")
plain_cells = [c for c in tcells if "stringValueKey" not in c]
check(len(plain_cells) == 3 and sorted(c["stringValue"] for c in plain_cells) == ["Untagged", "dev", "prod"] and all("color" not in c for c in plain_cells), "a real value that reads \"Untagged\" is its own row with a plain, unmuted cell, and the other values carry no key")
check(L.validate(resolved("sbc-rows", rw), schemas) == [], f"the table with those cells validates against the frontend CRDs {L.validate(resolved('sbc-rows', rw), schemas)[:3]}")
bad_cell = copy.deepcopy(rw)
next(c for r in bad_cell["dataSource"] for c in r if "stringValueKey" in c)["stringValueKey"] = None
check(L.validate(resolved("sbc-rows", bad_cell), schemas) != [], "PLANTED CONTROL: a null stringValueKey is invalid (so the key is left out, not nulled)")
check(not any(c.get("stringValueKey") in (None, "") for c in tcells if "stringValueKey" in c), "no cell carries an empty key")
# every resolved row, totals and rows, of every case above is validated against the published definitions; a number cell is the planted failing case
for label, out_ in (("plain", plain), ("one tag", one), ("two tags", two), ("only this tag", filt_only), ("untagged and a real Untagged", rv), ("negative cost", neg), ("text that looks like a formula", odd)):
    for name in ("sbc-rows", "sbc-totals"):
        errs = L.validate(resolved(name, L.resolve(tab[name], out_)[0]), schemas)
        check(errs == [], f"{label}: the resolved {name} validates against frontend-crds {floor} {errs[:2]}")
numcell = copy.deepcopy(L.resolve(tab["sbc-rows"], plain)[0])
next(c for r in numcell["dataSource"] for c in r if c["valueKey"] == "cost")["decimalValue"] = 1.5
check(L.validate(resolved("sbc-rows", numcell), schemas) != [], "PLANTED CONTROL: a decimal cell whose decimalValue is a JSON number is refused")
check(all(c["type"] == "string" for c in L.resolve(tab["sbc-rows"], odd)[0]["dataSource"][0] if c["valueKey"] in ("organization", "tenant", "service", "metric")), "text that starts like a formula stays a text cell (the export's guard prefixes it)")
for name, keys in (("sbc-rows", ("quantity", "cost")), ("sbc-totals", ("cost",))):
    cols_ = {c["valueKey"]: c for c in tab[name]["spec"]["widgetData"]["columns"]}
    check(all(cols_[k].get("numberFormat") == "grouped" for k in keys) and not any(c.get("numberFormat") for k, c in cols_.items() if k not in keys), f"{name}: thousands marks on the number columns only ({', '.join(keys)})")
# row limit with a grouping: more rows than the cap are not cut
many_tags = [keyed(row("2026-12-01", "o", "t%d" % i, "web", "cpu", "USD", 1, 1), "env", "v", 1, 1) for i in range(2001)]
mt = filt({"month": "2026-12", "tagKey": "env", "costs": {"items": many_tags}, "overview": OVER})
check(mt["tooMany"] is True and mt["rows"] == [] and ids(mt) == ["filters", "note", "narrow"], "grouped, 2001 rows: no table, the notice to narrow the selection")
# the table cap counts the rows after grouping
ok_tags = filt({"month": "2026-12", "tagKey": "env", "costs": {"items": many_tags[:2000]}, "overview": OVER})
check(ok_tags["tooMany"] is False and len(ok_tags["rows"]) == 2000 and ids(ok_tags) == ["filters", "note", "totals", "rows", "tagnote"], "grouped, 2000 rows: shown, with the note on what Untagged means")
lim = filt({"month": "2026-12", "tagKey": "a,b,c,d,e,f", "costs": {"items": BASE_ROWS}, "overview": OVER})
check(lim["tagLimit"] is True and lim["rows"] == [] and ids(lim) == ["filters", "note", "taglimit"], "6 tags: no table, the notice that at most 5 are allowed")
check(ids(one) == ["filters", "note", "totals", "rows", "tagnote"] and ids(plain) == ["filters", "note", "totals", "rows"], "the note on Untagged is shown with a grouping only")
errt = filt({"month": "2026-12", "tagKey": "env", "tagsError": "boom", "costs": {"items": ONE}, "overview": OVER})
check(errt["error"] == "boom" and ids(errt) == ["filters", "note", "errors"], "a failed tag read is the error notice")
# the choices
cat = {"items": [{"key": "env", "values": [{"value": "prod", "cost": 1}, {"value": "dev", "cost": 1}]}, {"key": "team", "values": [{"value": "a,b", "cost": 1}]}]}
oc = filt({"month": "2026-12", "tags": cat, "costs": {"items": BASE_ROWS}, "overview": OVER})
optv = lambda n: [o["value"] for o in L.resolve(tab[n], oc)[0]["options"]]
check(optv("sbc-tagkey") == ["env", "team"] and optv("sbc-tagonly") == ["env:dev", "env:prod", "team:a,b"], f"the choices: the keys, and key:value pairs, from the catalogue ({optv('sbc-tagonly')})")
# ---- the coverage line (Costs tab): one line under the filters, only when something is missing; a failed read is never "0 missing"
cvg = lambda extra: filt({"month": "2026-12", "costs": {"items": BASE_ROWS}, "overview": OVER, **extra})
c0 = cvg({"coverage": {"missingSeconds": 0, "inconsistent": False, "tenants": []}})
check(c0["coverage"] == {"missingSeconds": 0, "useNotMeasuredSeconds": 0, "unknownBefore": ""} and c0["coverageError"] is None and ids(c0) == ["filters", "note", "totals", "rows"], "coverage: nothing missing, nothing said")
c1 = cvg({"coverage": {"missingSeconds": 600, "inconsistent": False, "unknownBefore": "2026-12-03T00:00:00Z", "tenants": []}})
check(ids(c1) == ["filters", "note", "coverage", "coverage-unknown", "totals", "rows"], f"coverage: 10 minutes missing and an unknown start: both lines, between the filters and the table ({ids(c1)})")
w1, w2 = L.resolve(by(widgets, "sbc-coverage"), c1)[0], L.resolve(by(widgets, "sbc-coverage-unknown"), c1)[0]
check(w1["textKey"] == "app.showback.costs.not-measured" and w1["textParams"] == {"n": 10} and "10 minutes" in w1["text"] and w1["type"] == "warning", f"coverage: the line says 10 minutes, key and parameter ({w1['text']})")
check(w2["textKey"] == "app.showback.costs.not-measured-unknown" and w2["textParams"] == {"date": 1796256000000} and w2["text"].startswith("Before 2026-12-03") and w2["type"] == "secondary", f"coverage: the quieter line carries the date ({w2['text']})")
# the English fallback of each coverage line is the text of the file, word for word (the plural and the date written out the way the widget does)
cv = lambda k: json.load(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "costs-texts.json")))[k]["en"]
fb1 = cv("app.showback.costs.not-measured").replace("{n, plural, one {# minute} other {# minutes}}", "10 minutes")
check(w1["text"] == fb1 and w2["text"] == cv("app.showback.costs.not-measured-unknown").replace("{date, date, ::yyyyMMMd}", "2026-12-03"), f"coverage: the widget's English fallback is the file's text ({w1['text']} / {w2['text']})")
check(L.resolve(by(widgets, "sbc-coverage"), cvg({"coverage": {"missingSeconds": 60}}))[0]["text"] == cv("app.showback.costs.not-measured").replace("{n, plural, one {# minute} other {# minutes}}", "1 minute"), "coverage: one minute is written in the singular")
check(L.resolve(by(widgets, "sbc-coverage"), cvg({"coverage": {"missingSeconds": 9000}}))[0]["text"] == cv("app.showback.costs.not-measured-long").replace("{h}", "2").replace("{m}", "30"), "coverage: the long fallback is the file's text")
check(by(widgets, "sbc-coverage-failed")["spec"]["widgetData"]["text"] == cv("app.showback.costs.not-measured-failed"), "coverage: the failure fallback is the file's text")
check("wasn’t" in cv("app.showback.costs.not-measured") and "isn’t" in cv("app.showback.costs.not-measured-unknown") and "couldn’t" in cv("app.showback.costs.not-measured-failed") and "by that amount" not in cv("app.showback.costs.not-measured") + cv("app.showback.costs.not-measured-long"), "coverage: short forms with the typographic apostrophe; no 'by that amount'")
for secs, key, par in ((7200, "app.showback.costs.not-measured", {"n": 120}), (7260, "app.showback.costs.not-measured-long", {"h": 2, "m": 1}), (9000, "app.showback.costs.not-measured-long", {"h": 2, "m": 30}), (90, "app.showback.costs.not-measured", {"n": 2})):
    wd = L.resolve(by(widgets, "sbc-coverage"), cvg({"coverage": {"missingSeconds": secs}}))[0]
    check(wd["textKey"] == key and wd["textParams"] == par, f"coverage: {secs} seconds read as {par} with {key}")
check(ids(cvg({"coverage": {"missingSeconds": 0, "unknownBefore": "2026-12-03T00:00:00Z"}})) == ["filters", "note", "coverage-unknown", "totals", "rows"], "coverage: only the unknown start: only the quiet line")
cf = cvg({"coverageError": {"status": 500, "message": "secret internal text"}, "coverage": {"missingSeconds": 0}})
check(cf["coverageError"] == "failed" and "secret" not in json.dumps(cf) and ids(cf) == ["filters", "note", "coverage-failed", "totals", "rows"] and cf["error"] is None and len(cf["rows"]) == 3, "coverage: a failed read says so, never '0 minutes', never the error's text, and the cost page stays")
check(cvg({"coverage": {"missingSeconds": 0, "inconsistent": True}})["coverageError"] == "failed" and cvg({"coverage": {"missingSeconds": 0, "tenants": [{"inconsistent": True}]}})["coverageError"] == "failed", "coverage: figures that say they are inconsistent are a failed read, not 0 missing")
cw = {"month": "2026-12", "dayFrom": "2026-10-01", "dayTo": "2026-12-31", "coverageError": {"status": 400}}
check(filt({**cw, "costs": {"items": BASE_ROWS}, "overview": OVER})["coverageError"] is None and "coverage-failed" not in ids(filt({**cw, "costs": {"items": BASE_ROWS}, "overview": OVER})), "coverage: more than 31 days across tenants is refused by the API by design: no line and no failure notice")
check(filt({**cw, "tenant": "t1", "costs": {"items": BASE_ROWS}, "overview": OVER})["coverageError"] == "failed", "coverage: the same range with a tenant picked is a real failure")
check(filt({"month": "2026-12", "dayFrom": "2026-12-01", "dayTo": "2026-12-31", "coverageError": {"status": 400}, "costs": {"items": BASE_ROWS}, "overview": OVER})["coverageError"] == "failed", "coverage: exactly 31 days is within the API's limit, so a failure there is shown")
check(ids(cvg({"error": None, "tagsError": "boom", "coverage": {"missingSeconds": 600}})) == ["filters", "note", "errors"], "coverage: a failed cost read shows the usual notice and no coverage line")
# the two conditions, all four combinations and the failed read: two lines at most, and the two sentences never stand in for each other
use = lambda n: cv("app.showback.costs.use-not-measured").replace("{n, plural, one {# minute} other {# minutes}}", f"{n} minutes")
lines = lambda c: [i for i in ids(c) if i.startswith("coverage")]
text = lambda name, c: L.resolve(by(widgets, name), c)[0]["text"]
for miss, res, want in ((0, 0, []), (600, 0, ["coverage"]), (0, 1200, ["coverage-use"]), (600, 1200, ["coverage", "coverage-use"])):
    for before in ("", "2026-12-03"):
        c = cvg({"coverage": {"missingSeconds": miss, "useNotMeasuredSeconds": res, "unknownBefore": before}})
        exp = want + (["coverage-unknown"] if before and len(want) < 2 else [])
        check(lines(c) == exp and len(lines(c)) <= 2, f"coverage: gap {miss} s, reserved {res} s, unknown start '{before}': {lines(c)}")
    c = cvg({"coverage": {"missingSeconds": miss, "useNotMeasuredSeconds": res}})
    if miss:
        check("can be too low" in text("sbc-coverage", c) and "reserve" not in text("sbc-coverage", c), "coverage: the gap line says can be too low and nothing about reserved")
    if res:
        u = L.resolve(by(widgets, "sbc-coverage-use"), c)[0]
        check(u["text"] == use(20) and u["textKey"] == "app.showback.costs.use-not-measured" and u["textParams"] == {"n": 20} and "too low" not in u["text"], f"coverage: the reserved line ({u['text']})")
u = L.resolve(by(widgets, "sbc-coverage-use"), cvg({"coverage": {"useNotMeasuredSeconds": 9000}}))[0]
check(u["textKey"] == "app.showback.costs.use-not-measured-long" and u["textParams"] == {"h": 2, "m": 30} and u["text"] == cv("app.showback.costs.use-not-measured-long").replace("{h}", "2").replace("{m}", "30"), f"coverage: the long reserved line ({u['text']})")
check(text("sbc-coverage-use", cvg({"coverage": {"useNotMeasuredSeconds": 60}})) == cv("app.showback.costs.use-not-measured").replace("{n, plural, one {# minute} other {# minutes}}", "1 minute"), "coverage: the reserved line in the singular")
cfu = cvg({"coverageError": {"status": 500}, "coverage": {"missingSeconds": 600, "useNotMeasuredSeconds": 1200}})
check(lines(cfu) == ["coverage-failed"], f"coverage: a failed read shows its line alone ({lines(cfu)})")
# ---- the texts: every key has its English text in the widget and both languages in the texts file for the frontend
texts = json.load(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "costs-texts.json")))
used = {}


def walk(o):
    if isinstance(o, dict):
        for k, v in o.items():
            if k.endswith("Key") and isinstance(v, str) and k[:-3] in o and isinstance(o[k[:-3]], str):
                used.setdefault(v, set()).add(o[k[:-3]])
            elif k.endswith("Key") and isinstance(v, str) and k not in ("valueKey",) and k != "errorKey":
                used.setdefault(v, set()).add(None)
            walk(v)
    elif isinstance(o, list):
        for i in o:
            walk(i)


for d in widgets:
    walk(d["spec"]["widgetData"])
REUSED = {"app.showback.common.unit", "app.showback.filter.tenant", "app.showback.usage.all-tenants", "app.showback.common.tenant"}
check(None not in set().union(*used.values()), "every text key sits next to its English text in the widget")
check(set(used) - REUSED <= set(texts) and set(texts) <= set(used) | REUSED | {"app.showback.costs.tab", "app.showback.costs.untagged", "app.showback.costs.not-measured-long", "app.showback.costs.use-not-measured-long"}, f"the texts file holds exactly the keys the tab uses (extra {sorted(set(texts) - set(used) - {"app.showback.costs.tab", "app.showback.costs.untagged", "app.showback.costs.not-measured-long", "app.showback.costs.use-not-measured-long"})}, missing {sorted(set(used) - REUSED - set(texts))})")
# the texts of the quantity, its unit and the average price (usage-texts.json): written by the cells' expressions, so each key is looked for there, next to its English text
utexts = json.load(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "usage-texts.json")))
helpers = open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "../../helm/showback/templates/_helpers.tpl")).read() + open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "../../helm/showback/templates/portal/_composition-widgets.tpl")).read()
for k, v in utexts.items():
    pairs = (f'stringValue: "{v["en"]}", stringValueKey: "{k}"', f'"{v["en"]}": "{k}"', f'title: {v["en"]}\n        titleKey: {k}')
    check(any(x in helpers for x in pairs) or ".price-per" in k and re.search(r'(?:stringValueKey|"' + re.escape(v["en"].split(" per ")[-1].rstrip("s")) + r's?"): "' + re.escape(k) + '"', helpers) is not None, f"{k}: written next to its English text {v['en']!r}")
check(set(re.findall(r"app[.]showback[.]usage[.](?:unit-|different|not-available|average|price-)[a-z-]+", helpers)) == set(utexts), "usage-texts.json holds exactly the keys the cells use")
texts_all = {**texts, **utexts}
check(all(set(texts_all[k]) == {"en", "it", "where", "params"} and texts_all[k]["where"] for k in texts_all), "every key has en, it, where and params")
check(not any(ch in texts_all[k][l] for k in texts_all for l in ("en", "it") for ch in ("'", '"')), "typographic apostrophes and quotes only (no straight ' or \")")
check(texts["app.showback.costs.untagged"]["it"] == "Senza tag" and texts["app.showback.costs.tag-limit.description"]["params"] == [{"name": "max", "type": "number"}] and "{max}" in texts["app.showback.costs.tag-limit.description"]["en"] and "{max}" in texts["app.showback.costs.tag-limit.description"]["it"], "Senza tag; the limit is a parameter, not built into the text")
lw = by(widgets, "sbc-taglimit")["spec"]["widgetData"]
check(lw["descriptionParams"] == {"max": 5} and "5 tags" in lw["description"] and "5" not in texts["app.showback.costs.tag-limit.description"]["en"], "the notice passes the limit as a parameter")
check(all(texts[k]["en"].replace("{max}", "5") in used[k] for k in texts if k in used and not k.startswith(("app.showback.costs.not-measured", "app.showback.costs.use-not-measured"))), "the English text of the file is the widget's own text, word for word (the coverage lines write theirs in the widget's template: checked below)")
check(all(texts[k].get("it", "").strip() and texts[k]["it"] != texts[k]["en"] or k.endswith("col.tag") for k in texts), "every key has an Italian text (the column title Tag is the same word)")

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
