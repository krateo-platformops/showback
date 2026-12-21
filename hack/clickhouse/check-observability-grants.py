#!/usr/bin/env python3
"""Prove that krateo-observability gives showback_app exactly the privileges showback needs.

  usage: check-observability-grants.py <observability values.yaml> [--against FILE] [--expect-mismatch]

Reads the `showback_app` user's grants statement from the chart's values.yaml (the checkout of the tag pinned in hack/clickhouse/observability-ref) and compares it, as a
set of (scope, privilege), with hack/clickhouse/grants.sql (or FILE): the statement the lifecycle test proves minimal-sufficient. Equal: exit 0. With --expect-mismatch the
exit status is inverted, which is how CI runs the planted control (the 0.1.110 statement must NOT equal the pinned source).
"""
import re
import sys
import os

import yaml


def privileges(stmt):
    """'GRANT A, B ON x.*, C ON *.*' -> {('x.*', 'A'), ('x.*', 'B'), ('*.*', 'C')}"""
    stmt = re.sub(r"\s+", " ", stmt.strip().rstrip(";"))
    stmt = re.sub(r"^GRANT ", "", stmt, flags=re.I)
    out, pending = set(), []
    for tok in [t.strip() for t in stmt.split(",")]:
        m = re.match(r"^(.*?) ON (\S+)$", tok)
        if m:
            pending.append(m.group(1).strip())
            out.update((m.group(2), p) for p in pending)
            pending = []
        else:
            pending.append(tok)
    if pending:
        sys.exit("a privilege has no ON scope: %s" % pending)
    return out


def find(node, key):
    if isinstance(node, dict):
        for k, v in node.items():
            if k == key:
                return v
            r = find(v, key)
            if r is not None:
                return r
    elif isinstance(node, list):
        for v in node:
            r = find(v, key)
            if r is not None:
                return r
    return None


def main(argv):
    args = [a for a in argv[1:] if not a.startswith("--")]
    expect_mismatch = "--expect-mismatch" in argv
    against = argv[argv.index("--against") + 1] if "--against" in argv else None
    if against:
        args = [a for a in args if a != against]
    values = yaml.safe_load(open(args[0]))
    user = find(values, "showback_app")
    if not user or not user.get("grants"):
        sys.exit("no showback_app grants in %s" % args[0])
    if len(user["grants"]) != 1:
        sys.exit("users.d reads only the first grants item; showback_app has %d" % len(user["grants"]))
    source = privileges(user["grants"][0]["query"])
    here = os.path.dirname(os.path.abspath(__file__))
    mine_file = against or os.path.join(here, "grants.sql")
    mine = privileges(" ".join(l for l in open(mine_file).read().splitlines() if not l.startswith("--")))
    missing, extra = sorted(mine - source), sorted(source - mine)
    for s, p in missing:
        print("observability does NOT grant: %s ON %s" % (p, s))
    for s, p in extra:
        print("observability grants more than showback needs: %s ON %s" % (p, s))
    equal = not missing and not extra
    if equal:
        print("showback_app grants equal %s (%d privileges)" % (os.path.relpath(mine_file), len(mine)))
    return 0 if equal != expect_mismatch else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
