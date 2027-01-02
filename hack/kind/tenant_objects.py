"""Helpers of hack/kind/tenant-policy-budget-e2e.sh (run with python3 -I).

  expected  RENDERED.yaml NS USER   the objects the chart's GeneratingPolicies generate for one tenant namespace, one
                                    `Kind.group<TAB>name<TAB>namespace` per line (templates read as Kyverno reads them)
  missing   RENDERED.yaml USERS.tsv LIVE.json
                                    expected objects (for every `NS<TAB>USER` of USERS.tsv) that LIVE.json (kubectl get -A -o json)
                                    does not hold: prints the count, then up to 10 of them on stderr
  kinds     RENDERED.yaml           the Kind.group of every generated object, comma separated, for kubectl get
  objects   RENDERED.yaml NS USER [NS USER]...
                                    what the chart's policies declare for those tenants, expanded offline from the policies' own text
                                    (generate templates as Kyverno renders them, the RESTAction literal evaluated), as a JSON List
  writes    METRICS.txt G/R,G/R...  the creates, updates and patches of those group/resources so far, from the API server's metrics
  managers  LIVE.json USERS.tsv     the field managers on the objects of those namespaces, comma separated (kubectl get --show-managed-fields)
  rename    LIST.json OLD=NEW...    the objects of the namespaces OLD with every string equal to OLD replaced by NEW
  compare   EXPECTED.json LIVE.json NS...
                                    the objects of those namespaces in both lists, without what differs by run (uid, timestamps,
                                    resourceVersion, managedFields, the trigger and policy labels Kyverno adds), field for field:
                                    prints a unified diff and exits 1 when they differ. No object, field or rule is excluded by name.
"""
import copy, difflib, json, os, re, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(os.path.dirname(HERE), "portal"))
import yaml  # noqa: E402
import portal_lib as L  # noqa: E402


def policies(path):
    return [d for d in yaml.safe_load_all(open(path)) if d and d.get("kind") == "GeneratingPolicy"]


def shape(path):
    """(Kind.group, name) of every object one tenant gets: the same for every namespace, so read the policies once."""
    out = set()
    for p in policies(path):
        if "json.unmarshal" in json.dumps(p["spec"]):
            # The last release's policies (the negative control) build the page by parsing a JSON string in CEL: not expandable offline. Only
            # the RESTAction they write is known by name; the control needs no more.
            docs = [{"apiVersion": "templates.krateo.io/v1", "kind": "RESTAction", "metadata": {"name": "showback-tenant", "namespace": "ns"}}] \
                if "RESTAction" in json.dumps(p["spec"]) else []
        else:
            docs = L.policy_objects(p, "ns", "user")
        for d in docs:
            assert d["metadata"]["namespace"] == "ns", f'{d["kind"]}/{d["metadata"]["name"]} is not in the tenant namespace'
            group = d["apiVersion"].split("/")[0] if "/" in d["apiVersion"] else ""
            out.add((f'{d["kind"]}.{group}'.rstrip("."), d["metadata"]["name"]))
    return out


def declared(path, tenants):
    """Every object the policies declare for the (namespace, user) pairs."""
    return [d for ns, user in tenants for p in policies(path) for d in L.policy_objects(p, ns, user)]


def normalized(items, want):
    """The objects of the namespaces in want, without what differs by run, sorted."""
    items = [copy.deepcopy(i) for i in items if i["metadata"].get("namespace") in want]
    for i in items:
        m = i["metadata"]
        for f in ("uid", "resourceVersion", "creationTimestamp", "managedFields", "generation", "selfLink"):
            m.pop(f, None)
        # What Kyverno itself sets on everything it generates: its generate.* labels, and app.kubernetes.io/managed-by=kyverno, which REPLACES
        # the chart's own managed-by=Helm of the template (the only label whose value the carrier changes).
        m["labels"] = {k: v for k, v in m.get("labels", {}).items()
                       if not k.startswith("generate.kyverno.io/") and k != "app.kubernetes.io/managed-by"}
        if not m["labels"]:
            m.pop("labels")
        i.pop("status", None)
    items.sort(key=lambda i: (i["metadata"]["namespace"], i["kind"], i["metadata"]["name"]))
    return yaml.safe_dump(items, sort_keys=True)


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
    elif cmd == "writes":
        want, total = set(sys.argv[3].split(",")), 0.0
        for line in open(sys.argv[2]):
            if line.startswith("apiserver_request_total{"):
                labels = dict(re.findall(r'(\w+)="([^"]*)"', line))
                if f'{labels["group"]}/{labels["resource"]}' in want and labels["verb"] in ("POST", "PUT", "PATCH", "APPLY") and not labels["subresource"] and not labels["dry_run"]:
                    total += float(line.rsplit(None, 1)[1])
        print(int(total))
    elif cmd == "managers":
        tenants = {line.split()[0] for line in open(sys.argv[3])}
        print(",".join(sorted({f.get("manager", "?") for i in json.load(open(sys.argv[2]))["items"] if i["metadata"].get("namespace") in tenants
                               for f in i["metadata"].get("managedFields") or [{}]})))
    elif cmd == "objects":
        pairs = sys.argv[3:]
        print(json.dumps({"apiVersion": "v1", "kind": "List", "items": declared(sys.argv[2], list(zip(pairs[::2], pairs[1::2])))}))
    elif cmd == "rename":  # rename LIST.json OLD=NEW...: the objects of the OLD namespaces, as if they had been created in NEW
        ren = dict(a.split("=", 1) for a in sys.argv[3:])
        def sub(v):
            if isinstance(v, str):
                return ren.get(v, v)
            if isinstance(v, list):
                return [sub(x) for x in v]
            if isinstance(v, dict):
                return {k: sub(x) for k, x in v.items()}
            return v
        items = [sub(i) for i in json.load(open(sys.argv[2]))["items"] if i["metadata"].get("namespace") in ren]
        print(json.dumps({"apiVersion": "v1", "kind": "List", "items": items}))
    elif cmd == "compare":
        want = set(sys.argv[4:])
        ia, ib = (json.load(open(f))["items"] for f in sys.argv[2:4])
        a, b = normalized(ia, want), normalized(ib, want)
        if a == b:
            print(len([i for i in ia if i["metadata"].get("namespace") in want]))
            return
        sys.stdout.writelines(list(difflib.unified_diff(a.splitlines(True), b.splitlines(True), "declared", "live"))[:120])
        sys.exit(1)
    else:
        raise SystemExit(__doc__)


main()
