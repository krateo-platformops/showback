#!/usr/bin/env python3
"""tenancy.word: what the installation calls its customers in the texts of the portal pages ("tenant", the default, or "organization").

1. The default is today's words: an unset value renders byte for byte what `tenancy.word=tenant` renders, and no key ends in -organization.
2. An unknown word fails the render (it never falls back silently).
3. With "organization" every text of every widget and alert message that says tenant is the organization's: no visible "tenant" word is left (title, prefix, placeholder,
   label, text, subtitle, description, message, and the quoted words inside the cell expressions); a PLANTED CONTROL (a widget text that still says
   "Tenant") must be caught by the same detector.
4. Each key that changes is the key with the ending -organization, next to an English text that differs; the keys the frontend does not carry yet
   are in hack/portal/tenancy-organization-texts.json (English and Italian) for its translation files.
5. The special case of the Costs tab: with "organization" the customer filter says Organization and the fixed name the collector writes (the filter `org`)
   says Platform, in the select and in the column and so in the export; the API fields and query parameters do not change.

Requires: helm, python3 with PyYAML.
"""
import json, os, re, shutil, sys, tempfile
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import portal_lib as L
import yaml

fails = []


def check(cond, msg):
    print(("PASS  " if cond else "FAIL  ") + msg)
    if not cond:
        fails.append(msg)


BASE = ["--set", "tenantView.enabled=true", "--set", "portal.enabled=true", "--set", "compositionShowback.enabled=true", "--set", "portal.composition.enabled=true"]
# the -organization keys the published frontend catalogs already carry (frontend main, checked against ui/src/i18n/en.json and it.json)
PUBLISHED = {
    "app.showback.admin.charges.col.tenant-organization", "app.showback.admin.charges.whole-tenant-organization", "app.showback.admin.form.help.composition-organization",
    "app.showback.admin.form.help.tenant-organization", "app.showback.admin.heading.util-compositions-organization", "app.showback.admin.tab.tenants-organization",
    "app.showback.common.tenant-organization", "app.showback.usage.all-tenants-organization", "app.showback.usage.subtitle-organization", "app.showback.filter.tenant-organization",
}


def widgets_of(docs):
    return [d for d in docs if d["apiVersion"].startswith(L.GROUP)]


def render(*extra):
    tmp = tempfile.mkdtemp()
    try:
        return L.render(tmp, *BASE, *extra)
    finally:
        shutil.rmtree(tmp)


def dump(docs):
    return yaml.safe_dump(docs, sort_keys=True)


default = render()
explicit = render("--set", "tenancy.word=tenant")
org = render("--set", "tenancy.word=organization")
check(dump(default) == dump(explicit), "unset renders byte for byte what tenancy.word=tenant renders")
check("-organization" not in dump(default).replace("-organization-", ""), "the default has no key with the ending -organization")
tmp = tempfile.mkdtemp()
try:
    chart = os.path.join(tmp, "chart")
    shutil.copytree(L.CHART, chart)
    for f in ("Chart.yaml", "values.yaml"):
        text = open(os.path.join(chart, f)).read()
        open(os.path.join(chart, f), "w").write(text.replace("CHART_VERSION", "0.0.0"))
    r = L.run("helm", "template", "t", chart, "--set", "clickhouse.address=x:9000", "--set", "tenancy.word=client", *L.KYVERNO, *BASE, check=False)
finally:
    shutil.rmtree(tmp)
check(r.returncode != 0 and "tenancy.word must be" in r.stderr, "an unknown word fails the render, with the reason")
check(os.path.isfile(os.path.join(L.CHART, "templates", "portal", "_tenancy-word.tpl")) and 'define "portal.tenancyKey"' in open(os.path.join(L.CHART, "templates", "portal", "_tenancy-word.tpl")).read(), "the shared helper file (as in the portal chart) is present")

VISIBLE = {"title", "prefix", "placeholder", "label", "text", "subtitle", "description", "message", "stringValue", "tooltip", "content"}
WORD = re.compile(r"\btenants?\b", re.I)
LITERAL = re.compile(r'"([^"\n;|(){}$]*\s[^"\n;|(){}$]*)"')


def visible_words(docs):
    """(widget, field, text) of every visible text that still says tenant."""
    out = []

    def walk(o, k, name):
        if isinstance(o, dict):
            for a, b in o.items():
                walk(b, a, name)
        elif isinstance(o, list):
            for b in o:
                walk(b, k, name)
        elif isinstance(o, str):
            if k in VISIBLE and WORD.search(o):
                out.append((name, k, o[:90]))
            if k == "expression":
                out.extend((name, "cell", m.group(1)[:90]) for m in LITERAL.finditer(o) if WORD.search(m.group(1)))
    for d in docs:
        if d["apiVersion"].startswith(L.GROUP) or d["kind"] == "Alert":   # the widgets and the alert definitions (their messages are read by people too)
            walk(d, "", d["kind"] + "/" + d["metadata"]["name"])
    return out


left = visible_words(org)
check(not left, f"with organization no visible 'tenant' is left ({left[:3]})")
check(len(visible_words(default)) >= 10, f"the same detector finds the tenant words in the default render ({len(visible_words(default))} places)")
planted = json.loads(json.dumps(org))
w = next(d for d in widgets_of(planted) if d["kind"] == "Select")
w["spec"]["widgetData"]["prefix"] = "Tenant"
check(visible_words(planted) == [(w["kind"] + "/" + w["metadata"]["name"], "prefix", "Tenant")], "PLANTED CONTROL: a text that still says Tenant is caught")

# every key that changes: the base key with -organization, beside an English text that changed
pairs = {}


def collect(docs, store):
    def walk(o, name, path):
        if isinstance(o, dict):
            for k, v in o.items():
                if k.endswith("Key") and isinstance(v, str) and v.startswith("app.showback.") and isinstance(o.get(k[:-3]), str):
                    store[(name, path + (k,))] = (v, o[k[:-3]])
                walk(v, name, path + (k,))
        elif isinstance(o, list):
            for i, v in enumerate(o):
                walk(v, name, path + (i,))
    for d in widgets_of(docs):
        walk(d, d["kind"] + "/" + d["metadata"]["name"], ())


dk, ok = {}, {}
collect(default, dk)
collect(org, ok)
check(set(dk) == set(ok), "the same texts carry keys in both renders")
changed = {p: (dk[p], ok[p]) for p in dk if dk[p] != ok[p]}
check(len(changed) >= 15, f"texts change with the word ({len(changed)} keyed texts)")
check(all(n[0] == o[0] + "-organization" and n[1] != o[1] for o, n in changed.values()), "every changed key is the base key with the ending -organization, beside a different English text")
used = {n[0] for o, n in changed.values()}
texts = json.load(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "tenancy-organization-texts.json")))
check(used - PUBLISHED == set(texts), f"the keys the frontend lacks are exactly those of tenancy-organization-texts.json ({sorted(used - PUBLISHED)})")
check(all(set(texts[k]) == {"en", "it", "where", "params"} and texts[k]["en"].strip() and texts[k]["it"].strip() and texts[k]["where"] for k in texts), "each has en, it, where and params")
check(all(texts[k]["en"] in {n[1] for o, n in changed.values() if n[0] == k} for k in texts), "the English text of the file is the widget's own text, word for word")

# the Costs tab
def by(docs, n):
    return next(d for d in docs if d["metadata"]["name"] == n)["spec"]["widgetData"]


for docs, org_word in ((default, False), (org, True)):
    o, t = by(docs, "sbc-org"), by(docs, "sbc-tenant")
    cols = {c["valueKey"]: c for c in by(docs, "sbc-rows")["columns"]}
    if org_word:
        check((o["prefix"], o["placeholder"], o["queryParam"]) == ("Platform", "All platforms", "org") and (t["prefix"], t["placeholder"], t["queryParam"]) == ("Organization", "All organizations", "tenant"), "Costs tab: org says Platform, tenant says Organization; the query parameters stay org and tenant")
        check((cols["organization"]["title"], cols["tenant"]["title"]) == ("Platform", "Organization") and cols["organization"]["valueKey"] == "organization", "Costs tab: the columns say Platform and Organization; the field names stay")
    else:
        check((o["prefix"], t["prefix"], cols["organization"]["title"], cols["tenant"]["title"]) == ("Organization", "Tenant", "Organization", "Tenant"), "Costs tab by default: Organization and Tenant as before")

print("\n%d failure(s)" % len(fails) if fails else "\nall passed")
sys.exit(1 if fails else 0)
