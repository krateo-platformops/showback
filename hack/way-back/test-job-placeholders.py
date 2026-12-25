"""The way-back Job file: the check in its header says UNFILLED for a file with a placeholder left and says nothing for a filled one.

Run: python -I hack/way-back/test-job-placeholders.py
"""
import os
import re
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
SRC = open(os.path.join(HERE, "way-back-job.yaml")).read()

m = re.search(r"^# Refuse to apply a file .*?: (grep -q\S* ('[^']+'|\S+) rendered\.yaml && echo UNFILLED)$", SRC, re.M)
if not m:
    sys.exit("FAIL: the header has no check command of the form: grep -q... PATTERN rendered.yaml && echo UNFILLED")
CHECK = m.group(1)
names = sorted(set(re.findall(r"__[A-Z][A-Z_]*__", SRC)))
if not names:
    sys.exit("FAIL: no placeholders found in the file")


def check(text):
    with tempfile.TemporaryDirectory() as d:
        open(os.path.join(d, "rendered.yaml"), "w").write(text)
        r = subprocess.run(["bash", "-c", CHECK], cwd=d, capture_output=True, text=True)
        return r.stdout.strip()


def fill(text, skip=None):
    for n in names:
        if n != skip:
            text = text.replace(n, "value")
    return text


fails = []
if check(fill(SRC)) != "":
    fails.append("a completely filled file is refused (the check matches its own header or a filled value)")
for n in names:
    out = check(fill(SRC, skip=n))
    if out != "UNFILLED":
        fails.append("a file with only %s left is not refused" % n)
if check(SRC) != "UNFILLED":
    fails.append("the unfilled file is not refused")
if fails:
    for f in fails:
        print("FAIL:", f)
    sys.exit(1)
print("ok: filled passes; one placeholder left is refused for each of %d placeholders" % len(names))
