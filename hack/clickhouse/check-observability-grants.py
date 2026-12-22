#!/usr/bin/env python3
"""Showback's ClickHouse grants come from krateo-observability, pinned in hack/clickhouse/grants-source/SOURCE (tag, commit, blob).

  check-observability-grants.py check [--against FILE] [--expect-mismatch] [--values FILE]
      fetch charts/krateo-observability/values.yaml AT THE PINNED COMMIT through the anonymous GitHub raw endpoint, compute its git blob sha and require it to equal
      `blob` (a mismatch fails), read the statement at `key`, require ALTER ORDER BY (ALTER MODIFY ORDER BY) and ALTER VIEW MODIFY QUERY on showback.*, and
      require it to equal hack/clickhouse/grants.sql (or FILE), privilege for privilege. --expect-mismatch inverts the comparison (the planted control: the statement
      0.1.110 granted must NOT equal the pinned one). --values reads a local file instead of fetching (offline tests; the blob is then not checked).
  check-observability-grants.py write
      write hack/clickhouse/grants.sql from the statement at the pin, so it is generated, not copied by hand.
  check-observability-grants.py smaller
      offline: hack/clickhouse/grants.smaller.sql must be grants.sql without exactly the privileges of the price dictionary (CREATE DICTIONARY,
      dictGet, SYSTEM RELOAD DICTIONARY ON *.*), nothing else removed, nothing added.

Run it with `python -I`; it needs PyYAML.
"""
import hashlib
import os
import re
import sys
import urllib.request

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
SOURCE = os.path.join(HERE, "grants-source", "SOURCE")
GRANTS = os.path.join(HERE, "grants.sql")
# ClickHouse prints ALTER MODIFY ORDER BY as ALTER ORDER BY: one privilege, two spellings.
ALIASES = {"ALTER MODIFY ORDER BY": "ALTER ORDER BY"}
REQUIRED = [("showback.*", "ALTER ORDER BY"), ("showback.*", "ALTER VIEW MODIFY QUERY")]


def pin():
    out = {}
    for line in open(SOURCE):
        if line.startswith("#") or ":" not in line:
            continue
        k, v = line.split(":", 1)
        out[k.strip()] = v.strip()
    for k in ("repo", "path", "key", "tag", "commit", "blob"):
        if not out.get(k) or out[k] == "TODO":
            sys.exit("%s has no %s: pin the krateo-observability release that carries the grants" % (SOURCE, k))
    return out


def fetch(p):
    url = "https://raw.githubusercontent.com/%s/%s/%s" % (p["repo"], p["commit"], p["path"])
    with urllib.request.urlopen(url, timeout=60) as r:  # anonymous, public
        data = r.read()
    sha = hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest()
    if sha != p["blob"]:
        sys.exit("%s at commit %s has git blob %s, not the pinned %s: the pin or the file changed" % (p["path"], p["commit"], sha, p["blob"]))
    return data


def at_key(doc, key):
    node = doc
    for part in key.split("."):
        m = re.fullmatch(r"([^\[\]]+)(?:\[(\d+)\])?", part)
        node = node[m.group(1)]
        if m.group(2) is not None:
            node = node[int(m.group(2))]
    return node


def statement(values_text, key):
    return str(at_key(yaml.safe_load(values_text), key)).strip()


def privileges(stmt):
    """'GRANT A, B ON x.*, C ON *.*' -> {('x.*', 'A'), ('x.*', 'B'), ('*.*', 'C')}"""
    stmt = re.sub(r"\s+", " ", stmt.strip().rstrip(";"))
    stmt = re.sub(r"^GRANT ", "", stmt, flags=re.I)
    out, pending = set(), []
    for tok in [t.strip() for t in stmt.split(",")]:
        m = re.match(r"^(.*?) ON (\S+)$", tok)
        if m:
            pending.append(m.group(1).strip())
            out.update((m.group(2), ALIASES.get(p, p)) for p in pending)
            pending = []
        else:
            pending.append(tok)
    if pending:
        sys.exit("a privilege has no ON scope: %s" % pending)
    return out


def read_grants(path):
    return " ".join(l for l in open(path).read().splitlines() if not l.startswith("--"))


def source_statement(argv):
    p = pin()
    if "--values" in argv:
        text = open(argv[argv.index("--values") + 1]).read()
    else:
        text = fetch(p).decode()
    return p, statement(text, p["key"])


def check(argv):
    p, stmt = source_statement(argv)
    source = privileges(stmt)
    for scope, priv in REQUIRED:
        if (scope, priv) not in source:
            print("the pinned statement lacks %s ON %s" % (priv, scope))
            return 1
    against = argv[argv.index("--against") + 1] if "--against" in argv else GRANTS
    mine = privileges(read_grants(against))
    missing, extra = sorted(mine - source), sorted(source - mine)
    for s, q in missing:
        print("observability does NOT grant: %s ON %s" % (q, s))
    for s, q in extra:
        print("observability grants more than %s lists: %s ON %s" % (os.path.relpath(against), q, s))
    equal = not missing and not extra
    if equal:
        print("showback_app at %s (%s) equals %s (%d privileges)" % (p["tag"], p["commit"][:12], os.path.relpath(against), len(mine)))
    return 0 if equal != ("--expect-mismatch" in argv) else 1


GRANTS_SMALLER = os.path.join(HERE, "grants.smaller.sql")
DICTIONARY_ONLY = {("showback.*", "CREATE DICTIONARY"), ("showback.*", "dictGet"), ("*.*", "SYSTEM RELOAD DICTIONARY")}


def smaller(argv):
    current, small = privileges(read_grants(GRANTS)), privileges(read_grants(GRANTS_SMALLER))
    dropped, added = current - small, small - current
    ok = True
    if dropped != DICTIONARY_ONLY:
        print("grants.smaller.sql drops %s, expected exactly the dictionary privileges %s" % (sorted(dropped), sorted(DICTIONARY_ONLY)))
        ok = False
    if added:
        print("grants.smaller.sql adds %s" % sorted(added))
        ok = False
    if ok:
        print("grants.smaller.sql is grants.sql without the %d dictionary privileges (%d privileges left)" % (len(DICTIONARY_ONLY), len(small)))
    return 0 if ok else 1


def write(argv):
    p, stmt = source_statement(argv)
    with open(GRANTS, "w") as f:
        f.write("-- GENERATED by hack/clickhouse/check-observability-grants.py write from krateo-observability %s (commit %s), key\n" % (p["tag"], p["commit"][:12]))
        f.write("-- %s\n-- of %s. Do not edit by hand: move the pin in hack/clickhouse/grants-source/SOURCE and regenerate.\n" % (p["key"], p["path"]))
        f.write("-- The privileges showback needs and no others, ONE statement (users.d reads only the first grants item): scoped to showback's database, except SYSTEM RELOAD\n")
        f.write("-- DICTIONARY, which ClickHouse only grants globally. hack/clickhouse/prove-grants.sh proves it minimal-sufficient: the lifecycle test, which also upgrades the\n")
        f.write("-- estate the previous release leaves, passes with the full list and fails with any single privilege removed.\n")
        f.write(stmt + "\n")
    print("wrote %s from %s" % (os.path.relpath(GRANTS), p["tag"]))
    return 0


if __name__ == "__main__":
    cmd = sys.argv[1] if len(sys.argv) > 1 else ""
    if cmd not in ("check", "write", "smaller"):
        sys.exit(__doc__)
    sys.exit({"check": check, "write": write, "smaller": smaller}[cmd](sys.argv[2:]))
