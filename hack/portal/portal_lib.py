"""Shared by test-portal.py and render-fixtures.py: render the chart, load the frontend CRD schemas at the floor,
and resolve a rendered widget the way snowplow does (apply each widgetDataTemplate expression with jq over the
RESTAction's output, write the result at its forPath)."""
import copy, glob, json, os, re, shutil, subprocess, sys, tempfile
import yaml

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CHART = os.path.join(ROOT, "helm", "showback")
GROUP = "widgets.templates.krateo.io"
KYVERNO = [a for k in ("GeneratingPolicy", "ValidatingPolicy", "MutatingPolicy") for a in ("--api-versions", "policies.kyverno.io/v1/" + k)]


def run(*a, inp=None, check=True):
    r = subprocess.run(list(a), capture_output=True, text=True, input=inp)
    if check and r.returncode != 0:
        sys.stderr.write(r.stderr)
        raise SystemExit(f"command failed: {' '.join(a[:3])}")
    return r


def floor():
    """The version in Chart.yaml's krateo.io/requires-frontend-crd (">= X.Y.Z"): the CRDs the page is checked against."""
    m = re.search(r'krateo\.io/requires-frontend-crd:\s*"?>=\s*(\d+\.\d+\.\d+)', open(os.path.join(CHART, "Chart.yaml")).read())
    if not m:
        raise SystemExit("Chart.yaml declares no krateo.io/requires-frontend-crd floor")
    return m.group(1)


def render(tmp, *extra):
    """helm template of a copy of the chart with the CHART_VERSION placeholder stamped (as CI does)."""
    c = os.path.join(tmp, "chart")
    if not os.path.isdir(c):
        shutil.copytree(CHART, c)
        for f in ("Chart.yaml", "values.yaml"):
            p = os.path.join(c, f)
            text = open(p).read()
            open(p, "w").write(text.replace("CHART_VERSION", "0.0.0"))
    out = run("helm", "template", "t", c, "-n", "krateo-system", "--set", "clickhouse.address=clickhouse.example.test:9000", *KYVERNO, *extra).stdout
    return [d for d in yaml.safe_load_all(out) if d]


def crd_schemas(tmp, version):
    """{(kind, apiVersion): openAPIV3Schema} of the widget CRDs of frontend-crds <version>. FRONTEND_CRDS_DIR, if set, is an
    already unpacked frontend-crds chart of that version (offline runs); otherwise it is pulled anonymously from the registry."""
    d = os.environ.get("FRONTEND_CRDS_DIR")
    if not d:
        run("helm", "pull", "oci://ghcr.io/krateo-platformops/charts/frontend-crds", "--version", version, "--untar", "-d", os.path.join(tmp, "crds"))
        d = os.path.join(tmp, "crds", "frontend-crds")
    out = {}
    for doc in yaml.safe_load_all(run("helm", "template", "f", d).stdout):
        if doc and doc.get("kind") == "CustomResourceDefinition" and doc["spec"]["group"] == GROUP:
            for v in doc["spec"]["versions"]:
                if v.get("served"):
                    out[(doc["spec"]["names"]["kind"], v["name"])] = v["schema"]["openAPIV3Schema"]
    return out


def strict(schema):
    """Unknown keys are errors wherever the CRD declares properties and does not preserve unknown fields (the apiserver prunes
    them and snowplow rejects them)."""
    if isinstance(schema, dict):
        s = dict(schema)
        if s.pop("x-kubernetes-int-or-string", False):
            # the apiserver's int-or-string: an integer or a string, never a JSON number with a fraction. jsonschema does not know the
            # extension, so without this a fractional number validates against a field that declares no type at all.
            s["anyOf"] = [{"type": "integer"}, {"type": "string"}]
        if s.get("type") == "object" and "properties" in s and not s.get("x-kubernetes-preserve-unknown-fields"):
            s.setdefault("additionalProperties", False)
        if "properties" in s:
            s["properties"] = {k: strict(v) for k, v in s["properties"].items()}
        if "items" in s:
            s["items"] = strict(s["items"])
        if isinstance(s.get("additionalProperties"), dict):
            s["additionalProperties"] = strict(s["additionalProperties"])
        return s
    return schema


def validate(widget, schemas):
    """Error strings of one widget against its CRD's spec schema ([] = valid)."""
    import jsonschema
    key = (widget["kind"], widget["apiVersion"].split("/")[1])
    if key not in schemas:
        return [f"no CRD for {key}"]
    spec_schema = strict(schemas[key]["properties"]["spec"])
    v = jsonschema.Draft7Validator(spec_schema)
    return [f"{'/'.join(map(str, e.absolute_path))}: {e.message}" for e in v.iter_errors(widget["spec"])]


def jq(expr, data):
    """Evaluate a `${ ... }` expression over data, as snowplow does."""
    m = re.fullmatch(r"\$\{(.*)\}", expr.strip(), re.S)
    body = m.group(1) if m else expr
    return json.loads(run("jq", "-c", body, inp=json.dumps(data)).stdout)


def resolve(widget, restaction_out):
    """The widget as the frontend receives it: widgetData with each widgetDataTemplate result written at its forPath."""
    spec = widget["spec"]
    wd = copy.deepcopy(spec.get("widgetData", {}))
    for t in spec.get("widgetDataTemplate", []) or []:
        wd[t["forPath"]] = jq(t["expression"], restaction_out)
    refs = list(spec.get("resourcesRefs", {}).get("items", []))
    for t in spec.get("resourcesRefsTemplate", []) or []:
        for it in jq(t["iterator"], restaction_out):
            r = {k: (jq(v, it) if isinstance(v, str) and v.startswith("${") else v) for k, v in t["template"].items()}
            refs.append(r)
    return wd, refs


def tenant_filter(docs):
    """The jq filter of the generated showback-tenant RESTAction (the dyn('...') text in the generating policy)."""
    gp = next(d for d in docs if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == "showback-tenant-restaction")
    expr = next(v["expression"] for v in gp["spec"]["variables"] if v["name"] == "restaction")
    return re.search(r"\"filter\": dyn\('(.*?)'\)", expr, re.S).group(1)


def tenant_out(docs, daily_items, month, error=None):
    """What showback-tenant returns for a month: the filter run over the stage output."""
    return json.loads(run("jq", "-c", tenant_filter(docs), inp=json.dumps({"month": month, "showback": {"items": daily_items}, "showbackError": error})).stdout)


def template_objects(policy, ns, user, blocked=False):
    """The objects a GeneratingPolicy generates for one tenant, from its generate[].template (interpolate: cel), as Kyverno
    renders it (pkg/cel/policies/gpol/template): `\\((` is a literal `((`, `((expr))` is replaced by the value of expr. Only the two
    expressions the chart uses are known; any other placeholder is a failure, never a silent pass.
    A policy has one cel template and, for the Role and RoleBinding of the tenant's user, one `generator.Apply(object.metadata.name,
    variables.X)` entry; the result is the union of its entries, as Kyverno generates them. `blocked` is the namespace carrying
    identity.krateo.io/access=none."""
    gen = policy["spec"]["generate"]
    assert "template" in gen[0] and gen[0]["template"]["interpolate"] == "cel", "the policy generates the page through a cel template"
    assert all("template" not in g for g in gen[1:]) and len(gen) <= 2, "after the template, at most one expression entry"
    values = {"object.metadata.name": ns, "variables.tenant": user}

    def scan(s):
        out, i = [], 0
        while i < len(s):
            if s.startswith("\\((", i):
                out.append("(("); i += 3
            elif s.startswith("((", i):
                j = s.index("))", i)
                out.append(values[s[i + 2:j].strip()]); i = j + 2
            else:
                out.append(s[i]); i += 1
        return "".join(out)

    def walk(v):
        if isinstance(v, dict):
            for k in v:
                assert "((" not in k, f"a placeholder in the key {k!r} (not supported by Kyverno)"
            return {k: walk(x) for k, x in v.items()}
        if isinstance(v, list):
            return [walk(x) for x in v]
        return scan(v) if isinstance(v, str) else v

    out = [walk(d) for d in yaml.safe_load_all(gen[0]["template"]["value"]) if d]
    for g in gen[1:]:
        out += _expression_objects(policy, g, ns, user, blocked)
    return out


def _cel_value(src, ns, tenant, path=None, blocked=False, former=False):
    """Evaluate the small CEL subset the showback-tenant-restaction policy is written in: map and list literals, single- and double-quoted
    strings, true/false, dyn(...), `'a' + variables.tenant + 'b'`, string(object.metadata.name), variables.tenant, variables.path, and
    `variables.blocked ? A : B`, `variables.isTenant ? (variables.blocked ? A : B) : (variables.leftover ? A : [])`. With `former` the namespace has lost its tenant label and
    still has the policy's Role; otherwise it is a tenant's.
    Anything else is a failure, never a silent pass."""
    pos = 0
    n = len(src)
    ESC = {"\\": "\\", "'": "'", '"': '"', "n": "\n", "t": "\t", "u": None}

    def ws():
        nonlocal pos
        while pos < n and src[pos] in " \t\r\n":
            pos += 1

    def string():
        nonlocal pos
        q = src[pos]; pos += 1; out = []
        while src[pos] != q:
            if src[pos] == "\\":
                assert src[pos + 1] in ESC, f"CEL escape \\{src[pos + 1]} is not supported"
                if src[pos + 1] == "u":
                    out.append(chr(int(src[pos + 2:pos + 6], 16))); pos += 6
                else:
                    out.append(ESC[src[pos + 1]]); pos += 2
            else:
                out.append(src[pos]); pos += 1
        pos += 1
        return "".join(out)

    def atom():
        nonlocal pos
        ws()
        c = src[pos]
        if c in "'\"":
            return string()
        if c == "(":
            pos += 1; v = expr(); ws(); assert src[pos] == ")", f"expected ')' at {pos}"; pos += 1
            return v
        if c == "{":
            pos += 1; out = {}
            while True:
                ws()
                if src[pos] == "}":
                    pos += 1; return out
                k = expr(); ws(); assert src[pos] == ":", f"expected ':' at {pos}"; pos += 1
                out[k] = expr(); ws()
                if src[pos] == ",":
                    pos += 1
        if c == "[":
            pos += 1; out = []
            while True:
                ws()
                if src[pos] == "]":
                    pos += 1; return out
                out.append(expr()); ws()
                if src[pos] == ",":
                    pos += 1
        m = re.compile(r"[A-Za-z_][A-Za-z_0-9.]*").match(src, pos)
        assert m, f"unexpected CEL at {src[pos:pos + 30]!r}"
        word = m.group(0); pos = m.end()
        if word in ("true", "false"):
            return word == "true"
        if word == "variables.tenant":
            return tenant
        if word == "variables.blocked":
            return blocked or former
        if word == "variables.isTenant":
            return not former
        if word == "variables.leftover":
            return former
        if word == "variables.path":
            assert path is not None, "variables.path used before it is defined"
            return path
        if word in ("dyn", "string"):
            assert src[pos] == "(", f"{word} without a call"; pos += 1
            v = expr(); ws(); assert src[pos] == ")"; pos += 1
            return v
        if word == "object.metadata.name":
            return ns
        raise AssertionError(f"unsupported CEL identifier {word!r}")

    def expr():
        nonlocal pos
        v = atom(); ws()
        if pos < n and src[pos] == "?":
            assert isinstance(v, bool), "a condition is variables.blocked, variables.isTenant or variables.leftover"
            pos += 1; a = expr(); ws(); assert src[pos] == ":", f"expected ':' at {pos}"; pos += 1; b = expr()
            return a if v else b
        while pos < n and src[pos] == "+":
            pos += 1; r = atom(); ws(); assert isinstance(v, str) and isinstance(r, str), "+ is string concatenation only"
            v += r
        return v

    out = expr(); ws()
    assert pos == n, f"unparsed CEL after {pos}: {src[pos:pos + 30]!r}"
    return out


def _expression_objects(policy, g, ns, user, blocked=False, former=False):
    """The objects of a `generator.Apply(object.metadata.name, variables.X)` entry, by evaluating the variable X (a CEL literal)."""
    m = re.fullmatch(r"generator\.Apply\(object\.metadata\.name, variables\.(\w+)\)", g["expression"].strip())
    assert m, f"unsupported generate expression {g['expression']!r}"
    v = {x["name"]: x["expression"] for x in policy["spec"]["variables"]}
    path = _cel_value(v["path"], ns, user) if "path" in v else None
    objs = _cel_value(v[m.group(1)], ns, user, path, blocked, former)
    assert isinstance(objs, list) and all(isinstance(o, dict) for o in objs), "the variable is a list of objects"
    return objs


def policy_objects(policy, ns, user, blocked=False, former=False):
    """What one GeneratingPolicy generates for tenant namespace ns administered by user, expanded offline from the policy's own text:
    its generate entries, a template as Kyverno renders it and `generator.Apply(object.metadata.name, variables.X)` by evaluating the
    variable X (a CEL literal)."""
    g = policy["spec"]["generate"]
    if "template" in g[0]:
        return template_objects(policy, ns, user, blocked)
    assert len(g) == 1, "one generate entry"
    return _expression_objects(policy, g[0], ns, user, blocked, former)


ACCESS_POLICY = {"showback-tenant-page": "showback-tenant-page-access", "showback-tenant-costs-page": "showback-tenant-costs-access",
                 "showback-tenant-budgets-page": "showback-tenant-budgets-access"}


def access_reads_now(p):
    """A policy that gives a tenant access takes everything from the namespace read at that moment (variables.now), nothing but the name and the uid
    from the copy it was called with. It looks at every namespace: a selector on the label would never show it one that has lost it."""
    v = {x["name"]: x["expression"] for x in p["spec"]["variables"]}
    old = set(re.findall(r"\bobject\.[A-Za-z_.?]+", " ".join(v.values()) + " ".join(c["expression"] for c in p["spec"].get("matchConditions", []))))
    return v["now"] == 'dyn(resource.Get("v1", "namespaces", "", object.metadata.name))' and old == {"object.metadata.name", "object.metadata.uid"} \
        and v["access"].startswith("variables.isTenant ? (variables.blocked ? [") and "]) : (variables.leftover ? [" in v["access"] and v["access"].rstrip().endswith("] : [])") \
        and all(k in v["isTenant"] for k in ("variables.stands", '"krateo.io/tenant"', '"krateo.io/tenant-user"')) and "deletionTimestamp" in v["stands"] \
        and "objectSelector" not in p["spec"]["matchConstraints"] and "namespaceSelector" not in p["spec"]["matchConstraints"]


def emptied(objs):
    """The same objects with no rules in their Roles and without the RoleBindings: what a namespace with identity.krateo.io/access=none must get."""
    return [{**d, "rules": []} if d["kind"] == "Role" else d for d in objs if d["kind"] != "RoleBinding"]


def page_objects(docs, page, ns, user, blocked=False):
    """Everything one tenant page consists of in namespace ns: what its policy makes (widgets, RESTActions; synchronize off) and then what its access
    policy makes (the Role and the RoleBinding of the user; synchronize on). Refuses a page whose two parts are not separated that way."""
    def pol(name):
        return next(d for d in docs if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == name)
    w, a = pol(page), pol(ACCESS_POLICY[page])
    sync = lambda p: p["spec"]["evaluation"]["synchronize"]["enabled"]
    assert sync(w) is False and sync(a) is True, f"{page}: the widgets are not synchronized, the access is"
    parts = policy_objects(w, ns, user, blocked), policy_objects(a, ns, user, blocked)
    assert not [d for d in parts[0] if d["kind"] in ("Role", "RoleBinding")], f"{page}: the page's policy makes no Role and no RoleBinding"
    assert all(d["kind"] in ("Role", "RoleBinding") for d in parts[1]), f"{page}: the access policy makes nothing else"
    same = lambda p: [p["spec"]["matchConstraints"], [c for c in p["spec"].get("matchConditions", []) if c["name"] != "has-tenant"], p["spec"]["evaluation"]["generateExisting"]]
    # the one difference allowed: the page's policy is for namespaces that carry the tenant label now, the access policy looks at every namespace, because
    # one that has lost the label must lose its access (showback.accessVariables)
    only_page = {"objectSelector": {"matchLabels": {"krateo.io/tenant": "true"}}}
    assert not set(only_page) & set(same(a)[0]), f"{page}: the access policy looks at every namespace"
    assert same(w) == [{**same(a)[0], **only_page}, *same(a)[1:]], f"{page}: apart from the selector on the tenant label both policies select the same namespaces"
    return parts[0] + parts[1]


def presets(widgets):
    """The URL-bound single Selects of ONE page that stand for a value while the address lacks their parameter: a `defaultValue`, or a
    widgetDataTemplate that writes one. frontend (up to 1.8.234) cannot hold two of them on one page: each takes the other's parameter into its own
    request, is remounted and withdraws its preset, and the address flips until the tab freezes. May be relaxed from frontend 1.8.235."""
    out = []
    for w in widgets:
        if w["kind"] != "Select":
            continue
        wd = w["spec"].get("widgetData", {})
        if not wd.get("queryParam") or wd.get("mode") in ("multiple", "tags"):
            continue
        if wd.get("defaultValue") not in (None, "") or any(t["forPath"] == "defaultValue" for t in w["spec"].get("widgetDataTemplate", []) or []):
            out.append(w["metadata"]["name"])
    return out


PAGE_PREFIXES = {"Cost showback": "showback-", "Costs": "costs-", "Showback admin": "sba-"}
