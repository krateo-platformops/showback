#!/usr/bin/env python3
"""Every object a portal page reads is readable by the Role of that page.

For every page root (a Flex that carries krateo.io/nav-path) of every page the chart renders, in the showback namespace and in a tenant
namespace (the objects a GeneratingPolicy generates, expanded as Kyverno does), walk everything the page can reach and check it against
the rules of the namespaced Role that lets the signed-in person open that page, resourceNames included:
  - the widgets named in resourcesRefs.items (static references);
  - the widgets named inside a resourcesRefsTemplate iterator: every `resource: "<plural>", name: "<name>"` the expression can emit, in every
    branch (a state the page is not in today is still one it will be in tomorrow);
  - the RESTAction a widget reads through apiRef (verb get on restactions).
A reference to an object the chart does not render is a failure too (a page that names a widget nobody created).
Two planted controls: the same walk against a Role that lacks one name must report it, and against an object nobody renders must report it.

Requires: helm, python3 with PyYAML.   Renders the chart with every page on.
"""
import copy, os, re, shutil, sys, tempfile
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import portal_lib as L

fails = []


def check(cond, msg):
    print(("PASS  " if cond else "FAIL  ") + msg)
    if not cond:
        fails.append(msg)


tmp = tempfile.mkdtemp()
try:
    docs = L.render(tmp, "--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "compositionShowback.enabled=true",
                    "--set", "portal.composition.enabled=true")
finally:
    shutil.rmtree(tmp)

# What the GeneratingPolicies generate in a tenant namespace.
GENERATED = ("showback-tenant-page", "showback-tenant-page-access", "showback-tenant-costs", "showback-tenant-costs-page", "showback-tenant-costs-access", "showback-tenant-restaction")
generated = []
for name in GENERATED:
    pol = next((d for d in docs if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == name), None)
    check(pol is not None, f"the GeneratingPolicy {name} is rendered")
    if pol:
        generated += L.policy_objects(pol, "acme", "acme")

universe = [d for d in docs if d["kind"] in ("Role", "RoleBinding") or d["apiVersion"].startswith((L.GROUP, "templates.krateo.io"))] + generated
PLURAL = {"Flex": "flexes", "Progress": "progresses", "Tabs": "tabs"}
plural = lambda kind: PLURAL.get(kind, kind.lower() + "s")
group_of = lambda api: api.split("/")[0] if "/" in api else ""
ns_of = lambda d: d["metadata"].get("namespace", "")
index = {(ns_of(d), plural(d["kind"]), d["metadata"]["name"]): d for d in universe if d["apiVersion"].startswith((L.GROUP, "templates.krateo.io"))}

TUPLE = re.compile(r'resource:\s*"(\w+)",\s*name:\s*"([\w-]+)"')


def refs(w):
    """(apiGroup, resource, name, namespace) the widget w can cause the frontend to read with GET."""
    ns = ns_of(w)
    out = set()
    for r in (w["spec"].get("resourcesRefs") or {}).get("items") or []:
        if r.get("verb", "GET").upper() == "GET":
            out.add((group_of(r["apiVersion"]), r["resource"], r["name"], r.get("namespace", ns)))
    for t in w["spec"].get("resourcesRefsTemplate") or []:
        text = t.get("iterator", "")
        found = TUPLE.findall(text)
        # a template that names no widget literally would be invisible to this walk: refuse it rather than pass it
        check(bool(found) or "${" not in text or "resource:" not in text, f"{w['metadata']['name']}: the resourcesRefsTemplate iterator names its widgets literally")
        for res, name in found:
            out.add((L.GROUP, res, name, ns))
    ar = w["spec"].get("apiRef")
    if ar:
        out.add(("templates.krateo.io", "restactions", ar["name"], ar.get("namespace", ns)))
    return out


def closure(root):
    seen, todo, missing = {}, [(L.GROUP, plural(root["kind"]), root["metadata"]["name"], ns_of(root))], []
    while todo:
        ref = todo.pop()
        if ref in seen:
            continue
        doc = index.get((ref[3], ref[1], ref[2]))
        seen[ref] = doc
        if doc is None:
            missing.append(ref)
            continue
        if doc["apiVersion"].startswith(L.GROUP):
            todo += sorted(refs(doc))
    return seen, missing


def allowed(rules, ref):
    group, res, name, _ = ref
    return any(group in (r.get("apiGroups") or []) and res in (r.get("resources") or []) and "get" in (r.get("verbs") or [])
               and (not r.get("resourceNames") or name in r["resourceNames"]) for r in rules)


def reader_roles(root):
    """The Roles of the root's namespace that grant get on the root and are bound to a subject."""
    ns = ns_of(root)
    bound = {(rb["roleRef"]["name"]) for rb in universe if rb["kind"] == "RoleBinding" and ns_of(rb) == ns and rb["roleRef"]["kind"] == "Role" and rb.get("subjects")}
    return [d for d in universe if d["kind"] == "Role" and ns_of(d) == ns and d["metadata"]["name"] in bound
            and allowed(d["rules"], (L.GROUP, plural(root["kind"]), root["metadata"]["name"], ns))]


roots = [d for d in universe if d["apiVersion"].startswith(L.GROUP) and "krateo.io/nav-path" in (d["metadata"].get("annotations") or {})]
check(len(roots) == 4, f"four page roots: Cost showback and Showback (showback namespace), Cost showback and Costs (a tenant namespace): got {sorted((ns_of(r), r['metadata']['name']) for r in roots)}")
for root in roots:
    label = f"{ns_of(root)}/{root['metadata']['name']}"
    roles = reader_roles(root)
    check(len(roles) == 1, f"{label}: exactly one bound Role lets the signed-in person open the page ({[r['metadata']['name'] for r in roles]})")
    if not roles:
        continue
    seen, missing = closure(root)
    check(not missing, f"{label}: every object the page names is rendered ({missing})")
    unread = sorted(r for r, d in seen.items() if d is not None and not allowed(roles[0]["rules"], r))
    check(not unread, f"{label}: all {len(seen)} reachable objects are readable by Role {roles[0]['metadata']['name']}" + (f"; NOT readable: {unread}" if unread else ""))
    # nothing the Role grants by name is dead weight that would hide a rename: every named object is rendered
    named = {(r["apiGroups"][0], res, n, ns_of(root)) for r in roles[0]["rules"] for res in r["resources"] for n in r.get("resourceNames", [])}
    stale = sorted(n for n in named if index.get((n[3], n[1], n[2])) is None)
    check(not stale, f"{label}: every object the Role names exists" + (f" (names nothing: {stale})" if stale else ""))

# every widget rendered in a namespace is reachable from a root of that namespace (an orphan is a widget nobody can open)
reached = set()
for root in roots:
    reached |= {(ref[3], ref[1], ref[2]) for ref in closure(root)[0]}
orph = sorted(k for k, d in index.items() if d["apiVersion"].startswith(L.GROUP) and k not in reached)
check(not orph, f"no widget is rendered that no page reaches ({orph})")

# PLANTED CONTROLS
ctl_root = next(r for r in roots if r["metadata"]["name"] == "page-showback" and ns_of(r) == "krateo-showback")
ctl_role = copy.deepcopy(reader_roles(ctl_root)[0])
for r in ctl_role["rules"]:
    if "alerts" in r["resources"]:
        r["resourceNames"] = ["some-other-widget"]  # (an empty list would mean every name)
seen, _ = closure(ctl_root)
check(any(not allowed(ctl_role["rules"], ref) for ref in seen) and [ref[2] for ref in seen if not allowed(ctl_role["rules"], ref)] == ["showback-no-price"],
      "PLANTED CONTROL: a Role without the Alert's name is reported, and only that name")
ctl_role = copy.deepcopy(reader_roles(ctl_root)[0])
for r in ctl_role["rules"]:
    if "alerts" in r["resources"]:
        r["verbs"] = ["list"]
check(any(not allowed(ctl_role["rules"], ref) for ref in seen), "PLANTED CONTROL: a Role that lists but does not get the Alert is reported")
saved = dict(index)
index.pop(("krateo-showback", "alerts", "showback-no-price"))
_, missing = closure(ctl_root)
index.update(saved)
check(missing == [(L.GROUP, "alerts", "showback-no-price", "krateo-showback")], "PLANTED CONTROL: a reference to an object nobody renders is reported")

# PLANTED CONTROL on the tenant Costs page: the Role without its alerts rule must be reported, and only the Alert the page uses
costs_root = next(r for r in roots if r["metadata"]["name"] == "page-costs")
costs_role = copy.deepcopy(reader_roles(costs_root)[0])
costs_role["rules"] = [r for r in costs_role["rules"] if "alerts" not in r["resources"]]
costs_seen, _ = closure(costs_root)
check([ref[2] for ref in costs_seen if costs_seen[ref] is not None and not allowed(costs_role["rules"], ref)] and {ref[2] for ref in costs_seen if costs_seen[ref] is not None and not allowed(costs_role["rules"], ref)} == {"costs-error-notice", "costs-tags-error", "costs-tags-limit", "costs-tags-narrow"},
      "PLANTED CONTROL: the tenant Costs Role without its alerts rule is reported, and only its four alerts")

print(f"\n{len(fails)} failure(s)")
sys.exit(1 if fails else 0)
