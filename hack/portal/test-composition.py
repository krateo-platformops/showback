#!/usr/bin/env python3
"""The composition-level portal pages: the tenant Costs page (list and composition detail), the admin Showback page and its Add charge form.

1. Off by default: portal.enabled alone renders none of them; every gate refuses (portal, tenantView, compositionShowback needed).
2. Every rendered widget (admin, and the tenant set the GeneratingPolicy carries) validates strictly against the frontend CRDs at the
   chart's floor; a PLANTED CONTROL (one undeclared field) must fail.
3. The tenant RESTActions read showback for ONE tenant: every path has the tenant first and once, a request extra cannot add a tenant
   parameter, and the guard policy's allow-list is, string for string, the paths the generating policy writes.
4. The RESTAction filters and the widgets, resolved over recorded-shape input (jq, as snowplow does), in each state: the lines add up to
   the total, the child platform composition and the Charges line are there, an unpriced item is a "No price set" tag (never a zero), a
   stale feed is a warning chip with its failure class, an ended resource is marked; the resolved widgets validate too.
5. The admin page: tabs, tables over the three kinds of resources and the tenants, and the Add charge form that creates a Charge.
6. RBAC: namespaced Roles with named widgets and RESTActions only, never a ClusterRole for a page.

Requires: helm, jq, python3 with PyYAML and jsonschema.  env FRONTEND_CRDS_DIR: an unpacked frontend-crds chart of the floor version.
"""
import copy, json, os, re, shutil, sys, tempfile
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import portal_lib as L

fails = []


def check(cond, msg):
    print(("PASS  " if cond else "FAIL  ") + msg)
    if not cond:
        fails.append(msg)


tmp = tempfile.mkdtemp()
BASE = ["--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "compositionShowback.enabled=true"]
try:
    ver = L.floor()
    schemas = L.crd_schemas(tmp, ver)
    check(len(schemas) > 20, f"loaded {len(schemas)} widget CRD schemas from frontend-crds {ver} (the chart's floor)")
    off = L.render(tmp, *BASE)
    on = L.render(tmp, *BASE, "--set", "portal.composition.enabled=true")
    every = L.render(tmp, *BASE, "--set", "portal.composition.enabled=true", "--set", "compositionShowback.charges.policies.enabled=true",
                     "--set", "compositionShowback.budgets.enabled=true", "--set", "compositionShowback.alert.enabled=false")
    gates = {}
    for name, args in {
        "no portal": ["--set", "tenantView.enabled=true", "--set", "compositionShowback.enabled=true", "--set", "portal.composition.enabled=true"],
        "no tenantView": ["--set", "portal.enabled=true", "--set", "compositionShowback.enabled=true", "--set", "portal.composition.enabled=true"],
        "no compositionShowback": ["--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "portal.composition.enabled=true"],
    }.items():
        r = L.run("helm", "template", "t", os.path.join(tmp, "chart"), "-n", "krateo-system", "--set", "clickhouse.address=clickhouse.example.test:9000", *L.KYVERNO, *args, check=False)
        gates[name] = r.returncode != 0
finally:
    shutil.rmtree(tmp)

NS = "krateo-showback"
names = lambda docs: {(d["kind"], d["metadata"]["name"]) for d in docs}
check(not [d for d in off if d["metadata"]["name"].startswith(("costs-", "sba-")) or d["metadata"]["name"] in ("page-costs", "page-showback-admin", "showback-tenant-costs", "showback-tenant-composition", "showback-composition-platform", "showback-tenant-costs", "showback-tenant-utilization", "showback-utilization-platform")],
      "portal.enabled alone renders none of the composition pages")
check(all(gates.values()), f"portal.composition.enabled is refused without portal, tenantView or compositionShowback ({gates})")

# 2. widgets
admin = [d for d in on if d["apiVersion"].startswith(L.GROUP) and d["metadata"]["namespace"] == NS and (d["metadata"]["name"].startswith(("sba-", "sbc-")) or d["metadata"]["name"] == "page-showback-admin")]
check(len(admin) == 44, f"admin page: 44 widgets (the error notice included, the utilization tab and its date picker, the Costs tab with its own date picker, 18 of its own: 4 are the coverage lines) ({len(admin)})")
def carried(name):
    """The JSON document a generating policy carries, with its placeholders substituted as the policy does."""
    pol = next(d for d in on if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == name)
    check(not any(v["name"] == "objects" for v in pol["spec"]["variables"]) and "json.unmarshal" not in json.dumps(pol["spec"]), f"{name}: no JSON string is parsed in CEL: the objects are a generate template")
    return pol, L.page_objects(on, name, "acme", "acme") if name in L.ACCESS_POLICY else L.template_objects(pol, "acme", "acme")


pol, gen_ra = carried("showback-tenant-costs")
pol_page, gen_page = carried("showback-tenant-costs-page")
gen = gen_ra + gen_page
gen_page_blocked = L.page_objects(on, "showback-tenant-costs-page", "acme", "acme", blocked=True)
check(gen_page_blocked == L.emptied(gen_page) and gen_page_blocked != gen_page, "access=none: the tenant Costs page is the same, its Role has no rules and there is no RoleBinding (and without the label there is: planted control)")
# Every policy of the chart that gives a tenant access follows the label, by emptying its Role and leaving out the RoleBinding: none may be added that leaves the Role out or ignores the label.
givers = [d for d in every if d["kind"] == "GeneratingPolicy" and '"kind": dyn("Role")' in json.dumps(d["spec"]).replace('\\"', '"')]
check(sorted(d["metadata"]["name"] for d in givers) == ["showback-tenant-budgets-access", "showback-tenant-charges", "showback-tenant-costs-access", "showback-tenant-page-access"],
      f"the policies that make a Role for a tenant: {sorted(d['metadata']['name'] for d in givers)}")
for g in givers:
    free, none = (L.policy_objects(g, "acme", "acme", blocked=b) for b in (False, True))
    check(none == L.emptied(free) and sum(1 for d in free if d["kind"] == "Role" and d["rules"]) == 1 == sum(1 for d in none if d["kind"] == "Role"),
          f"{g['metadata']['name']}: with access=none only the Role, without rules, and no RoleBinding")
    lost = L.policy_objects(g, "acme", "", former=True)
    check(lost == [d for d in none if d["kind"] == "Role"] and len(lost) == 1, f"{g['metadata']['name']}: where the tenant label is gone, the same Role without rules and nothing else")
    check(L.access_reads_now(g), f"{g['metadata']['name']}: tenant, user and block are read from the namespace when the Role is written")
check(not [d for d in gen_ra if d["kind"] in ("Role", "RoleBinding")] and len(pol["spec"]["generate"]) == 1, "the RESTAction policy generates no Role and no RoleBinding, so it needs no access label")
tw = [d for d in gen if d["apiVersion"].startswith(L.GROUP)]
ras = {d["metadata"]["name"]: d for d in gen if d["kind"] == "RESTAction"}
check(len(tw) == 46 and sorted(ras) == ["showback-tenant-composition", "showback-tenant-costs", "showback-tenant-utilization"] and len(gen_ra) == 3, f"tenant page: 46 widgets (4 are the coverage lines, 11 the tag section), 3 RESTActions ({len(tw)}, {sorted(ras)})")
check(all(d["apiVersion"].startswith(L.GROUP) or d["kind"] in ("Role", "RoleBinding") for d in gen_page) and all(d["kind"] == "RESTAction" for d in gen_ra), "one policy carries the RESTActions, the other the widgets and the tenant's Role and RoleBinding")
for d in admin + tw:
    errs = L.validate(d, schemas)
    check(not errs, f"{d['kind']}/{d['metadata']['name']} ({d['metadata']['namespace']}) validates against its CRD" + (f": {errs[:2]}" if errs else ""))
control = copy.deepcopy(next(d for d in tw if d["kind"] == "Table"))
control["spec"]["widgetData"]["notDeclaredByTheCRD"] = True
check(bool(L.validate(control, schemas)), "PLANTED CONTROL: a Table with an undeclared widgetData field FAILS validation")
control = copy.deepcopy(next(d for d in admin if d["kind"] == "Form"))
control["spec"]["widgetData"]["notDeclaredByTheCRD"] = True
check(bool(L.validate(control, schemas)), "PLANTED CONTROL: a Form with an undeclared widgetData field FAILS validation")

# nav
for group, root, path, label in ((admin, "page-showback-admin", "/showback-admin", "Showback"), (tw, "page-costs", "/costs", "Costs")):
    roots = [d for d in group if d["metadata"]["name"] == root]
    a = roots[0]["metadata"]["annotations"] if roots else {}
    check(len(roots) == 1 and roots[0]["kind"] == "Flex" and a.get("krateo.io/nav-path") == path and a.get("krateo.io/nav-label") == label, f"{root}: the page root Flex carries nav-path {path} and label {label}")
    check(not [d for d in group if d is not roots[0] and any(k.startswith("krateo.io/nav-") for k in d["metadata"].get("annotations", {}))], f"{root}: no other widget carries a nav annotation")

# nav translation keys: EVERY emitter of a nav-label (the static pages and every object a policy generates) carries nav-label-key and nav-group-key
def nav_without_keys(docs):
    return [d["metadata"]["name"] for d in docs if "krateo.io/nav-label" in d["metadata"].get("annotations", {})
            and not (d["metadata"]["annotations"].get("krateo.io/nav-label-key") and d["metadata"]["annotations"].get("krateo.io/nav-group-key"))]
emitters = [d for d in on if d["kind"] == "Flex"]
for gp in (d for d in on if d["kind"] == "GeneratingPolicy" and "template" in d["spec"]["generate"][0]):
    emitters += L.template_objects(gp, "acme", "acme")
labelled = [d for d in emitters if "krateo.io/nav-label" in d["metadata"].get("annotations", {})]
check(len({d["metadata"]["name"] for d in labelled}) == 3 and len(labelled) >= 4, f"nav emitters found: {sorted({d['metadata']['name'] for d in labelled})}")
check(not nav_without_keys(emitters), f"every emitter of nav-label also carries nav-label-key and nav-group-key ({nav_without_keys(emitters)})")
check(all(d["metadata"]["annotations"]["krateo.io/nav-group-key"] == "app.portal.nav-group.administration" for d in labelled), "the group key is the portal's administration group")
keys = {d["metadata"]["name"]: d["metadata"]["annotations"]["krateo.io/nav-label-key"] for d in labelled}
check(keys == {"page-showback": "app.showback.nav.cost-showback", "page-showback-admin": "app.showback.nav.showback", "page-costs": "app.showback.nav.costs"}, f"label keys per page ({keys})")
planted = copy.deepcopy(labelled[0]); del planted["metadata"]["annotations"]["krateo.io/nav-label-key"]
check(nav_without_keys([planted]) == [planted["metadata"]["name"]], "PLANTED CONTROL: a page with nav-label and no nav-label-key is flagged")

# 3. paths and the guard
guard = next(d for d in on if d["kind"] == "ValidatingPolicy" and d["metadata"]["name"] == "showback-endpoint-guard")
gv = {v["name"]: v["expression"] for v in guard["spec"]["variables"]}
cel_paths = lambda e: [re.sub(r"__TENANT__", "acme", p) for p in re.findall(r"'((?:[^'\\]|\\.)*)'", e.split(".map(")[0])]
for ra_name, var in (("showback-tenant-costs", "costsPaths"), ("showback-tenant-composition", "compositionPaths"), ("showback-tenant-utilization", "utilizationPaths")):
    admitted = sorted(cel_paths(gv[var]))
    written = sorted({s["path"].strip() for s in ras[ra_name]["spec"]["api"]})
    check(admitted == written and len(written) >= 3, f"guard: {ra_name} may use exactly the paths the generating policy writes ({len(written)} paths)")
vals = " ".join(v["expression"] for v in guard["spec"]["validations"])
check('object.metadata.name == "showback-tenant-costs"' in vals and 'object.metadata.name == "showback-tenant-composition"' in vals and 'object.metadata.name == "showback-tenant-utilization"' in vals and "in variables.costsPaths" in vals and "in variables.compositionPaths" in vals and "in variables.utilizationPaths" in vals, "guard: the three names are admitted only against their own path list")
check('object.metadata.name == "showback-tenant"' in vals and "== variables.path" in vals, "guard: showback-tenant keeps its own rule")
check(all(s.get("verb") == "GET" and s["endpointRef"] == {"name": "showback-endpoint", "namespace": NS} for r in ras.values() for s in r["spec"]["api"]), "every tenant stage is a GET through the showback endpoint")

costs_api = {s["name"]: s["path"] for s in ras["showback-tenant-costs"]["spec"]["api"]}
comp_api = {s["name"]: s["path"] for s in ras["showback-tenant-composition"]["spec"]["api"]}
for label, p, extras in (
    ("rows", costs_api["showback"], {"month": "2026-12", "tenant": "sandbox-test"}),
    ("rows", costs_api["showback"], {"month": "../../x", "tenant": "a&tenant=b", "tagKey": "x"}),
    ("byComposition", costs_api["byComposition"], {"month": "2026-03", "tenant": "globex"}),
    ("items", comp_api["items"], {"composition": "c1&tenant=globex", "tenant": "globex", "month": "2026-12"}),
    ("resources", comp_api["resources"], {"composition": "x&tenant=globex", "tenant": "globex"}),
):
    q = L.jq(p, extras) if p.startswith("${") else p
    check(q.count("tenant=") == 1 and "?tenant=acme&" in q + "&" and "globex" not in q.replace("%26tenant%3Dglobex", "") and "sandbox-test" not in q, f"{label}: the tenant is acme, first and once, whatever the extras say ({q})")
q = L.jq(costs_api["showback"], {"month": "2026-12"})
check(q == "/v1/showback?tenant=acme&granularity=monthly&from=2026-12-01&to=2027-01-01", f"December crosses the year end ({q})")
q = L.jq(costs_api["byComposition"], {"month": "2026-03"})
check(q.endswith("&tagKey=composition_id") and "from=2026-03-01&to=2026-04-01" in q, f"by composition: {q}")
check(L.jq(comp_api["items"], {"month": "bad", "composition": "a b"}).startswith("/v1/composition-items?tenant=acme&composition_id=a%20b&from="), "a composition id is encoded and a malformed month is this month")
q = L.jq(costs_api["coverage"], {"month": "2026-12", "tenant": "globex"})
check(q == "/v1/coverage?tenant=acme&from=2026-12-01T00:00:00Z&to=2027-01-01T00:00:00Z", f"coverage: the month as RFC 3339 midnights, the tenant acme first and once ({q})")
q = L.jq(costs_api["coverage"], {"month": "bad&tenant=globex", "from": "2026-01-01T00:00:00Z", "to": "2026-12-31T00:00:00Z", "tenant": "globex"})
check(q.count("tenant=") == 1 and q.startswith("/v1/coverage?tenant=acme&from=") and "globex" not in q and q.count("&") == 2, f"coverage: a malformed month is this month, from/to in the address and another tenant are not read ({q})")
cov_stage = next(s_ for s_ in ras["showback-tenant-costs"]["spec"]["api"] if s_["name"] == "coverage")
check(cov_stage["verb"] == "GET" and cov_stage.get("continueOnError") is True and cov_stage["errorKey"] == "coverageError" and "exportJwt" not in cov_stage and cov_stage["endpointRef"] == {"name": "showback-endpoint", "namespace": NS}, "the coverage stage is a tenant-pinned GET through the showback endpoint that cannot fail the page and forwards no JWT")
check(costs_api["feeds"] == "/v1/feeds?tenant=acme" and costs_api["compositions"] == "/v1/resources?tenant=acme&type=composition" and comp_api["resources"].startswith("${"), "feeds and compositions are fixed tenant-pinned paths")
# the platform's own RESTAction may leave the tenant out, only in the showback namespace
pra = next(d for d in on if d["kind"] == "RESTAction" and d["metadata"]["name"] == "showback-composition-platform")
check(pra["metadata"]["namespace"] == NS and all(s["verb"] == "GET" for s in pra["spec"]["api"]), "the platform RESTAction is a read-only GET set in the showback namespace")
check(all(s.get("exportJwt") is True and s["endpointRef"]["name"] == "showback-endpoint" for s in pra["spec"]["api"] if "endpointRef" in s) and len([s for s in pra["spec"]["api"] if s.get("exportJwt")]) == 3, "the platform RESTAction forwards the requester's JWT on its three showback stages (its reads name no tenant)")
check(all(s["endpointRef"]["name"] == "showback-endpoint" and "exportJwt" not in s for r in ras.values() for s in r["spec"]["api"]), "PLANTED CONTROL: no tenant stage forwards a JWT (the guard's fifth rule would refuse it)")
k8s = [s for s in pra["spec"]["api"] if "endpointRef" not in s]
check(sorted(s["path"].split("?")[0] for s in k8s) == ["/api/v1/namespaces", "/apis/showback.krateo.io/v1alpha1/charges", "/apis/showback.krateo.io/v1alpha1/meterdefinitions", "/apis/showback.krateo.io/v1alpha1/pricelists"], "the resource tabs read the Kubernetes API as the signed-in person (no endpointRef)")

# 6. RBAC
roles = [d for d in on if d["kind"] == "Role" and (d["metadata"]["name"].endswith("composition-page-reader"))] + [d for d in gen if d["kind"] == "Role"]
check(len(roles) == 2 and all(r.get("resourceNames") or r["verbs"] == ["list"] for role in roles for r in role["rules"]), "both Roles grant named widgets and RESTActions (plus list on flexes for the sidebar)")
check(not any("*" in r["resources"] or "secrets" in r["resources"] or "charges" in r["resources"] for role in roles for r in role["rules"]), "no wildcard, no secrets, no write on charges in either page Role")
check(not [d for d in on if d["kind"] in ("ClusterRole", "ClusterRoleBinding") and "page-reader" in d["metadata"]["name"]], "no ClusterRole for a page")
trb = next(d for d in gen if d["kind"] == "RoleBinding")
check(trb["subjects"] == [{"apiGroup": "rbac.authorization.k8s.io", "kind": "User", "name": "acme"}], "the tenant Role binds its own user only")
check(next(r for r in next(d for d in gen if d["kind"] == "Role")["rules"] if "restactions" in r["resources"])["resourceNames"] == ["showback-tenant-costs", "showback-tenant-composition", "showback-tenant-utilization"], "the tenant Role reads only its three RESTActions")
arb = next(d for d in on if d["kind"] == "RoleBinding" and d["metadata"]["name"].endswith("composition-page-reader"))
check(arb["metadata"]["namespace"] == NS and [s["name"] for s in arb["subjects"]] == ["admins"], "the admin Role is bound in the showback namespace to group admins")
check(not [v for p_ in (pol, pol_page) for v in p_["spec"]["variables"] if v["name"] in ("allowance", "plan")] and "llm.krateo.io/plan" not in json.dumps(on) and "__ALLOWANCE__" not in json.dumps(on), "no policy keeps an allowance table or reads a plan annotation: the credit is read from GET /v1/credit")
credit_stage = next(s_ for s_ in ras["showback-tenant-costs"]["spec"]["api"] if s_["name"] == "credit")
check(credit_stage["path"] == "/v1/credit?tenant=acme" and credit_stage["verb"] == "GET" and credit_stage.get("continueOnError") is True and credit_stage["endpointRef"] == {"name": "showback-endpoint", "namespace": NS}, f"the credit stage is a tenant-pinned GET through the showback endpoint that cannot fail the page ({credit_stage['path']})")
check("/v1/coverage?tenant=__TENANT__&from=" in gv["costsPaths"] and "/v1/coverage" not in gv["compositionPaths"], "guard: /v1/coverage is admitted for showback-tenant-costs only, against its pinned path")
check("'/v1/credit?tenant=__TENANT__'" in gv["costsPaths"] and "/v1/credit" not in gv["compositionPaths"], "guard: /v1/credit is admitted for showback-tenant-costs only, against its pinned path")
cred_roles = [d for d in on if d["kind"] == "Role" and d["metadata"]["name"].endswith("credit-state-reader")]
check(len(cred_roles) == 1 and cred_roles[0]["rules"] == [{"apiGroups": [""], "resources": ["configmaps"], "resourceNames": ["llm-credit-state"], "verbs": ["get", "list", "watch"]}], "showback's ServiceAccount reads the one credit ConfigMap by name and nothing else")

# 4. the tenant filters and widgets
def jqf(f, data):
    return json.loads(L.run("jq", "-c", f, inp=json.dumps(data)).stdout)


def r(bp, metric, q, cost, cur="USD", **k):
    return {"tenant": "acme", "blueprint": bp, "metric": metric, "quantity": q if metric in ("charge", "llm_cost_usd") else q * 12, "cost": cost, "currency": cur, "usage": q, "usageUnit": "core-hours", "usageState": "ok", **k}


tag = lambda bp, metric, q, cost, cid: r(bp, metric, q, cost, tagKey="composition_id", tagValue=cid)
LEDGER = [
    {"resource_id": "c1", "type": "composition", "blueprint": "web-app", "attributes": {"name": "shop"}, "ended_at": None},
    {"resource_id": "c0", "type": "composition", "blueprint": "selfservice-krateo", "attributes": {"name": "child"}, "ended_at": None},
    {"resource_id": "c2", "type": "composition", "blueprint": "db", "attributes": {"name": "idle"}, "ended_at": None},
    {"resource_id": "c3", "type": "composition", "blueprint": "db", "attributes": {"name": "gone"}, "ended_at": "2026-12-02T00:00:00Z"},
]
THIS = __import__("time").strftime("%Y-%m", __import__("time").gmtime())
STAGES = {"month": THIS,
          "showback": {"items": [r("web-app", "compute.cpu", 100, 10), r("selfservice-krateo", "compute.cpu", 50, 5), r("_gateway", "llm_cost_usd", 2.5, 2.5), r("_tenant", "charge", 1, 3), r("web-app", "charge", 1, 2), r("db", "compute.cpu", 9, 1), r("x", "m", 1, 0, "")]},
          "byComposition": {"items": [tag("web-app", "compute.cpu", 100, 10, "c1"), tag("web-app", "charge", 1, 2, "c1"), tag("selfservice-krateo", "compute.cpu", 50, 5, "c0"), tag("db", "compute.cpu", 9, 1, "c3")]},
          "compositions": {"items": LEDGER},
          "feeds": {"items": [{"feed": "compute", "stale": False, "class": ""}, {"feed": "external", "stale": False, "class": ""}]},
          "credit": {"plan": "p1", "state": "active", "allowanceUsd": 5, "spentUsd": 2.5, "windowStart": "2026-12-01T00:00:00Z", "windowEnd": None, "checkedAt": "2026-12-14T10:00:00Z"}}
cf = ras["showback-tenant-costs"]["spec"]["filter"]
out = jqf(cf, STAGES)
lines = out["lines"]
by = {l["name"]: l for l in lines}
check(out["total"] == 23.5 and out["aiUsed"] == 2.5 and out["allowanceUsd"] == 5 and out["creditUsed"] == 2.5 and out["creditState"] == "active" and out["creditPlan"] == "p1" and out["status"] == "fresh", f"total {out['total']}, AI used {out['aiUsed']}; credit {out['creditUsed']} of {out['allowanceUsd']} ({out['creditState']}), {out['status']}")
check(round(sum(l["cost"] for l in lines), 6) == out["total"], f"the lines add up to the total ({[(l['name'], l['cost']) for l in lines]})")
check(by["shop"]["cost"] == 12 and by["child"]["kind"] == "platform" and by["child"]["cost"] == 5 and by["idle"]["cost"] == 0 and by["gone"]["state"] == "ended" and by["gone"]["cost"] == 1, "compositions: cost per composition, the child platform one marked, an active idle one listed, an ended one that cost something kept")
check(by["Charges"]["cost"] == 3 and by["Charges"]["kind"] == "charges" and by["AI usage"]["cost"] == 2.5, "the Charges line is the tenant-wide charges (the composition-bound one is in its composition), and AI usage is its own line")
check([l["name"] for l in lines][:2] == ["shop", "child"], "compositions come by cost, highest first")
rest = jqf(cf, {**STAGES, "showback": {"items": STAGES["showback"]["items"] + [r("_unattributed", "compute.cpu", 7, 4)]}})
check([l for l in rest["lines"] if l["kind"] == "other"][0]["cost"] == 4 and round(sum(l["cost"] for l in rest["lines"]), 6) == rest["total"], "what is attributed to no composition is its own line, so the lines still add up")
stale = jqf(cf, {**STAGES, "feeds": {"items": [{"feed": "compute", "stale": False}, {"feed": "external", "stale": True, "class": "unauthorized"}]}})
check(stale["status"] == "stale" and stale["staleClass"] == "unauthorized" and stale["staleFeeds"] == ["external"], "a stale feed is reported with its failure class")
nofeed = jqf(cf, {**STAGES, "feeds": {"items": []}, "feedsError": "404"})
check(nofeed["status"] == "unknown" and nofeed["error"] == "404", "no feed state is 'unknown', never 'fresh'")
nodata = jqf(cf, {"month": THIS, "showback": {"items": []}, "byComposition": {"items": []}, "compositions": {"items": []}, "feeds": {"items": []}})
check(nodata["lines"] == [] and nodata["total"] == 0, "no data: no lines")
check(jqf(cf, {**STAGES, "month": "zzz"})["month"] == THIS and jqf(cf, {**STAGES, "composition": "c1"})["composition"] == "c1", "a malformed month is this month; the selected composition is echoed")


def resolve_nested(w, data):
    """L.resolve, with a dotted forPath (schema.properties.tenant.enum) written at its nested path as snowplow does."""
    wd, refs = L.resolve({**w, "spec": {**w["spec"], "widgetDataTemplate": [t for t in w["spec"].get("widgetDataTemplate", []) or [] if "." not in t["forPath"]]}}, data)
    for t in w["spec"].get("widgetDataTemplate", []) or []:
        if "." in t["forPath"]:
            *head, last = t["forPath"].split(".")
            node = wd
            for k in head:
                node = node[k]
            node[last] = L.jq(t["expression"], data)
    return wd, refs


def resolve(widgets, name, data):
    w = next(d for d in widgets if d["metadata"]["name"] == name)
    wd, refs = resolve_nested(w, data)
    w2 = copy.deepcopy(w)
    w2["spec"]["widgetData"] = wd
    w2["spec"].pop("widgetDataTemplate", None)
    errs = L.validate(w2, schemas)
    check(not errs, f"resolved {w['kind']}/{name} validates" + (f": {errs[:2]}" if errs else ""))
    return wd, refs


cells = lambda row: {c["valueKey"]: c for c in row}
wd, refs = resolve(tw, "page-costs", out)
check([i["resourceRefId"] for i in wd["items"]] == ["header", "filters", "tiles", "heading", "compositions", "util"] and [x["id"] for x in refs] == [i["resourceRefId"] for i in wd["items"]], "list view: header, filters, tiles, compositions, utilization")
wd, refs = resolve(tw, "page-costs", nodata)
check([i["resourceRefId"] for i in wd["items"]] == ["header", "filters", "empty", "util"], "no data: header, filters, the empty result, and utilization (which has its own data)")
# the coverage line of the tenant page: one line under the filters, only when something is missing; a failed read is never "0 missing"
tp = lambda data: [i["resourceRefId"] for i in resolve(tw, "page-costs", data)[0]["items"]]
cov0 = jqf(cf, {**STAGES, "coverage": {"missingSeconds": 0, "inconsistent": False, "tenants": []}})
check(cov0["coverage"] == {"missingSeconds": 0, "useNotMeasuredSeconds": 0, "unknownBefore": ""} and cov0["coverageError"] is None and tp(cov0) == ["header", "filters", "tiles", "heading", "compositions", "util"], "coverage: nothing missing, nothing said")
cov1 = jqf(cf, {**STAGES, "coverage": {"missingSeconds": 600, "unknownBefore": "2026-12-03T00:00:00Z", "inconsistent": False, "tenants": []}})
check(tp(cov1) == ["header", "filters", "coverage", "coverage-unknown", "tiles", "heading", "compositions", "util"], f"coverage: both lines, right under the filters ({tp(cov1)})")
c1w, c2w = resolve(tw, "costs-coverage", cov1)[0], resolve(tw, "costs-coverage-unknown", cov1)[0]
check(c1w["textKey"] == "app.showback.costs.not-measured" and c1w["textParams"] == {"n": 10} and "10 minutes" in c1w["text"] and c2w["textParams"] == {"date": 1796256000000} and c2w["textKey"] == "app.showback.costs.not-measured-unknown", f"coverage: the minutes and the date are parameters of their keys ({c1w['text']} / {c2w['text']})")
both = jqf(cf, {**STAGES, "coverage": {"missingSeconds": 600, "useNotMeasuredSeconds": 1200, "unknownBefore": "2026-12-03"}})
check(tp(both) == ["header", "filters", "coverage", "coverage-use", "tiles", "heading", "compositions", "util"], f"coverage: a gap and reserved counting: two lines ({tp(both)})")
u = resolve(tw, "costs-coverage-use", both)[0]
check(u["textKey"] == "app.showback.costs.use-not-measured" and u["textParams"] == {"n": 20} and "what they reserve" in u["text"], f"coverage: the reserved line on the tenant page ({u['text']})")
lw = resolve(tw, "costs-coverage", jqf(cf, {**STAGES, "coverage": {"missingSeconds": 9000}}))[0]
check(lw["textKey"] == "app.showback.costs.not-measured-long" and lw["textParams"] == {"h": 2, "m": 30}, "coverage: over two hours it says hours and minutes")
covf = jqf(cf, {**STAGES, "coverageError": {"status": 500, "message": "internal detail"}, "coverage": {"missingSeconds": 0}})
check(covf["coverageError"] == "failed" and "internal detail" not in json.dumps(covf) and covf["error"] is None and covf["lines"] and tp(covf) == ["header", "filters", "coverage-failed", "tiles", "heading", "compositions", "util"], "coverage: a failed read says so (never '0 minutes', never the error's text) and the cost page stays")
check(jqf(cf, {**STAGES, "coverage": {"missingSeconds": 0, "inconsistent": True}})["coverageError"] == "failed", "coverage: inconsistent figures are a failed read")
one_ = lambda row, v: {**row, "tagKey": "team", "tagValue": v, "untagged": v == ""}
T0_ = STAGES["showback"]["items"][0]
# the tag section: "Group by tag" and "Only this tag" over the tenant's own tags, in the tenant's own RESTAction
from urllib.parse import parse_qsl, urlsplit
tpath = lambda extras: L.jq(costs_api["byTag"], {"month": "2026-12", **extras})
tq = lambda extras: parse_qsl(urlsplit(tpath(extras)).query, keep_blank_values=True)
BASEQ = [("tenant", "acme"), ("granularity", "monthly"), ("from", "2026-12-01"), ("to", "2027-01-01")]
check(L.jq(costs_api["tags"], {"month": "2026-12", "tenant": "globex", "tagKey": "x"}) == "/v1/tags?tenant=acme&from=2026-12-01&to=2027-01-01", "tags: the choices of the month, the tenant acme first and once, nothing of the extras")
check(tq({}) == BASEQ and tq({"tagKey": "team"}) == BASEQ + [("tagKey", "team")] and tq({"tagKey": "team,env", "tag": "team:red"}) == BASEQ + [("tagKey", "env"), ("tagKey", "team"), ("tag", "team:red")], "tags: each chosen key and pair is one parameter after the pinned tenant")
for bad_x in ({"tenant": "globex"}, {"tag": "team:red&tenant=globex"}, {"tagKey": "team&tenant=globex"}, {"tag": "team:a\\,b&tenant=globex#x"}, {"month": "2026-12&tenant=globex"}, {"tag": ["tenant:globex"], "tagKey": {"tenant": "globex"}}):
    q_ = parse_qsl(urlsplit(L.jq(costs_api["byTag"], {"month": "2026-12", **bad_x})).query, keep_blank_values=True)
    check([v for k, v in q_ if k == "tenant"] == ["acme"] and q_[0] == ("tenant", "acme") and not [k for k, _ in q_ if k not in ("tenant", "granularity", "from", "to", "tagKey", "tag")], f"tags: {bad_x} cannot name another tenant ({q_})")
check(tq({"tagKey": "*"}) == BASEQ and tq({"tagKey": "untagged,team"}) == BASEQ + [("tagKey", "team")], "tags: the API's own words * and untagged are not taken as keys (their rows would not add up)")
# a tag value is free text: one row each. The Select writes a backslash before a comma or a backslash; what the API receives is the one value, whole.
sel_ = lambda v: v.replace("\\", "\\\\").replace(",", "\\,")
for what, v in (("double quotes", 'a"b"'), ("single quotes", "a'b' OR '1'='1"), ("ampersand", "a&tenant=globex"), ("hash", "a#b"), ("percent", "a%26tenant%3Dglobex%"), ("line break", "a\nb"), ("leading line break", "\nb\r\nX: y"),
                ("very long", "x" * 5000), ("comma", "a,b"), ("backslash", "a\\b\\"), ("colon", "a:b:c"), ("plus and space", "a+b c"), ("template text", "${ .tenant } $(id) {{ x }}"), ("markup", "<img src=x onerror=alert(1)>"), ("other script", "città-東京")):
    check(tq({"tag": sel_("team:" + v)}) == BASEQ + [("tag", "team:" + v)], f"free text, {what}: one encoded parameter with exactly this value, the address is not extended")
    shown_ = jqf(cf, {**STAGES, "tags": {"items": [{"key": "team", "values": [{"value": v}]}]}, "byTag": {"items": [one_(T0_, v)]}, "tagKey": "team"})
    check(shown_["tagPairs"] == ["team:" + v] and [x["value"] for x in resolve(tw, "costs-tags-only", shown_)[0]["options"]] == ["team:" + v] and cells(resolve(tw, "costs-tags-values", shown_)[0]["dataSource"][0])["tag"] == {"valueKey": "tag", "kind": "jsonSchemaType", "type": "string", "stringValue": v}, f"free text, {what}: the page shows it as plain text, unchanged")
check(tq({"tagKey": "team\nx,a b,a&b," + "k" * 64}) == BASEQ and tq({"tag": "a b:c,:x,team:"}) == BASEQ, "what cannot be a tag key, and a pair without a key or a value, is not sent")
check(tq({"tagKey": "a,b,c,d,e,f"}) == BASEQ and len(tq({"tagKey": "a,b,c,d,e"})) == len(BASEQ) + 5, "tags: more than five are not sent")
for sn in ("tags", "byTag"):
    st = next(s_ for s_ in ras["showback-tenant-costs"]["spec"]["api"] if s_["name"] == sn)
    check(st["verb"] == "GET" and st.get("continueOnError") is True and st["errorKey"] == sn + "Error" and "exportJwt" not in st and st["endpointRef"] == {"name": "showback-endpoint", "namespace": NS}, f"the {sn} stage is a tenant-pinned GET that cannot fail the page")
tsec = lambda data: [i["resourceRefId"] for i in resolve(tw, "costs-tags-section", data)[0]["items"]]
CAT = {"tags": {"items": [{"key": "team", "values": [{"value": "red", "cost": 12}, {"value": "a,b", "cost": 1}]}, {"key": "env", "values": [{"value": "prod", "cost": 5}]}]}}
T0 = STAGES["showback"]["items"]
one = lambda row, v: {**row, "tagKey": "team", "tagValue": v, "untagged": v == ""}
BYTAG = {"byTag": {"items": [one(T0[0], "red"), one(T0[4], "red"), one(T0[1], "Untagged"), one(T0[2], ""), one(T0[3], ""), one(T0[5], "")]}}
check(out["tagKeys"] == [] and "tags" not in tp(out) and "tags" not in tp(nodata), "no tags: no section, the page is as without it")
t0 = jqf(cf, {**STAGES, **CAT})
check(tp(t0) == ["header", "filters", "tiles", "heading", "compositions", "tags", "util"] and tsec(t0) == ["filters"] and t0["tagRows"] == [] and t0["lines"] == out["lines"] and t0["total"] == out["total"], "tags, none chosen: the two choices below the compositions, everything else unchanged")
check("tags" not in tp({**t0, "composition": "c1"}), "the detail view has no tag section")
check([o["value"] for o in resolve(tw, "costs-tags-key", t0)[0]["options"]] == ["env", "team"] and [o["value"] for o in resolve(tw, "costs-tags-only", t0)[0]["options"]] == ["env:prod", "team:a,b", "team:red"], "the choices are the tenant's own keys and key:value pairs")
t1 = jqf(cf, {**STAGES, **CAT, **BYTAG, "tagKey": "team"})
check(tsec(t1) == ["filters", "totals", "values", "rows", "note"], f"grouped: total, one row per value, the rows, the note ({tsec(t1)})")
vals_ = [cells(x) for x in resolve(tw, "costs-tags-values", t1)[0]["dataSource"]]
check([(v["tag"]["stringValue"], v["tag"].get("stringValueKey"), v["cost"]["decimalValue"]) for v in vals_] == [("Untagged", None, "5.0000"), ("red", None, "12.0000"), ("Untagged", "app.showback.costs.untagged", "6.5000")], f"one row per value, Untagged last and translated, a value that reads Untagged stays a row of its own ({vals_})")
tot_ = [cells(x) for x in resolve(tw, "costs-tags-totals", t1)[0]["dataSource"]]
check([(t["currency"]["stringValue"], t["cost"]["decimalValue"]) for t in tot_] == [("USD", "23.5000")] and float(tot_[0]["cost"]["decimalValue"]) == t1["total"], "the total of the grouping is the page's total")
wd, _ = resolve(tw, "costs-tags-rows", t1)
check([c["valueKey"] for c in wd["columns"]] == ["tag", "cost", "currency", "service", "metric", "quantity", "unit"] and all(sorted(cells(x)) == sorted(c["valueKey"] for c in wd["columns"]) for x in wd["dataSource"]) and round(sum(float(cells(x)["cost"]["decimalValue"]) for x in wd["dataSource"]), 4) == 23.5, "rows: a cell per column, the costs add up to the total")
t2 = jqf(cf, {**STAGES, **CAT, "byTag": {"items": [T0[0]]}, "tag": "team:red"})
wd, _ = resolve(tw, "costs-tags-rows", t2)
check(tsec(t2) == ["filters", "totals", "rows"] and [c["valueKey"] for c in wd["columns"]] == ["cost", "currency", "service", "metric", "quantity", "unit"] and len(wd["dataSource"]) == 1, "only a filter: the total and the rows, no Tag column")
# the quantity of the rows behind the tags: hours with their unit, or why there are none, never a partial sum; the cost stays
def qt(*items, sel="red"):
    x = jqf(cf, {**STAGES, **CAT, "byTag": {"items": [one(i, sel) for i in items]}, "tagKey": "team"})
    return [cells(y) for y in resolve(tw, "costs-tags-rows", x)[0]["dataSource"]]
q1 = qt(T0[0])
check(len(q1) == 1 and q1[0]["quantity"]["decimalValue"] == "100.0000" and q1[0]["unit"]["stringValue"] == "core-hours" and q1[0]["unit"]["stringValueKey"] == "app.showback.usage.unit-core-hours", f"tag rows: the hours and their unit, not the stored sum ({q1[0]['quantity']})")
no_hours = {**T0[0], "usage": None, "usageUnit": "", "usageState": "not-available", "cost": 4}
for what, items, text, cost in (("a part without hours", (T0[0], no_hours), "not complete for this month", "14.0000"), ("no unit set", ({**no_hours, "usageState": "unit-not-set"},), "unit not set", "4.0000"), ("two units", (T0[0], {**T0[0], "usageUnit": "GiB-hours"}), "different units", "20.0000")):
    q1 = qt(*items)
    check(len(q1) == 1 and q1[0]["quantity"].get("stringValue") == text and "decimalValue" not in q1[0]["quantity"] and q1[0]["cost"]["decimalValue"] == cost and q1[0]["unit"]["stringValue"] == "", f"tag rows, {what}: \"{text}\", no partial sum, the whole cost")
q1 = qt(T0[0], {**no_hours, "usageState": "ok", "usageUnit": "core-hours"})
check("decimalValue" in q1[0]["quantity"], "PLANTED FAULT: a part without hours passed as ok gives a partial sum (the check above can fail)")
t3 = jqf(cf, {**STAGES, **CAT, "byTag": {"items": [{**T0[0], "tags": {"team": "red", "env": ""}}]}, "tagKey": "team,env"})
check(t3["tagRows"][0]["tag"] == "env=–, team=red", f"several tags: key=value, a dash for none ({t3['tagRows'][0]['tag']})")
check(tsec(jqf(cf, {**STAGES, **CAT, "byTag": {"items": []}, "tag": "team:other"})) == ["filters", "totals", "rows"], "a value the tenant does not have: empty tables, no error")
check(tsec(jqf(cf, {**STAGES, **CAT, "tagKey": "a,b,c,d,e,f"})) == ["filters", "limit"], "too many tags: the notice")
check(tsec(jqf(cf, {**STAGES, **CAT, "tagKey": "team", "byTag": {"items": [one({**T0[0], "metric": f"m{i}"}, "red") for i in range(2001)]}})) == ["filters", "narrow"], "too many rows: the notice, never a cut list")
e1 = jqf(cf, {**STAGES, "tagsError": {"message": "internal detail"}})
e2 = jqf(cf, {**STAGES, **CAT, "tagKey": "team", "byTagError": {"message": "internal detail"}})
check(tsec(e1) == ["errors"] and tsec(e2) == ["filters", "errors"] and all("internal detail" not in json.dumps(e) and e["error"] is None and e["lines"] == out["lines"] and tp(e)[-2:] == ["tags", "util"] for e in (e1, e2)), "a failed tag read: a notice in the section, never an empty table, the rest of the page stays")
check(jqf(cf, {**STAGES, **CAT, "byTagError": "x"})["tagsError"] is None, "nothing chosen: a failed breakdown nobody asked for says nothing")
for n in ("costs-tags-filters", "costs-tags-error", "costs-tags-limit", "costs-tags-narrow", "costs-tags-note"):
    resolve(tw, n, t1)
adm = lambda n: next(d for d in admin if d["metadata"]["name"] == n)["spec"]["widgetData"]
ten = lambda n: next(d for d in tw if d["metadata"]["name"] == n)["spec"]["widgetData"]
check(ten("costs-tags-key") == adm("sbc-tagkey") and ten("costs-tags-only") == adm("sbc-tagonly") and ten("costs-tags-note") == adm("sbc-tagnote") and ten("costs-tags-limit") == adm("sbc-taglimit"), "the choices, the note and the limit are the admin tab's, word for word and key for key")
check("/v1/tags?tenant=__TENANT__&from=" in gv["costsPaths"] and all("/v1/tags" not in gv[v] and "&tag=" not in gv[v] for v in ("path", "compositionPaths", "utilizationPaths")), "guard: the tag paths are admitted for showback-tenant-costs only")
# snowplow takes only the text written in a path as part of the address; anything computed (a join, a reduce, a format other than @uri) is escaped as one
# value. jq alone does not show that, so the rule is checked on the text: after the address begins, nothing that puts text together in a loop.
looped = lambda p: bool(re.search(r"\bjoin\(|\breduce\b|\badd\b|\bmap\(|@(?!uri\b)[a-z]", p[p.index('"/v1/'):] if '"/v1/' in p else ""))
tenant_paths = [(r_, s_["name"], s_["path"]) for r_ in ras if r_.startswith("showback-tenant") for s_ in ras[r_]["spec"]["api"]]
check(len(tenant_paths) > 8 and not [x for x in tenant_paths if looped(x[2])], f"every address of the tenant's RESTActions is written out, nothing of it is joined in a loop ({len(tenant_paths)} paths)")
check(looped(costs_api["byTag"].replace('(if ($tk | length) > 0 then "&tagKey=" + ($tk[0] | @uri) else "" end)', '([ $tk[] | "&tagKey=" + (. | @uri) ] | join(""))')), "PLANTED FAULT caught: the tags joined in a loop")
# no allow-list of any tenant RESTAction may hold a read of the tags, or of costs by tag, without the namespace's own tenant as its first parameter
loose = lambda vs: sorted(n for n, e in vs.items() for m in re.finditer(r"/v1/(tags|showback)", e) if not re.match(r"\?tenant=(__TENANT__|' \+ variables\.tenant \+ ')(&|\"| )", e[m.end():]))
check(sum(e.count("/v1/tags") for e in gv.values()) == 1 and loose(gv) == [], f"guard: every read of tags and costs in every allow-list names the namespace's tenant first ({loose(gv)})")
for what, new in (("no tenant", "/v1/tags?from="), ("another tenant", "/v1/tags?tenant=globex&from="), ("the tenant second", "/v1/tags?from=2026&tenant=__TENANT__&x=")):
    bad_gv = {**gv, "costsPaths": gv["costsPaths"].replace("/v1/tags?tenant=__TENANT__&from=", new)}
    check(bad_gv != gv and loose(bad_gv) == ["costsPaths"], f"PLANTED FAULT caught: an allow-list with /v1/tags and {what}")
check(loose({**gv, "compositionPaths": gv["compositionPaths"] + "'/v1/tags'"}) == ["compositionPaths"], "PLANTED FAULT caught: /v1/tags with no query in another allow-list")
wd, refs = resolve(tw, "page-costs", {**out, "composition": "c1"})
check([i["resourceRefId"] for i in wd["items"]] == ["detail-header", "filters", "back", "items-heading", "items", "resources-heading", "resources", "util-comps"], "detail view: header, back, items, resources, the composition's utilization")
check(all(x["name"] in {d["metadata"]["name"] for d in tw} for x in refs), "every ref the root resolves is a rendered widget")
wd, _ = resolve(tw, "costs-total", out)
check(wd["value"] == "23.50" and wd["title"] == "Month to date" and wd["suffix"] == "USD", "tile: month to date total")
wd, _ = resolve(tw, "costs-total", {**out, "month": "2026-01"})
check(wd["title"] == "Total for January 2026", f"tile: another month is named ({wd['title']})")
check(wd["titleKey"] == "app.showback.tenant.total-for-month" and wd["titleParams"]["month"] == 1768478400000 and "1768478400000" not in wd["title"], "tile: the month key takes ms of the 15th 12:00 UTC; the fallback title reads the month name, never the number")
# a read that failed, ?month=abc, ?month= : no widget breaks on the month (it reads as this month, as the filter does)
for bad_m in ("", "abc", "2026-13", "2026-1", None, 5):
    for wname, extra in (("costs-total", {}), ("costs-total", {"error": "boom"}), ("costs-empty", {"error": "boom"}), ("costs-empty", {}), ("costs-detail-header", {"name": "shop", "blueprint": "web-app", "total": 1})):
        wd, _ = resolve(tw, wname, {**out, **extra, "month": bad_m})
        check(all(isinstance(wd.get(k2, {}).get("month", 0), (int, float)) for k2 in ("titleParams", "subTitleParams", "subtitleParams")), f"{wname} {extra} with month {bad_m!r}: the month parameter is a number")
wd, _ = resolve(tw, "costs-ai", out)
check(wd["value"] == "2.50" and wd["suffix"] == "USD of 5.00 USD" and wd["suffixParams"]["allowance"] == 5, f"AI credit: used of the allowance ({wd['value']} {wd['suffix']})")
wd, _ = resolve(tw, "costs-ai-progress", out)
check(wd["percent"] == 50 and wd["status"] == "normal", "AI credit bar: 50 percent")
wd, _ = resolve(tw, "costs-ai-progress", {**out, "creditUsed": 9})
check(wd["percent"] == 100 and wd["status"] == "exception", "AI credit bar: capped at 100 and red once the allowance is used")
wd, refs = resolve(tw, "costs-card-ai", out)
check([i["resourceRefId"] for i in wd["items"]] == ["stat", "bar"], "the AI card shows the bar when the credit is metered")
# Every Statistic value is an integer or a string (the CRD's int-or-string), never a fractional JSON number: the portal's cache refuses the
# widget otherwise. Fractional, zero, missing and large inputs, for each Statistic of the page and for both credit shapes.
for state in ("active", "suspended", "unmetered"):
    for case, inp, want in (("fractional", {"total": 0.1 + 0.2, "aiUsed": 0.1 + 0.2, "creditUsed": 0.1 + 0.2}, "0.30"), ("zero", {"total": 0, "aiUsed": 0, "creditUsed": 0}, "0.00"),
                            ("missing", {}, "0.00"), ("null", {"total": None, "aiUsed": None, "creditUsed": None}, "0.00"),
                            ("large", {"total": 123456789.5, "aiUsed": 123456789.5, "creditUsed": 123456789.5}, "123456789.50")):
        for name in ("costs-total", "costs-ai"):
            wd, _ = resolve(tw, name, {**inp, "creditState": state, "month": "2026-12"})
            check(wd["value"] == want and isinstance(wd["value"], str), f"{name} ({state}, {case}): value is the string {want!r} and validates ({wd['value']!r})")
# the credit stage in each state, through the filter, then the widgets
CREDIT = {
    "unmetered": {"credit": {"state": "unmetered"}},
    "absent stage": {},
    "suspended": {"credit": {"plan": "p1", "state": "suspended", "reason": "monthly_limit", "allowanceUsd": 4, "spentUsd": 4.5, "windowEnd": "2026-12-31T00:00:00Z"}},
    "trial exhausted": {"credit": {"plan": "p0", "state": "suspended", "reason": "trial_exhausted", "allowanceUsd": 0, "spentUsd": 0}},
    "error": {"credit": None, "creditError": "502"},
    "unknown state": {"credit": {"state": "something-new", "allowanceUsd": 99, "spentUsd": 1}},
}
res = {k: jqf(cf, {**STAGES, **{kk: vv for kk, vv in v.items()}} if k != "absent stage" else {kk: vv for kk, vv in STAGES.items() if kk != "credit"}) for k, v in CREDIT.items()}
check(all(res[k]["creditState"] == "unmetered" and res[k]["allowanceUsd"] is None and res[k]["creditUsed"] is None for k in ("unmetered", "absent stage", "unknown state")), "unmetered (or no entry, or a state the page does not know): no allowance is ever invented")
check(res["error"]["creditState"] == "error" and res["error"]["allowanceUsd"] is None, "a failed credit read is 'error', never an allowance")
check(res["suspended"]["creditState"] == "suspended" and res["suspended"]["creditReason"] == "monthly_limit" and res["suspended"]["allowanceUsd"] == 4 and res["suspended"]["creditUsed"] == 4.5, "suspended: the entry's numbers and reason")
for k in ("unmetered", "absent stage", "error", "unknown state"):
    wd, _ = resolve(tw, "costs-ai", res[k])
    want = "USD - AI credit unavailable" if k == "error" else "USD - No AI credit limit"
    check(wd["suffix"] == want and wd["value"] == "2.50", f"AI credit, {k}: {wd['suffix']} (the month's AI cost, no limit)")
    wd, refs = resolve(tw, "costs-card-ai", res[k])
    check([i["resourceRefId"] for i in wd["items"]] == ["stat"], f"AI credit, {k}: no bar")
wd, _ = resolve(tw, "costs-ai", res["suspended"])
check(wd["value"] == "4.50" and wd["suffix"] == "USD of 4.00 USD - suspended (monthly limit reached)", f"AI credit, suspended: shows its reason ({wd['suffix']})")
wd, _ = resolve(tw, "costs-ai", res["trial exhausted"])
check(wd["suffix"] == "USD of 0.00 USD - suspended (trial credit used up)", f"AI credit, trial exhausted ({wd['suffix']})")
wd, _ = resolve(tw, "costs-ai-progress", res["suspended"])
check(wd["percent"] == 100 and wd["status"] == "exception", "AI credit bar, suspended: full and red")
wd, _ = resolve(tw, "costs-ai-progress", res["trial exhausted"])
check(wd["percent"] == 100 and wd["status"] == "exception", "AI credit bar, a zero allowance suspended: full and red, no division by zero")
wd, refs = resolve(tw, "costs-card-ai", res["suspended"])
check([i["resourceRefId"] for i in wd["items"]] == ["stat", "bar"], "the AI card shows the bar when suspended")
for state, data, label, color in (("fresh", out, "Up to date", "success"), ("stale", stale, "Out of date (unauthorized)", "warning"), ("unknown", nofeed, "No data reported yet", "gray")):
    wd, _ = resolve(tw, "costs-status", data)
    check(wd["label"] == label and wd["color"] == color, f"data status chip, {state}: {wd['label']} / {wd['color']}")
wd, _ = resolve(tw, "costs-compositions", out)
rows = wd["dataSource"]
check(len(rows) == len(lines) and cells(rows[0])["name"]["stringValue"] == "shop" and cells(rows[0])["cost"]["decimalValue"] == "12.00", "table: a row per line, cost as a two-place decimal")
check(wd["rowNavigateTo"] == "/costs?month={month}&composition={composition}" and cells(rows[0])["composition"]["stringValue"] == "c1" and cells(rows[0])["month"]["stringValue"] == THIS, "table: a row opens its composition (the id and month are cells the route is filled from)")
check(cells(rows[1])["blueprint"]["stringValue"] == "selfservice-krateo (platform)", "table: the child platform composition is labelled")
check(cells(next(x for x in rows if cells(x)["name"]["stringValue"] == "gone"))["state"]["stringValue"] == "Ended" and cells(next(x for x in rows if cells(x)["name"]["stringValue"] == "Charges"))["composition"]["stringValue"] == "", "table: an ended composition is tagged, the Charges line opens nothing")
wd, _ = resolve(tw, "costs-month", out)
check(len(wd["options"]) == 12 and wd["options"][0]["value"] == THIS and wd["defaultValue"] == THIS, "month Select: the last twelve months, this one first")

cmp_f = ras["showback-tenant-composition"]["spec"]["filter"]
DETAIL = {"month": "2026-12", "composition": "c1", "compositions": {"items": LEDGER},
          "items": {"items": [
              {"blueprint": "web-app", "metric": "storage.gib", "class": "ssd", "unit": "gib", "currency": "USD", "status": "priced", "quantity": 480, "unitPrice": 0.0416667, "cost": 20, "usage": 40, "usageUnit": "GiB-hours", "usageState": "ok", "usagePrice": 0.5},
              {"blueprint": "web-app", "metric": "bucket.count", "class": "std", "unit": "bucket", "currency": "", "status": "unpriced", "quantity": 1, "unitPrice": None, "cost": None, "usage": None, "usageUnit": "", "usageState": "unit-not-set", "usagePrice": None},
              {"blueprint": "web-app", "metric": "compute.cpu", "class": "", "unit": "core", "currency": "", "status": "showback_only", "quantity": 36, "unitPrice": None, "cost": 0, "usage": 3, "usageUnit": "core-hours", "usageState": "ok", "usagePrice": None}]},
          "resources": {"items": [
              {"type": "composition", "resource_id": "c1"},
              {"type": "managed-resource", "resource_id": "v1", "metric": "storage.gib", "attributes": {"class": "ssd", "name": "data"}, "quantity": 40, "unit": "gib", "started_at": "2026-12-01T10:00:00Z", "ended_at": None, "ended_estimated": False},
              {"type": "managed-resource", "resource_id": "b1", "metric": "bucket.count", "attributes": {}, "quantity": 1, "unit": "bucket", "started_at": "2026-12-01T10:00:00Z", "ended_at": "2026-12-05T10:00:00Z", "ended_estimated": True}]}}
dout = jqf(cmp_f, DETAIL)
check(dout["name"] == "shop" and dout["blueprint"] == "web-app" and dout["state"] == "active" and dout["total"] == 20 and len(dout["items"]) == 3 and len(dout["resources"]) == 2, "detail output: name, blueprint, total of the priced items, items, the managed resources only")
check(jqf(cmp_f, {**DETAIL, "composition": "nope"})["state"] == "unknown", "an unknown composition id is 'unknown', not another's data")
wd, _ = resolve(tw, "costs-detail-header", dout)
check(wd["title"] == "shop" and "Blueprint web-app" in wd["subtitle"] and "20.00 USD" in wd["subtitle"], f"detail header: {wd['title']} / {wd['subtitle']}")
check(wd["subtitleKey"] == "app.showback.tenant.detail.subtitle-blueprint-month" and isinstance(wd["subtitleParams"]["month"], int) and "December 2026" in wd["subtitle"] and "1768" not in wd["subtitle"], f"detail header: month key in ms, readable fallback ({wd['subtitle']})")
wd, _ = resolve(tw, "costs-items", dout)
ir = [cells(x) for x in wd["dataSource"]]
check([c["metric"]["stringValue"] for c in ir] == ["storage.gib", "bucket.count", "compute.cpu"] and ir[0]["unitPrice"]["stringValue"] == "0.5 USD per GiB-hour" and ir[0]["unitPrice"]["stringValueKey"] == "app.showback.usage.price-per-gib-hours" and ir[0]["unitPrice"]["stringValueParams"] == {"price": "0.5", "currency": "USD"} and ir[0]["quantity"]["decimalValue"] == "40" and ir[0]["unit"]["stringValue"] == "GiB-hours" and ir[0]["cost"]["decimalValue"] == "20.00" and ir[0]["class"]["stringValue"] == "ssd", "items: metric, class, quantity, unit price, cost")
check(ir[1]["cost"]["stringValue"] == "No price set" and ir[1]["cost"]["kind"] == "tag" and ir[1]["unitPrice"]["stringValue"] == "No price set" and ir[1]["quantity"]["stringValue"] == "unit not set" and ir[2]["cost"]["stringValue"] == "Measured, not billed", "an unpriced item is a 'No price set' tag, never a zero; a measured-only one says so")
for unit, one_, key, more in (("core-hours", "core-hour", "price-per-core-hours", {}), ("MiB-hours", "MiB-hour", "price-per-mib-hours", {}), ("instance-hours", "instance-hour", "price-per-instance-hours", {}), ("floating-IP-hours", "floating-IP-hour", "price-per-floating-ip-hours", {}),
                              ("composition-hours", "composition-hour", "price-per-composition-hours", {}), ("compositions", "composition", "price-per-compositions", {}), ("widget-hours", "widget-hour", "price-per", {"unit": "widget-hour"})):
    c = cells(resolve(tw, "costs-items", jqf(cmp_f, {**DETAIL, "items": {"items": [{**DETAIL["items"]["items"][0], "usageUnit": unit}]}}))[0]["dataSource"][0])["unitPrice"]
    check(c["stringValue"] == f"0.5 USD per {one_}" and c["stringValueKey"] == "app.showback.usage." + key and c["stringValueParams"] == {"price": "0.5", "currency": "USD", **more}, f"items: the price per {unit} has its own sentence, {key} ({c})")
for usage, text in ((48.25, "48.25"), (1234567.89012, "1234567.8901"), (0.0001, "0.0001"), (0, "0")):
    c = cells(resolve(tw, "costs-items", jqf(cmp_f, {**DETAIL, "items": {"items": [{**DETAIL["items"]["items"][0], "usage": usage}]}}))[0]["dataSource"][0])["quantity"]
    check(c["type"] == "decimal" and c["decimalValue"] == text and "stringValue" not in c, f"items: a quantity of {usage} is a decimal value like the cost next to it ({c.get('decimalValue')})")
for price, usage, text in ((0.0123456, 2, "0.012346 USD per GiB-hour"), (0.00000004, 2, "< 0.000001 USD per GiB-hour"), (12, 2, "12 USD per GiB-hour"), (None, 0, "not available")):
    one = {**DETAIL["items"]["items"][0], "usagePrice": price, "usage": usage}
    c = cells(resolve(tw, "costs-items", jqf(cmp_f, {**DETAIL, "items": {"items": [one]}}))[0]["dataSource"][0])
    check(c["unitPrice"]["stringValue"] == text, f"items: average price {price} of {usage} hours reads {c['unitPrice']['stringValue']!r}, never 0")
    par = c["unitPrice"].get("stringValueParams", {}).get("price")
    check(par == (None if text.startswith(("<", "not")) else text.split(" ")[0]) and (par is None or re.fullmatch(r"[0-9]+([.][0-9]{1,6})?", par)), f"items: the price of the translated text is a plain decimal text with at most six decimals, and never 0 for a price that is there ({par!r})")
c = cells(resolve(tw, "costs-items", jqf(cmp_f, {**DETAIL, "items": {"items": [{"metric": "charge", "unit": "EUR", "currency": "EUR", "status": "priced", "quantity": 12, "cost": 12, "usage": 12, "usageUnit": "EUR", "usageState": "ok", "usagePrice": 1}]}}))[0]["dataSource"][0])
check(c["quantity"]["decimalValue"] == "12" and c["unit"]["stringValue"] == "EUR" and c["unitPrice"]["stringValue"] == "", "items: an amount has its currency as unit and no price of its own")
wd, _ = resolve(tw, "costs-resources", dout)
rr = [cells(x) for x in wd["dataSource"]]
check(rr[0]["state"]["stringValue"] == "Current" and rr[1]["state"]["stringValue"] == "Ended" and rr[1]["ended"]["stringValue"] == "2026-12-05 (estimated)" and rr[0]["name"]["stringValue"] == "data" and rr[0]["quantity"]["stringValue"] == "40 gib", "resources: current and ended, the estimated end marked")
check(sorted(c["valueKey"] for c in next(d for d in tw if d["metadata"]["name"] == "costs-resources")["spec"]["widgetData"]["columns"]) == sorted(rr[0]), "resources: every column has its cell")
check(sorted(c["valueKey"] for c in next(d for d in tw if d["metadata"]["name"] == "costs-items")["spec"]["widgetData"]["columns"]) == sorted(ir[0]), "items: every column has its cell")
wd, _ = resolve(tw, "costs-empty", nodata)
check(wd["title"] == "No costs recorded yet" and wd["subTitle"].startswith("Nothing has been recorded for "), "empty state names the month")
check(wd["subTitleKey"] == "app.showback.tenant.empty.subtitle-month" and isinstance(wd["subTitleParams"]["month"], int), "empty state: the month key takes the month in ms, the fallback text names it")
wd, _ = resolve(tw, "costs-empty", {**nodata, "error": "boom"})
check(wd["subTitle"].startswith("The costs could not be read"), "an error is not shown as 'no costs'")
check("can't be read" in wd["title"] and wd["title"] != "No costs recorded yet" and wd["titleKey"] == "app.showback.tenant.error.title" and wd["status"] == "warning" and wd["subTitleKey"] == "app.showback.tenant.empty.error", f"an error has its own heading, status and key, never the empty state's heading ({wd['title']})")
wd_ok, _ = resolve(tw, "costs-empty", nodata)
check(wd_ok["title"] == "No costs recorded yet" and wd_ok["titleKey"] == "app.showback.tenant.empty.title" and wd_ok["status"] == "info", "and the empty state keeps its own")
resolve(tw, "costs-back", out)

# 5. the admin page
af = pra["spec"]["filter"]
ADMIN = {"month": THIS,
         "overview": {"items": [r("web-app", "compute.cpu", 100, 10), r("_gateway", "llm_cost_usd", 2.5, 2.5), {**r("web-app", "compute.cpu", 5, 7), "tenant": "globex"}]},
         "feeds": {"items": [{"feed": "compute", "tenant": "acme", "stale": False}, {"feed": "external", "tenant": "globex", "stale": True, "class": "forbidden_kind"}, {"feed": "compute", "tenant": "globex", "stale": False}]},
         "unattributed": {"items": [{"feed": "compute", "tenant": "globex", "metric": "compute.cpu"}, {"feed": "llm", "tenant": "*", "metric": "llm_cost_usd"}]},
         "pricelists": {"items": [{"metadata": {"name": "old"}, "spec": {"currency": "USD", "validFrom": "2026-01-01T00:00:00Z", "prices": [{}]}}, {"metadata": {"name": "new"}, "spec": {"currency": "USD", "validFrom": "2026-06-01T00:00:00Z", "prices": [{}, {}]}, "status": {"loaded": True, "rows": 2}}]},
         "meters": {"items": [{"metadata": {"name": "repos"}, "spec": {"metric": "repo.count", "unit": "repo", "match": {"resource": {"group": "github.example", "kind": "Repo"}, "blueprints": ["web-app"]}}, "status": {"childrenWatched": 2, "objectsObserved": 7, "conditions": [{"type": "Ready", "status": "True"}]}},
                                   {"metadata": {"name": "pods"}, "spec": {"metric": "pod.count", "unit": "pod", "match": {"resource": {"group": "", "kind": "Pod"}}}}]},
         "charges": {"items": [{"metadata": {"namespace": "tenant-acme", "name": "charge-1", "annotations": {"showback.krateo.io/created-by": "alice"}}, "spec": {"composition": "", "description": "support", "type": "Recurring", "amount": "50", "currency": "USD", "validFrom": "2026-12-01"}, "status": {"billedThrough": "2026-12-10"}}]},
         "namespaces": {"items": [{"metadata": {"name": "tenant-acme", "labels": {"krateo.io/tenant-user": "acme"}}}, {"metadata": {"name": "tenant-x", "labels": {}}}]}}
aout = jqf(af, ADMIN)
tn = {t["tenant"]: t for t in aout["tenants"]}
check(sorted(tn) == ["acme", "globex"] and tn["acme"]["cost"] == 12.5 and tn["acme"]["aiUsed"] == 2.5 and tn["acme"]["status"] == "fresh" and tn["acme"]["unattributed"] == 0, f"tenants: acme {tn['acme']}")
check(tn["globex"]["status"] == "stale" and tn["globex"]["class"] == "forbidden_kind" and tn["globex"]["unattributed"] == 1 and tn["globex"]["cost"] == 7, f"tenants: globex stale with its class, one unattributed line ({tn['globex']})")
check([p["name"] for p in aout["pricelists"]] == ["new", "old"] and aout["pricelists"][1]["rows"] == 1 and aout["meters"][1]["resource"] == "core/Pod" and aout["chargeTargets"] == ["tenant-acme"] and aout["charges"][0]["createdBy"] == "alice", "price lists newest first, the core group named, only labelled tenant namespaces are charge targets")
check(jqf(af, {**ADMIN, "pricelistsError": "forbidden"})["errors"] == ["forbidden"], "a failed read is carried as an error, not as an empty tab")
wd, _ = resolve(admin, "sba-tenants", aout)
rr = [cells(x) for x in wd["dataSource"]]
check(rr[0]["tenant"]["stringValue"] == "acme" and rr[0]["data"]["stringValue"] == "Fresh" and rr[0]["unattributed"]["stringValue"] == "None" and rr[1]["data"]["stringValue"] == "Stale: forbidden_kind (external)" and rr[1]["unattributed"]["stringValue"] == "1 line", "Tenants tab: month total, data chip with the failure class, unattributed chip")
check(rr[0]["ai"]["decimalValue"] == "2.50", "Tenants tab: AI credit used")
wd, _ = resolve(admin, "sba-prices", aout)
check([cells(x)["name"]["stringValue"] for x in wd["dataSource"]] == ["new", "old"] and cells(wd["dataSource"][1])["loaded"]["stringValue"] == "Not loaded", "Price list tab")
wd, _ = resolve(admin, "sba-meters", aout)
mm = [cells(x) for x in wd["dataSource"]]
check(mm[0]["ready"]["stringValue"] == "Ready" and mm[0]["watched"]["stringValue"] == "2" and mm[0]["observed"]["stringValue"] == "7" and mm[0]["blueprints"]["stringValue"] == "web-app" and mm[1]["blueprints"]["stringValue"] == "any" and mm[1]["ready"]["stringValue"] == "Unknown", "Meter catalog tab: status counts and Ready")
wd, _ = resolve(admin, "sba-charges", aout)
cc = cells(wd["dataSource"][0])
check(cc["tenant"]["stringValue"] == "tenant-acme" and cc["composition"]["stringValue"] == "whole tenant" and cc["amount"]["stringValue"] == "50 USD" and cc["createdBy"]["stringValue"] == "alice", "Charges tab: tenant, composition, amount, creator")
check(sorted(c["valueKey"] for c in next(d for d in admin if d["metadata"]["name"] == "sba-charges")["spec"]["widgetData"]["columns"]) == sorted(cc), "Charges tab: every column has its cell")
wd, refs = resolve(admin, "sba-add-charge", aout)
check(wd["schema"]["properties"]["tenant"]["enum"] == ["tenant-acme"] and len(refs) == 1 and refs[0]["resource"] == "charges" and refs[0]["verb"] == "POST" and refs[0]["namespace"] == "tenant-acme" and refs[0]["apiVersion"] == "showback.krateo.io/v1alpha1", "Add charge: the tenant choices are the labelled tenant namespaces, one POST ref on charges")
wd, refs = resolve(admin, "sba-add-charge", {**aout, "chargeTargets": []})
check(refs == [], "Add charge: no tenant namespace, no ref to submit to")
form = next(d for d in admin if d["metadata"]["name"] == "sba-add-charge")["spec"]["widgetData"]
act = form["actions"]["rest"][0]
check(form["submitActionId"] == act["id"] and act["resourceRefId"] == "charge-to-post" and not [p for p in act["payloadToOverride"] if p["name"] not in ("metadata", "spec")], "Add charge: the submit action overrides only metadata and spec (apiVersion and kind come from the ref)")
FORM = {"tenant": "tenant-acme", "composition": "shop", "description": "Support", "type": "Recurring", "amount": "50.00", "validFrom": "2026-12-01", "reason": "Agreed support plan", "createdBy": "mallory", "kind": "Pod"}
ov = {p["name"]: L.jq(p["value"], {"json": FORM}) for p in act["payloadToOverride"]}
check(ov["metadata"]["namespace"] == "tenant-acme" and re.fullmatch(r"charge-\d{14}", ov["metadata"]["name"]), f"Add charge: the Charge lands in the chosen namespace ({ov['metadata']})")
check(ov["spec"] == {"composition": "shop", "description": "Support", "type": "Recurring", "amount": "50.00", "currency": "USD", "validFrom": "2026-12-01", "reason": "Agreed support plan", "per": "month"}, f"Add charge: spec ({ov['spec']})")
ov2 = {p["name"]: L.jq(p["value"], {"json": {**FORM, "type": "OneOff", "validTo": "2026-12-31", "currency": "EUR"}}) for p in act["payloadToOverride"]}
check("per" not in ov2["spec"] and ov2["spec"]["validTo"] == "2026-12-31" and ov2["spec"]["currency"] == "EUR", "Add charge: a one-off has no period; validTo and currency are carried")
check("showback.krateo.io/created-by" not in json.dumps(ov), "Add charge: the creator is never typed or sent (the Kyverno policy stamps it)")
wd, _ = resolve(admin, "sba-tabs", aout)
check([i["label"] for i in wd["items"]] == ["Tenants", "Costs", "Price list", "Meter catalog", "Charges", "Utilization"], "the tabs")
for n in ("sba-header", "sba-filters", "sba-month", "sba-tab-tenants", "sba-tab-prices", "sba-tab-meters", "sba-tab-charges", "sba-heading-add-charge", "page-showback-admin", "sba-tab-utilization", "sba-util-filters"):
    resolve(admin, n, aout)
tabs_refs = {x["id"]: x["name"] for x in next(d for d in admin if d["metadata"]["name"] == "sba-tabs")["spec"]["resourcesRefs"]["items"]}
check(all(n in {d["metadata"]["name"] for d in admin} for n in tabs_refs.values()), "every tab points at a rendered Flex")


# 7. utilization: the range reaches the paths whole or not at all, the filters keep the API's numbers, the widgets show them
ua = {s_["name"]: s_["path"] for s_ in ras["showback-tenant-utilization"]["spec"]["api"]}
for preset in ("1h", "1d", "7d", "30d"):
    check(L.jq(ua["utilization"], {"range": preset}) == f"/v1/utilization?tenant=acme&series=false&range={preset}", f"utilization path carries the preset {preset}")
for bad in ("2d", "", "1d&tenant=globex", "../x", "30D"):
    q = L.jq(ua["utilization"], {"range": bad, "tenant": "globex"})
    check(q == "/v1/utilization?tenant=acme&series=false&range=1d" and q.count("tenant=") == 1, f"utilization path: the range {bad!r} (and a tenant extra) is a day, tenant acme once")
check(L.jq(ua["byComposition"], {"range": "7d"}) == "/v1/utilization?tenant=acme&by=composition&range=7d" and ua["compositions"] == "/v1/resources?tenant=acme&type=composition", "by-composition path and the ledger path are tenant-pinned")
check(all(s_.get("verb") == "GET" and s_.get("continueOnError") is True and "exportJwt" not in s_ for s_ in ras["showback-tenant-utilization"]["spec"]["api"]), "tenant utilization stages are GETs that cannot fail the page and never forward a JWT")
# own dates: range=custom plus from and to in whole seconds since 1970 (what the RangePicker writes); the paths carry RFC 3339 times, only for range=custom
from urllib.parse import parse_qs, urlsplit
FS = {"from": "1764547200", "to": "1765843199"}   # 2025-12-01T00:00:00Z .. 2025-12-15T23:59:59Z
FT = {"from": "2025-12-01T00:00:00Z", "to": "2025-12-15T23:59:59Z"}
for name, extra in (("utilization", "series"), ("byComposition", "by")):
    q = parse_qs(urlsplit(L.jq(ua[name], {**FS, "range": "custom"})).query, keep_blank_values=True)
    check(q["from"] == [FT["from"]] and q["to"] == [FT["to"]] and "range" not in q and q["tenant"] == ["acme"], f"tenant {name} path: custom turns whole seconds into RFC 3339, tenant acme")
    for preset in ("1h", "7d", "30d", "1d", ""):
        q = parse_qs(urlsplit(L.jq(ua[name], {**FS, "range": preset})).query, keep_blank_values=True)
        check("from" not in q and "to" not in q and q["tenant"] == ["acme"], f"tenant {name} path: from/to next to the preset {preset!r} are ignored (switching back to a preset)")
    check(L.jq(ua[name], {"range": "custom"}) == L.jq(ua[name], {"range": "1d"}), f"tenant {name} path: custom with neither from nor to is the last day")
check(L.jq(ua["utilization"], {"range": "custom", "from": FS["from"]}) == "/v1/utilization?tenant=acme&series=false&from=2025-12-01T00%3A00%3A00Z&to=", "a lone from is sent as it is, so the API refuses it and the page shows why")
check(L.jq(ua["utilization"], {"range": "custom", "to": FS["to"]}) == "/v1/utilization?tenant=acme&series=false&from=&to=2025-12-15T23%3A59%3A59Z", "a lone to is sent as it is, so the API refuses it")
q = parse_qs(urlsplit(L.jq(ua["utilization"], {"range": "custom", "from": FS["to"], "to": FS["from"]})).query)
check(q["from"] == [FT["to"]] and q["to"] == [FT["from"]], "to before from: both are sent, the API refuses it (from before to) and the page shows why")
for hostile in ({"from": "1764547200&tenant=globex", "to": "1765843199"}, {"from": "1764547200", "to": "x&tenant=globex&by=composition"}, {"from": "a#b", "to": "../../v1/showback?tenant=globex"}, {"from": "abc", "to": "def"}, {"from": "12345678901234", "to": "-5"}):
    for name in ("utilization", "byComposition"):
        path = L.jq(ua[name], {**hostile, "range": "custom", "tenant": "globex"})
        q = parse_qs(urlsplit(path).query, keep_blank_values=True)
        check(path.startswith("/v1/utilization?tenant=acme&") and path.count("tenant=") == 1 and path.count("?") == 1 and path.count("&tenant") == 0 and set(q) <= {"tenant", "series", "by", "from", "to"}, f"tenant {name} path: hostile from/to ({hostile['from'][:12]}...) stay encoded values, tenant acme once")
check("from=abc&to=def" in L.jq(ua["utilization"], {"range": "custom", "from": "abc", "to": "def"}), "letters are passed on (the API refuses them), never turned into a date")
UF = ras["showback-tenant-utilization"]["spec"]["filter"]
UT = {"range": "7d", "composition": "",
      "utilization": {"items": [{"tenant": "acme", "feed": "compute", "metric": "compute.cpu", "unit": "core", "windows": 15, "avg": 6.2, "peak": 12, "latest": 9, "latestAt": "2026-12-01T11:10:00Z"}]},
      "byComposition": {"items": [{"tenant": "acme", "composition": "c1", "metric": "compute.cpu", "unit": "core", "windows": 2, "avg": 5.5, "peak": 6, "latest": 6},
                                  {"tenant": "acme", "composition": "c2", "metric": "compute.cpu", "unit": "core", "windows": 1, "avg": 7, "peak": 7, "latest": 7}]},
      "compositions": {"items": [{"resource_id": "c1", "attributes": {"name": "shop"}}]}}
uo = jqf(UF, UT)
# the usage sections: the notice replaces the tables when THEIR read failed (the filter reports `error`), and only then
uok = jqf(UF, UT)
sec = lambda n, d: [i["resourceRefId"] for i in resolve(tw, n, d)[0]["items"]]
check(sec("costs-util-section", uok) == ["heading", "table", "comps-heading", "comps"] and sec("costs-util-comps-section", uok) == ["comps-heading", "comps"], "usage sections: tables when read")
for e in ("utilizationError", "byCompositionError", "compositionsError"):
    ubad = jqf(UF, {**UT, e: "boom"})
    check(sec("costs-util-section", ubad) == ["errors"] and sec("costs-util-comps-section", ubad) == ["errors"], f"usage sections: {e} -> the notice, never two empty tables")
un = next(d for d in tw if d["metadata"]["name"] == "costs-error-notice")["spec"]["widgetData"]
check(un["type"] == "error" and un["titleKey"] == "app.showback.tenant.util-error.title", "the usage notice is an error alert with its key")
# column order: the cost is the second column (it is what the page is about, and a phone shows two or three columns)
check([c["valueKey"] for c in next(d for d in tw if d["metadata"]["name"] == "costs-compositions")["spec"]["widgetData"]["columns"]][:2] == ["name", "cost"] and [c["valueKey"] for c in next(d for d in tw if d["metadata"]["name"] == "costs-items")["spec"]["widgetData"]["columns"]][:2] == ["metric", "cost"], "cost is the second column of the list and of the detail items")
check(uo["range"] == "7d" and uo["metrics"][0]["avg"] == 6.2 and uo["metrics"][0]["peak"] == 12 and uo["metrics"][0]["latest"] == 9 and uo["metrics"][0]["windows"] == 15, f"utilization filter keeps avg, peak, latest and windows as the API gave them ({uo['metrics']})")
check([c["name"] for c in uo["compositions"]] == ["shop", "c2"], "compositions are named from the ledger, by id when unknown")
check(jqf(UF, {**UT, "composition": "c2"})["compositions"][0]["composition"] == "c2" and len(jqf(UF, {**UT, "composition": "c2"})["compositions"]) == 1, "the detail view keeps its own composition's rows only")
check(jqf(UF, {**UT, "range": "zzz"})["range"] == "1d" and jqf(UF, {**UT, "utilization": {"items": []}, "byComposition": {"items": []}})["metrics"] == [], "an unknown range is a day; no data is an empty list")
check(jqf(UF, {**UT, "utilizationError": "boom"})["error"] == "boom", "a failed read is carried as an error")
wd, _ = resolve(tw, "costs-utilization", uo)
ur = [cells(x) for x in wd["dataSource"]]
check(len(ur) == 1 and [ur[0][k]["stringValue"] for k in ("metric", "unit", "windows")] == ["compute.cpu", "core", "15"] and [(ur[0][k]["type"], ur[0][k]["decimalValue"]) for k in ("avg", "peak", "latest")] == [("decimal", "6.20"), ("decimal", "12.00"), ("decimal", "9.00")], "tenant utilization table: the measures are decimal cells (the portal formats them in the person's language, as the costs), the rest text")
check(sorted(c["valueKey"] for c in next(d for d in tw if d["metadata"]["name"] == "costs-utilization")["spec"]["widgetData"]["columns"]) == sorted(ur[0]), "tenant utilization: every column has its cell")
wd, _ = resolve(tw, "costs-utilization-compositions", uo)
ucr = [cells(x) for x in wd["dataSource"]]
check([c["name"]["stringValue"] for c in ucr] == ["shop", "c2"] and ucr[0]["peak"]["decimalValue"] == "6.00", "composition utilization table")
check(sorted(c["valueKey"] for c in next(d for d in tw if d["metadata"]["name"] == "costs-utilization-compositions")["spec"]["widgetData"]["columns"]) == sorted(ucr[0]), "composition utilization: every column has its cell")
for n in ("costs-range", "costs-heading-utilization", "costs-heading-utilization-compositions", "costs-own-dates-wait"):
    resolve(tw, n, uo)
sel = next(d for d in tw if d["metadata"]["name"] == "costs-range")["spec"]["widgetData"]
check(sel["queryParam"] == "range" and [o["value"] for o in sel["options"]] == ["1h", "1d", "7d", "30d", "custom"] and "defaultValue" not in sel and sel["placeholder"] == "Last day", "the range Select is bound to ?range with the four presets plus own dates and no preset of its own: a missing range is the last day")
check("range" in next(d for d in tw if d["metadata"]["name"] == "page-costs")["metadata"]["annotations"]["krateo.io/filter-keys"], "the page root lists range among its filter keys")
sel_ids = [x["id"] for x in next(d for d in tw if d["metadata"]["name"] == "costs-filters")["spec"]["resourcesRefs"]["items"]]
check(sel_ids == ["month", "range", "dates"], "the filters row holds the month, the range and the date picker")
dp = next(d for d in tw if d["metadata"]["name"] == "costs-dates")
check(dp["kind"] == "RangePicker" and "queryParamFrom" not in dp["spec"]["widgetData"] and "queryParamTo" not in dp["spec"]["widgetData"], "the tenant date picker names no query parameter (it writes range=custom, from, to)")
resolve(tw, "costs-dates", uo)
check({"from", "to"} <= set(next(d for d in tw if d["metadata"]["name"] == "page-costs")["spec"]["keyExtras"]) and "from,to" in next(d for d in tw if d["metadata"]["name"] == "page-costs")["metadata"]["annotations"]["krateo.io/filter-keys"], "the page root declares from and to among its filter keys")
chart_yaml = open(os.path.join(L.CHART, "Chart.yaml")).read()
check(re.search(r'requires-frontend: ">= 1\.8\.(2[3-9]\d|[3-9]\d\d)"', chart_yaml) is not None and tuple(map(int, L.floor().split("."))) >= (1, 8, 231), "the chart's frontend and frontend-crds floors are 1.8.231 or later (RangePicker queryParamFrom / queryParamTo, and the translation keys of every widget)")

# the admin utilization tab
ura = next(d for d in on if d["kind"] == "RESTAction" and d["metadata"]["name"] == "showback-utilization-platform")
us = {s_["name"]: s_ for s_ in ura["spec"]["api"]}
check(ura["metadata"]["namespace"] == NS and all(s_["verb"] == "GET" for s_ in ura["spec"]["api"]) and us["utilization"].get("exportJwt") is True and us["byComposition"].get("exportJwt") is True and "endpointRef" not in us["namespaces"], "admin utilization RESTAction: GETs in the showback namespace, the two showback stages forward the admin's JWT, the namespace list is read as the person")
check(L.jq(us["utilization"]["path"], {"range": "30d"}) == "/v1/utilization?series=false&range=30d" and L.jq(us["utilization"]["path"], {"range": "30d", "tenant": "*"}) == "/v1/utilization?series=false&range=30d", "admin: no tenant, or the cleared Select's '*', reads every tenant")
check(L.jq(us["utilization"]["path"], {"range": "7d", "tenant": "a&b c"}) == "/v1/utilization?series=false&range=7d&tenant=a%26b%20c" and L.jq(us["byComposition"]["path"], {"range": "1h", "tenant": "acme"}) == "/v1/utilization?series=false&range=1h&by=composition&tenant=acme", "admin: a picked tenant is encoded and named once; by composition names it")
for name, tail in (("utilization", ""), ("byComposition", "&by=composition")):
    q = parse_qs(urlsplit(L.jq(us[name]["path"], {**FS, "range": "custom", "tenant": "acme"})).query, keep_blank_values=True)
    check(q["from"] == [FT["from"]] and q["to"] == [FT["to"]] and "range" not in q and q["tenant"] == ["acme"], f"admin {name} path: custom turns whole seconds into RFC 3339")
    q = parse_qs(urlsplit(L.jq(us[name]["path"], {**FS, "range": "1h", "tenant": "acme"})).query, keep_blank_values=True)
    check("from" not in q and q["range"] == ["1h"], f"admin {name} path: a preset ignores from/to")
q = parse_qs(urlsplit(L.jq(us["utilization"]["path"], {**FS, "range": "custom", "tenant": "*"})).query, keep_blank_values=True)
check("tenant" not in q and q["from"] == [FT["from"]], "admin: own dates with the cleared tenant Select reads every tenant")
check("tenant" not in parse_qs(urlsplit(L.jq(us["utilization"]["path"], {"range": "custom", "from": "1&tenant=x", "to": "2"})).query), "admin: a hostile from cannot name a tenant")
dpa = next(d for d in admin if d["metadata"]["name"] == "sba-util-dates")
check(dpa["kind"] == "RangePicker" and "queryParamFrom" not in dpa["spec"]["widgetData"] and "queryParamTo" not in dpa["spec"]["widgetData"], "the admin utilization date picker names no query parameter (it writes range=custom, from, to)")
resolve(admin, "sba-util-dates", {})
# the Costs tab's own names left in the address change nothing on the Utilization tab, and its dates are not in the way of a preset
check(L.jq(us["utilization"]["path"], {"dayFrom": "2026-12-03T00:00:00Z", "dayTo": "2026-12-05T23:59:59Z"}) == "/v1/utilization?series=false&range=1d" and L.jq(ua["utilization"], {"dayFrom": "2026-12-03T00:00:00Z", "dayTo": "2026-12-05T23:59:59Z", "range": "custom"}) == L.jq(ua["utilization"], {"range": "1d"}), "Utilization: the Costs tab's dayFrom/dayTo left in the address are not read (last day; custom without from/to is the last day)")
for nm, docs in (("costs-range", tw), ("sba-range", admin)):
    sel = next(d for d in docs if d["metadata"]["name"] == nm)["spec"]["widgetData"]
    check([o["value"] for o in sel["options"]] == ["1h", "1d", "7d", "30d", "custom"] and sel["options"][-1]["labelKey"] == "app.showback.common.own-dates" and sel["options"][-1]["label"] == "Own dates" and "defaultValue" not in sel, f"{nm}: option custom 'Own dates' with its key, no default of its own (last day stays the read default)")
AUF = ura["spec"]["filter"]
AU = {"range": "7d", "tenant": "",
      "utilization": {"items": [{"tenant": "acme", "feed": "compute", "metric": "compute.cpu", "unit": "core", "windows": 15, "avg": 6.2, "peak": 12, "latest": 9}, {"tenant": "globex", "feed": "compute", "metric": "compute.cpu", "unit": "core", "windows": 1, "avg": 1000, "peak": 1000, "latest": 1000}]},
      "byComposition": {"items": [{"tenant": "acme", "composition": "c1", "metric": "compute.cpu", "unit": "core", "windows": 2, "avg": 5.5, "peak": 6, "latest": 6}]},
      "namespaces": {"items": [{"metadata": {"name": "tenant-acme", "labels": {"krateo.io/tenant-user": "acme"}}}, {"metadata": {"name": "tenant-g", "labels": {"krateo.io/tenant-user": "globex"}}}]}}
auo = jqf(AUF, AU)
check(auo["tenants"] == ["acme", "globex"] and [m["tenant"] for m in auo["metrics"]] == ["acme", "globex"] and auo["compositions"] == [], "admin utilization: every tenant offered, every tenant's rows, no compositions until a tenant is picked")
auo2 = jqf(AUF, {**AU, "tenant": "acme"})

# A failed read is told, never drawn as an empty table: the tab whose read failed shows the notice INSTEAD of its table.
def ids(name, data):
    wd, _ = resolve(admin, name, data)
    return [i["resourceRefId"] for i in wd["items"]]
okd = jqf(af, ADMIN)
check(ids("page-showback-admin", okd) == ["header", "filters", "tabs"] and ids("sba-tab-tenants", okd) == ["table"] and ids("sba-tab-charges", okd) == ["table", "heading", "form"], "no failure: no notice, the tables as before")
for err, tab, want in (("overviewError", "tenants", ["errors"]), ("feedsError", "tenants", ["errors"]), ("unattributedError", "tenants", ["errors"]), ("pricelistsError", "prices", ["errors"]), ("metersError", "meters", ["errors"]),
                       ("chargesError", "charges", ["errors"]), ("namespacesError", "charges", ["errors"])):
    bad = jqf(af, {**ADMIN, err: "boom"})
    check(ids("page-showback-admin", bad) == ["header", "filters", "tabs"] and ids(f"sba-tab-{tab}", bad) == want, f"{err}: the notice only in the {tab} tab, instead of the table, and not at the top as well")
    others = [t for t in ("tenants", "prices", "meters") if t != tab]
    check(all(ids(f"sba-tab-{t}", bad) == ["table"] for t in others), f"{err}: the other tabs keep their tables")
check(ids("sba-tab-utilization", auo) == ["filters", "tenants", "heading", "compositions"] and ids("sba-tab-utilization", jqf(AUF, {**AU, "utilizationError": "boom"})) == ["filters", "errors"], "utilization tab: a failed read shows the notice, not two empty tables")
notice = next(d for d in admin if d["metadata"]["name"] == "sba-error-notice")["spec"]["widgetData"]
check(notice["type"] == "error" and notice["titleKey"] == "app.showback.admin.error.title" and notice["descriptionKey"] == "app.showback.admin.error.description", "the notice is an error alert with its keys")
check(auo2["compositions"][0]["composition"] == "c1" and auo2["compositions"][0]["peak"] == 6, "admin utilization: with a tenant picked, its compositions")
check(jqf(AUF, {**AU, "tenant": "*"})["tenant"] == "" and jqf(AUF, {**AU, "utilizationError": "forbidden"})["errors"] == ["forbidden"], "the cleared Select is all tenants; a failed read is an error, not an empty table")
wd, _ = resolve(admin, "sba-tenant", auo)
check([o["value"] for o in wd["options"]] == ["acme", "globex"], "the tenant Select offers the tenants")
wd, _ = resolve(admin, "sba-util-tenants", auo)
check([cells(x)["tenant"]["stringValue"] for x in wd["dataSource"]] == ["acme", "globex"], "admin utilization table: a row per tenant and metric")
check(sorted(c["valueKey"] for c in next(d for d in admin if d["metadata"]["name"] == "sba-util-tenants")["spec"]["widgetData"]["columns"]) == sorted(cells(wd["dataSource"][0])), "admin utilization: every column has its cell")
wd, _ = resolve(admin, "sba-util-compositions", auo2)
check(len(wd["dataSource"]) == 1 and sorted(c["valueKey"] for c in next(d for d in admin if d["metadata"]["name"] == "sba-util-compositions")["spec"]["widgetData"]["columns"]) == sorted(cells(wd["dataSource"][0])), "admin composition utilization table")
for n in ("sba-range", "sba-util-filters", "sba-tab-utilization", "sba-heading-util-compositions", "sba-own-dates-wait"):
    resolve(admin, n, auo)
atabs = next(d for d in admin if d["metadata"]["name"] == "sba-tabs")["spec"]["resourcesRefs"]["items"]
check(any(x["name"] == "sba-tab-utilization" for x in atabs), "the admin tabs reach the utilization tab")
# a line above the tables for own dates without dates: only for range=custom without from/to (it must not look like a result)
def waits(widgets, name, flt, base, extra):
    wd, _ = resolve(widgets, name, jqf(flt, {**base, **extra}))
    return any(i["resourceRefId"] == "wait" for i in wd["items"])
for what, widgets, secs, flt, base in (("tenant", tw, ("costs-util-section", "costs-util-comps-section"), UF, UT), ("admin", admin, ("sba-tab-utilization",), AUF, AU)):
    for sec in secs:
        check(waits(widgets, sec, flt, base, {"range": "custom"}), f"{what} {sec}: own dates without dates show the line 'pick the dates; until then the last day is shown'")
        check(not waits(widgets, sec, flt, base, {"range": "custom", "from": "1764547200"}), f"{what} {sec}: a lone from is not 'no dates': the API refuses it and the page shows why, no waiting line")
        check(not waits(widgets, sec, flt, base, {"range": "custom", **FS}), f"{what} {sec}: own dates with both dates: no line")
        check(not any(waits(widgets, sec, flt, base, {"range": r}) for r in ("1h", "1d", "7d", "30d", "")), f"{what} {sec}: a preset (or none): no line")
        check(not waits(widgets, sec, flt, base, {"range": "7d", **FS}), f"{what} {sec}: switching back to a preset with dates still in the address: no line")

# ONE preset per page (frontend <= 1.8.234 freezes the tab with two, see README)
for label, group in (("Costs", tw), ("Showback admin", admin)):
    p_ = L.presets(group)
    check(len(p_) <= 1, f"{label}: at most one URL-bound Select with a preset ({p_})")
check(L.presets([d for d in tw if d["metadata"]["name"] == "costs-month"]) == ["costs-month"] and L.presets([d for d in admin if d["metadata"]["name"] == "sba-month"]) == ["sba-month"], "the month Select is the one preset of each page")
ctl = copy.deepcopy(next(d for d in tw if d["metadata"]["name"] == "costs-range"))
ctl["spec"]["widgetData"]["defaultValue"] = "1d"
check(len(L.presets(tw + [ctl]) ) == 2 and len(L.presets([d for d in tw if d["metadata"]["name"] != "costs-range"] + [ctl])) == 2, "PLANTED CONTROL: a second Select with a preset on the Costs page is counted")
ctl2 = copy.deepcopy(next(d for d in admin if d["metadata"]["name"] == "sba-tenant"))
ctl2["spec"]["widgetDataTemplate"] = [{"forPath": "defaultValue", "expression": "${ .x }"}]
check(len(L.presets(admin + [ctl2])) == 2, "PLANTED CONTROL: a preset written by a template is counted too")
# the RESTAction reads a missing range as a day
check(L.jq(ua["utilization"], {}) == "/v1/utilization?tenant=acme&series=false&range=1d", "no range parameter: the tenant utilization reads one day")
check(L.jq(us["utilization"]["path"], {}) == "/v1/utilization?series=false&range=1d", "no range parameter: the admin utilization reads one day")
check(L.jq(ua["utilization"], {"range": "*"}) == "/v1/utilization?tenant=acme&series=false&range=1d" and L.jq(us["utilization"]["path"], {"range": "*"}) == "/v1/utilization?series=false&range=1d", "a cleared range (*): both pages read one day")
check(jqf(UF, {k: v for k, v in UT.items() if k != "range"})["range"] == "1d" and jqf(AUF, {k: v for k, v in AU.items() if k != "range"})["range"] == "1d", "no range parameter: both pages report the range as 1d")

# the Kyverno background controller can create what the policy generates
kr = next(d for d in on if d["kind"] == "ClusterRole" and d["metadata"]["name"] == "showback-kyverno-background")
kinds = {x for rule in kr["rules"] for x in rule["resources"]}
need = {d["kind"].lower() + ("es" if d["kind"].lower().endswith("x") else "s") for d in tw}
need = {"progresses" if k == "progresss" else k for k in need}
for n in ("showback-kyverno-background", "showback-kyverno-charges"):
    check({"apiGroups": [""], "resources": ["namespaces"], "verbs": ["get"]} in next(d for d in every if d["kind"] == "ClusterRole" and d["metadata"]["name"] == n)["rules"], f"{n}: get on namespaces, nothing else of them")
check(need <= kinds, f"the Kyverno background grant covers every widget kind of the tenant page (missing {sorted(need - kinds)})")

print()
if fails:
    print(f"{len(fails)} FAILED")
    sys.exit(1)
print("all checks passed")
