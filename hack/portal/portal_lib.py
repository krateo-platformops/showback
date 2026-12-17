"""Shared by test-portal.py and render-fixtures.py: render the chart, load the frontend CRD schemas at the floor,
and resolve a rendered widget the way snowplow does (apply each widgetDataTemplate expression with jq over the
RESTAction's output, write the result at its forPath)."""
import copy, glob, json, os, re, shutil, subprocess, sys, tempfile
import yaml

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CHART = os.path.join(ROOT, "helm", "showback")
GROUP = "widgets.templates.krateo.io"
KYVERNO = ["--api-versions", "policies.kyverno.io/v1/GeneratingPolicy", "--api-versions", "policies.kyverno.io/v1/ValidatingPolicy"]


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
    out = run("helm", "template", "t", c, "-n", "krateo-system", *KYVERNO, *extra).stdout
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


def template_objects(policy, ns, user):
    """The objects a GeneratingPolicy generates for one tenant, from its generate[].template (interpolate: cel), as Kyverno
    renders it (pkg/cel/policies/gpol/template): `\\((` is a literal `((`, `((expr))` is replaced by the value of expr. Only the two
    expressions the chart uses are known; any other placeholder is a failure, never a silent pass."""
    gen = policy["spec"]["generate"]
    assert len(gen) == 1 and "expression" not in gen[0] and gen[0]["template"]["interpolate"] == "cel", "the policy generates through one cel template"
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

    return [walk(d) for d in yaml.safe_load_all(gen[0]["template"]["value"]) if d]
