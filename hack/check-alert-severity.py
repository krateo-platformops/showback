#!/usr/bin/env python3
"""Every observability.krateo.io Alert the chart renders carries a spec.severity from the CRD's enum.

Renders with the Alerts on, asserts the two expected severities, then plants a negative (severity removed from one
Alert) and requires the check to fail. Usage: check-alert-severity.py <chart-dir>   Needs helm and PyYAML."""
import subprocess, sys, yaml

ENUM = {"Critical", "High", "Medium", "Low"}
EXPECT = {"showback-unattributed": "Low", "showback-feed-stale": "Medium", "showback-rating-missing": "Medium"}


def render(chart, *extra):
    out = subprocess.run(["helm", "template", "showback", chart, "-n", "krateo-system", "--set", "clickhouse.address=clickhouse.example.test:9000", *extra],
                         capture_output=True, text=True, check=True).stdout
    return [d for d in yaml.safe_load_all(out) if d and d.get("kind") == "Alert"
            and d["apiVersion"].startswith("observability.krateo.io/")]


def problems(alerts):
    bad = []
    names = {a["metadata"]["name"] for a in alerts}
    for want in EXPECT:
        if want not in names:
            bad.append(f"{want}: not rendered")
    for a in alerts:
        n, sev = a["metadata"]["name"], a["spec"].get("severity")
        if sev not in ENUM:
            bad.append(f"{n}: severity {sev!r} is not one of {sorted(ENUM)}")
        elif n in EXPECT and sev != EXPECT[n]:
            bad.append(f"{n}: severity {sev}, want {EXPECT[n]}")
    return bad


chart = sys.argv[1]
# showback-rating-missing exists only with the repair of unrated usage switched on (off by default)
alerts = render(chart, "--set", "compositionShowback.enabled=true", "--set", "rating.repairUnrated.enabled=true")
bad = problems(alerts)
for a in alerts:
    print(f"ok    {a['metadata']['name']} severity={a['spec'].get('severity')}") if not bad else None
if bad or len(alerts) != len(EXPECT):
    print("FAIL  " + "; ".join(bad or [f"{len(alerts)} alerts rendered, want {len(EXPECT)}"])); sys.exit(1)
del alerts[0]["spec"]["severity"]
if not problems(alerts):
    print("FAIL  planted negative (one severity removed) was not caught"); sys.exit(1)
print(f"ok    planted negative caught: {problems(alerts)[0]}")
by_default = [a["metadata"]["name"] for a in render(chart, "--set", "compositionShowback.enabled=true")]
if "showback-rating-missing" in by_default or sorted(by_default) != sorted(set(EXPECT) - {"showback-rating-missing"}):
    print(f"FAIL  with the repair off (the default) the Alerts are {by_default}, want all but showback-rating-missing"); sys.exit(1)
print("ok    with the repair off (the default) showback-rating-missing is not rendered")
print(f"every one of {len(EXPECT)} rendered Alerts has a severity from the enum")
