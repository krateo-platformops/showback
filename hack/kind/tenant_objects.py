"""Helpers of hack/kind/tenant-policy-budget-e2e.sh (run with python3 -I).

  expected  RENDERED.yaml NS USER   the objects the chart's GeneratingPolicies generate for one tenant namespace, one
                                    `Kind.group<TAB>name<TAB>namespace` per line (templates read as Kyverno reads them)
  missing   RENDERED.yaml USERS.tsv LIVE.json
                                    expected objects (for every `NS<TAB>USER` of USERS.tsv) that LIVE.json (kubectl get -A -o json)
                                    does not hold: prints the count, then up to 10 of them on stderr
  kinds     RENDERED.yaml           the Kind.group of every generated object, comma separated, for kubectl get
  normalize NS... < LIVE.json       the live objects of those namespaces without what differs by run (uid, timestamps,
                                    resourceVersion, managedFields, the trigger and policy labels Kyverno adds), as sorted YAML
"""
import json, os, re, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(os.path.dirname(HERE), "portal"))
import yaml  # noqa: E402
import portal_lib as L  # noqa: E402


# Added on purpose after the release the e2e compares with (the utilization range of the tenant Costs page). Only what was added is removed before
# the comparison, from both sides: the objects themselves, and, in the three objects that list them, only the entries that name them. Every other
# object, entry, verb, resource and apiGroup (the tenant Role's included) is still compared field for field.
ADDED = {"showback-tenant-utilization", "costs-range", "costs-heading-utilization", "costs-heading-utilization-compositions", "costs-utilization",
         "costs-utilization-compositions"}
ADDED_IDS = {"range"}  # the ids and keys the added entries carry in the page's lists


def _strip_plan(s):
    """The page root's plan is a jq string; remove the parts of it that list the added widgets, and collapse whitespace."""
    s = re.sub(r"def util: \[.*?\];\s*", "", s, flags=re.S)
    s = re.sub(r',\s*\{ id: "util-comps-heading"[^}]*\},\s*\{ id: "util-comps"[^}]*\}', "", s)
    s = re.sub(r"\s*\+ util end;", " end;", s)
    return re.sub(r"\s+", " ", s).strip()


def _strip_added(o):
    if isinstance(o, str):
        return _strip_plan(o)
    if isinstance(o, list):
        return [_strip_added(x) for x in o]
    if isinstance(o, dict):
        return {k: _strip_added(v) for k, v in o.items()}
    return o


def _names(x):
    return json.dumps(x)


def remove_added(i):
    """Remove from one live object only what the added widgets contribute."""
    m = i["metadata"]
    if i["kind"] == "Role" and m["name"] == "showback-costs-reader":
        rules = []
        for r in i.get("rules", []):
            if "resourceNames" in r:
                keep = [n for n in r["resourceNames"] if n not in ADDED]
                if not keep:
                    continue
                r = {**r, "resourceNames": keep}
            rules.append(r)
        i["rules"] = rules
    if i["kind"] == "Flex" and m["name"] in ("page-costs", "costs-filters"):
        sp = i.setdefault("spec", {})
        ann = m.get("annotations", {})
        if "krateo.io/filter-keys" in ann:
            ann["krateo.io/filter-keys"] = ",".join(k for k in ann["krateo.io/filter-keys"].split(",") if k not in ADDED_IDS)
        if "keyExtras" in sp:
            sp["keyExtras"] = [k for k in sp["keyExtras"] if k not in ADDED_IDS]
        wd = sp.get("widgetData", {})
        if "items" in wd:
            wd["items"] = [x for x in wd["items"] if not (isinstance(x, dict) and x.get("resourceRefId") in ADDED_IDS)]
        rr = sp.get("resourcesRefs", {})
        if "items" in rr:
            rr["items"] = [x for x in rr["items"] if x.get("name") not in ADDED]
        for k in ("widgetDataTemplate", "resourcesRefsTemplate"):
            if k in sp:
                sp[k] = _strip_added(sp[k])


def policies(path):
    return [d for d in yaml.safe_load_all(open(path)) if d and d.get("kind") == "GeneratingPolicy"]


def shape(path):
    """(Kind.group, name) of every object one tenant gets: the same for every namespace, so read the templates once."""
    out = set()
    for p in policies(path):
        if "template" in p["spec"]["generate"][0]:
            docs = L.template_objects(p, "ns", "user")
        else:  # showback-tenant-restaction: one RESTAction written as a CEL literal
            docs = [{"apiVersion": "templates.krateo.io/v1", "kind": "RESTAction", "metadata": {"name": "showback-tenant", "namespace": "ns"}}]
        for d in docs:
            assert d["metadata"]["namespace"] == "ns", f'{d["kind"]}/{d["metadata"]["name"]} is not in the tenant namespace'
            group = d["apiVersion"].split("/")[0] if "/" in d["apiVersion"] else ""
            out.add((f'{d["kind"]}.{group}'.rstrip("."), d["metadata"]["name"]))
    return out


def expected(path, ns, user):
    return {(k, n, ns) for k, n in shape(path)}


def main():
    cmd = sys.argv[1]
    if cmd == "expected":
        for k, n, ns in sorted(expected(sys.argv[2], sys.argv[3], sys.argv[4])):
            print(f"{k}\t{n}\t{ns}")
    elif cmd == "kinds":
        print(",".join(sorted({k for k, _ in shape(sys.argv[2])})))
    elif cmd == "missing":
        have = set()
        for i in json.load(open(sys.argv[4]))["items"]:
            g = i["apiVersion"].split("/")[0] if "/" in i["apiVersion"] else ""
            have.add((f'{i["kind"]}.{g}'.rstrip("."), i["metadata"]["name"], i["metadata"].get("namespace", "")))
        miss, sh = [], shape(sys.argv[2])
        for line in open(sys.argv[3]):
            ns = line.split()[0]
            miss += sorted((k, n, ns) for k, n in sh if (k, n, ns) not in have)
        print(len(miss))
        for m in miss[:10]:
            print("missing", *m, file=sys.stderr)
    elif cmd == "normalize":
        want = set(sys.argv[2:])
        items = [i for i in json.load(sys.stdin)["items"] if i["metadata"].get("namespace") in want and i["metadata"]["name"] not in ADDED]
        for i in items:
            m = i["metadata"]
            for f in ("uid", "resourceVersion", "creationTimestamp", "managedFields", "generation", "selfLink"):
                m.pop(f, None)
            m["labels"] = {k: v for k, v in m.get("labels", {}).items() if not k.startswith("generate.kyverno.io/")}
            if not m["labels"]:
                m.pop("labels")
            i.pop("status", None)
            # Added on purpose after the release the e2e compares with (translation keys of the nav entry): not a difference to catch.
            for k in ("krateo.io/nav-group-key", "krateo.io/nav-label-key"):
                m.get("annotations", {}).pop(k, None)
        for i in items:
            remove_added(i)
        items.sort(key=lambda i: (i["metadata"]["namespace"], i["kind"], i["metadata"]["name"]))
        print(yaml.safe_dump(items, sort_keys=True))
    else:
        raise SystemExit(__doc__)


main()
