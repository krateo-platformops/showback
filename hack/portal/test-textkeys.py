#!/usr/bin/env python3
"""Every text a person reads on a portal page has a translation key beside it.

The widgets of every page the chart renders (the showback namespace, and a tenant namespace as the GeneratingPolicies generate it) are walked.
For each text field of a widget kind (title, subtitle, text, label, placeholder, prefix, suffix, description, ...) that holds a text, the
widget must carry the key field beside it (titleKey, subtitleKey, textKey, ...), and a widgetDataTemplate that writes the text must also
write the key (so a key never describes another sentence than the one shown). The cells and tags a jq expression builds are checked in the
expression itself: a tag cell carries stringValueKey, a cell built from a literal word does too. A key is app.showback.<area>.<what>, in
lower case, with no name of a customer or of a vendor in it.

Some texts cannot carry a key today; they are listed below, each with its reason, and the test fails when a listed entry no longer needs
the listing (so the list can only shrink). Three PLANTED CONTROLS: the same walk over a widget without one key, over a tag cell without
stringValueKey, and over a new widget with a text and no key must each report it.

Requires: helm, python3 with PyYAML.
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
generated = []
for name in ("showback-tenant-page", "showback-tenant-costs-page"):
    pol = next(d for d in docs if d["kind"] == "GeneratingPolicy" and d["metadata"]["name"] == name)
    generated += L.policy_objects(pol, "acme", "acme")
widgets = [d for d in docs + generated if d["apiVersion"].startswith(L.GROUP)]
check(len(widgets) == 18 + 23 + 15 + 27, f"the pages: 18 + 23 widgets in the showback namespace, 15 + 27 in a tenant namespace ({len(widgets)})")

# The text fields of each widget kind, as the frontend CRDs name them (the key field is <field>Key).
TEXT = {
    "PageHeader": ["title", "subtitle"], "Paragraph": ["text"], "Statistic": ["title", "prefix", "suffix"],
    "Select": ["label", "placeholder", "prefix", "summary", "group", "hint"], "Table": ["title", "emptyText", "label", "secondaryText", "tooltip"],
    "Result": ["title", "subTitle"], "BarChart": ["title", "label", "partialLabel", "missingLabel"], "Card": ["title", "headerLeft", "extra", "tooltip"],
    "Alert": ["title", "description"], "Tabs": ["label"], "Progress": ["label", "description"], "Tag": ["label"], "Button": ["label"],
    "Form": ["title", "text", "label", "successMessage"], "RangePicker": ["placeholder"], "Flex": [], "Row": [], "Col": [],
}
SKIP = {"schema", "payloadToOverride", "headers"}
# Texts that cannot carry a key today, and why. (kind, widget name, field): reason.
UNKEYABLE = {
    ("RangePicker", "costs-dates", "placeholder"): "the RangePicker CRD has no placeholderKey (frontend-crds 1.8.231)",
    ("RangePicker", "sba-dates", "placeholder"): "the RangePicker CRD has no placeholderKey (frontend-crds 1.8.231)",
}
# Texts that name a month, until the portal can pass a month as a parameter: the sentence is written in jq and has no key. (kind, name, field)
MONTH = {
    ("Select", "showback-month", "options"): "the twelve month names",
    ("Select", "costs-month", "options"): "the twelve month names",
    ("Select", "sba-month", "options"): "the twelve month names",
}
KEY_RE = re.compile(r"^app\.showback\.[a-z0-9]+(\.[a-z0-9]+(-[a-z0-9]+)*)+$")
CODE = re.compile(r"^[A-Z]{3}$")  # a currency code is not a text


def walk(node, fields, path=""):
    """Yield (path, dict, field, value) for every text field holding a text, with its key sibling checked by the caller."""
    if isinstance(node, dict):
        for k, v in node.items():
            if k in SKIP:
                continue
            if k in fields and isinstance(v, str) and v.strip() and not CODE.match(v.strip()):
                yield path + "." + k, node, k, v
            elif k in fields and isinstance(v, list) and v and all(isinstance(x, str) for x in v):
                yield path + "." + k, node, k, " / ".join(v)
            yield from walk(v, fields, path + "." + k)
    elif isinstance(node, list):
        for i, v in enumerate(node):
            yield from walk(v, fields, f"{path}[{i}]")


def objects(expr):
    """The innermost {...} object literals of a jq text that contain `needle` keys, by brace matching, as strings."""
    out, stack = [], []
    for i, c in enumerate(expr):
        if c == "{":
            stack.append(i)
        elif c == "}" and stack:
            j = stack.pop()
            out.append(expr[j:i + 1])
    return out


def problems(w, exempt=True):
    """Everything about widget w that shows a text without a key."""
    kind, name = w["kind"], w["metadata"]["name"]
    fields = TEXT.get(kind)
    if fields is None:
        return [f"{name}: widget kind {kind} is not in this test's table of text fields"]
    out = []
    wd = w["spec"].get("widgetData", {})
    for pname, prop in ((wd.get("schema") or {}).get("properties") or {}).items():  # a Form's field labels and help
        for f in ("title", "description"):
            if prop.get(f) and not prop.get(f + "Key"):
                out.append(f"{name}: the schema field {pname} has a {f} and no {f}Key")
    for path, node, k, v in walk(wd, fields):
        key = node.get(k + "Key") or any(t["forPath"].split(".")[-1] == k + "Key" for t in w["spec"].get("widgetDataTemplate") or [])
        if not key and not (exempt and ((kind, name, k) in UNKEYABLE or (kind, name, k) in MONTH)):
            out.append(f"{name}: widgetData{path} = {v[:50]!r} has no {k}Key")
    for t in w["spec"].get("widgetDataTemplate") or []:
        leaf = t["forPath"].split(".")[-1]
        if leaf in fields:
            sibling = ".".join(t["forPath"].split(".")[:-1] + [leaf + "Key"]) if "." in t["forPath"] else leaf + "Key"
            if not any(x["forPath"] == sibling for x in w["spec"]["widgetDataTemplate"]) and not (exempt and ((kind, name, leaf) in MONTH or (kind, name, leaf) in UNKEYABLE)):
                out.append(f"{name}: the template writes {t['forPath']} but none writes {sibling}")
        expr = t["expression"]
        if t["forPath"].split(".")[-1] == "options" and re.search(r"(?<!def )mlabel\(", expr) and not (exempt and (kind, name) in {(a, b) for a, b, _ in MONTH}):
            out.append(f"{name}: writes month names as option labels ({t['forPath']}) and is not listed as waiting for the month token")
        for o in objects(expr):
            own = o[1:-1]
            while re.search(r"\{[^{}]*\}", own):
                own = re.sub(r"\{[^{}]*\}", "", own)  # only the object's own keys, not those of the objects nested in it
            if re.search(r'kind:\s*"tag"', own) and "stringValueKey" not in own:
                out.append(f"{name}: a tag cell has no stringValueKey: {o[:70]}")
        for m in re.finditer(r'cell\("\w+";\s*"([^"]+)"\)', expr):
            if "stringValueKey" not in expr[m.end():m.end() + 80]:
                out.append(f"{name}: the cell of the word {m.group(1)!r} has no stringValueKey")
    return out


allp = []
for w in widgets:
    allp += problems(w)
check(not allp, f"every text of every widget has a key ({len(widgets)} widgets)" + ("".join("\n      " + p for p in allp[:25])))

# the keys themselves
keys = set()
for w in widgets:
    keys |= set(re.findall(r"app\.showback\.[A-Za-z0-9.\-_]+", repr(w["spec"])))
keys |= set(re.findall(r"app\.showback\.[A-Za-z0-9.\-_]+", " ".join(str(v) for d in widgets for v in (d["metadata"].get("annotations") or {}).values())))
bad = sorted(k for k in keys if not KEY_RE.match(k) or re.search(r"krateo|acme|globex|sandbox", k))
check(len(keys) > 60 and not bad, f"{len(keys)} keys, all app.showback.<area>.<what> in lower case with no vendor or customer name ({bad})")

# a listed exemption must still be needed: remove it and the problem must appear, otherwise delete the entry
for table, label in ((UNKEYABLE, "unkeyable"), (MONTH, "month")):
    for (kind, name, field), why in table.items():
        w = next((x for x in widgets if x["kind"] == kind and x["metadata"]["name"] == name), None)
        needed = w is not None and any(f"{name}:" in p and (f"{field}Key" in p or f".{field}" in p or "month names" in p) for p in problems(w, exempt=False))
        check(needed, f"the {label} entry {kind}/{name}.{field} ({why}) is still needed")

# PLANTED CONTROLS
w = copy.deepcopy(next(x for x in widgets if x["kind"] == "Form"))
del w["spec"]["widgetData"]["schema"]["properties"]["amount"]["titleKey"]
check(any("schema field amount" in p for p in problems(w)), "PLANTED CONTROL: a Form field with a title and no titleKey is reported")
w = copy.deepcopy(next(x for x in widgets if x["kind"] == "Table" and x["metadata"]["name"] == "showback-usage"))
del w["spec"]["widgetData"]["columns"][1]["titleKey"]
check(bool(problems(w)), "PLANTED CONTROL: a Table column without titleKey is reported")
w = copy.deepcopy(next(x for x in widgets if x["kind"] == "Table" and x["metadata"]["name"] == "showback-usage"))
for t in w["spec"]["widgetDataTemplate"]:
    t["expression"] = t["expression"].replace(', stringValueKey: "app.showback.common.not-billed"', "")
check(any("tag cell" in p for p in problems(w)), "PLANTED CONTROL: a tag cell without stringValueKey is reported")
w = copy.deepcopy(next(x for x in widgets if x["kind"] == "Paragraph"))
w["metadata"]["name"] = "a-new-heading"
w["spec"]["widgetData"]["text"] = "A heading nobody translated"
w["spec"]["widgetData"].pop("textKey", None)
check(bool(problems(w)), "PLANTED CONTROL: a new Paragraph with a text and no textKey is reported")
w = copy.deepcopy(next(x for x in widgets if x["metadata"]["name"] == "costs-ai"))
w["spec"]["widgetDataTemplate"] = [t for t in w["spec"]["widgetDataTemplate"] if t["forPath"] != "suffixKey"]
check(any("suffixKey" in p for p in problems(w)), "PLANTED CONTROL: a template that writes the text and not the key is reported")

print(f"\n{len(fails)} failure(s)")
sys.exit(1 if fails else 0)
