#!/usr/bin/env python3
"""Fail if CI would pull from Docker Hub's anonymous endpoint (429 Too Many Requests on shared runner IPs).

Service containers are pulled by the runner before any step runs, and containerd inside a kind node does not read
the runner daemon's settings, so a daemon-wide mirror cannot cover them: every image reference is written with the
public mirror host instead (mirror.gcr.io/<hub path>, the same digests as Docker Hub). This script refuses, in the
workflows, every shell script and every Dockerfile: an `image:` / `FROM` / `docker run|pull` reference without a registry host, one on
docker.io, and a `kind create cluster` without --image. Run from the repo root; `--self-test` runs planted controls.
"""
import pathlib, re, sys

ROOT = pathlib.Path(".")
IMG = re.compile(r"""^\s*-?\s*(?:image|container):\s*["']?([^\s"'$]+)""")
FROM = re.compile(r"^FROM\s+(?:--\S+\s+)?([^\s$]+)")
DOCKER = re.compile(r"\bdocker\s+(?:run|pull)\b")
TOKEN = re.compile(r"(?<![\w./$-])((?:[a-z0-9.-]+(?::\d+)?/)?[a-z0-9][a-z0-9._-]*(?:/[a-z0-9._-]+)*:[A-Za-z0-9._-]+(?:@sha256:[0-9a-f]{64})?)(?![\w/])")


def hub(ref):
    first = ref.split("/")[0]
    has_host = "/" in ref and ("." in first or ":" in first or first == "localhost")
    return (not has_host) or first in ("docker.io", "registry-1.docker.io", "index.docker.io")


def local(ref):
    return ref.split(":")[0] in ("showback", "scratch") or ref.startswith(("${", "{"))


def problems(path, text):
    out = []
    for n, line in enumerate(text.splitlines(), 1):
        s = line.strip()
        if s.startswith("#"):
            continue
        m = IMG.match(line) or (FROM.match(line) if path.name.startswith("Dockerfile") else None)
        refs = [m.group(1)] if m else []
        if DOCKER.search(line) or re.search(r"[A-Z_]*IMAGE\b", line):
            refs += [t for t in TOKEN.findall(line) if "/" in t or ":" in t]
        for r in refs:
            if r.startswith("-") or local(r) or re.fullmatch(r"[\d.]+:\d+(/\w+)?", r):
                continue
            if not hub(r) and r.startswith("mirror.gcr.io/") and "@sha256:" not in r:
                out.append(f"{path}:{n}: {r!r} is not pinned by digest: write mirror.gcr.io/<hub path>:<tag>@sha256:<digest> (the digest Docker Hub serves for the tag)")
            if hub(r):
                out.append(f"{path}:{n}: Docker Hub reference {r!r}: write it as mirror.gcr.io/{r.removeprefix('docker.io/') if '/' in r else 'library/' + r}")
        if re.search(r"(?<!mirror\.gcr\.io/)\bkindest/node\b", line):
            out.append(f"{path}:{n}: kindest/node outside mirror.gcr.io/: write mirror.gcr.io/kindest/node:<tag>@sha256:<digest>")
        if re.search(r"\bkind\s+create\s+cluster\b", line) and "--image" not in line:
            out.append(f"{path}:{n}: kind create cluster without --image (the default node image is pulled from Docker Hub)")
    return out


def buildx_problems(path, text):
    # docker/setup-buildx-action pulls moby/buildkit from docker.io unless told otherwise.
    out = []
    for m in re.finditer(r"uses:\s*docker/setup-buildx-action@\S+[^\n]*\n((?:[ ]+[^\n]*\n)*)", text):
        if "driver-opts: image=mirror.gcr.io/" not in m.group(1):
            out.append(f"{path}: docker/setup-buildx-action without `driver-opts: image=mirror.gcr.io/moby/buildkit:...` (buildkit comes from Docker Hub)")
    return out


def kind_action_problems(path, text):
    # helm/kind-action creates its cluster from kindest/node on Docker Hub unless node_image says otherwise.
    out = []
    lines = text.splitlines()
    for i, line in enumerate(lines):
        m = re.match(r"^( *)(- )?uses:\s*helm/kind-action@", line)
        if not m:
            continue
        indent = len(m.group(1)) + (2 if m.group(2) else 0)
        block = []
        for nxt in lines[i + 1:]:
            if nxt.strip() and (len(nxt) - len(nxt.lstrip())) < indent:
                break
            block.append(nxt)
        if not any(re.fullmatch(r"\s*node_image:\s*mirror\.gcr\.io/kindest/node:\S+@sha256:[0-9a-f]{64}\s*", b) for b in block):
            out.append(f"{path}:{i + 1}: helm/kind-action without `node_image: mirror.gcr.io/kindest/node:<tag>@sha256:<digest>`")
    return out


def files():
    yield from sorted((ROOT / ".github/workflows").glob("*.y*ml"))
    for f in sorted(ROOT.rglob("*")):
        if ".git" in f.parts or not f.is_file():
            continue
        if f.suffix == ".sh" or f.name.startswith("Dockerfile"):
            yield f


def main():
    bad = [p for f in files() for p in problems(f, f.read_text()) + (buildx_problems(f, f.read_text()) + kind_action_problems(f, f.read_text()) if f.suffix in (".yml", ".yaml") else [])]
    for p in bad:
        print("::error::" + p)
    return 1 if bad else 0


def self_test():
    P = pathlib.Path
    assert problems(P("w.yml"), "jobs:\n  j:\n    services:\n      reg:\n        image: registry:2.8.3\n"), "services image must fail"
    assert problems(P("w.yml"), "    container: golang:1.26"), "container shorthand must fail"
    assert problems(P("w.yml"), "    container:\n      image: golang:1.26"), "container image must fail"
    assert not problems(P("w.yml"), "    container: ${{ matrix.c }}")
    assert problems(P("a.sh"), "docker run -d mirror.gcr.io/library/busybox:1.37"), "a mirror reference needs its digest"
    assert problems(P("w.yml"), "    image: clickhouse/clickhouse-server:26.8-alpine")
    assert problems(P("w.yml"), "    image: busybox:1.37")
    assert problems(P("w.yml"), "    image: docker.io/alpine/k8s:1.36.5")
    assert not problems(P("w.yml"), "    image: mirror.gcr.io/clickhouse/clickhouse-server:26.8-alpine@sha256:0000000000000000000000000000000000000000000000000000000000000000")
    assert not problems(P("w.yml"), "    image: ghcr.io/x/y:1")
    assert problems(P("Dockerfile"), "FROM golang:1.26 AS b")
    assert not problems(P("Dockerfile"), "FROM mirror.gcr.io/library/golang:1.26@sha256:0000000000000000000000000000000000000000000000000000000000000000 AS b")
    assert problems(P("a.sh"), "docker run -d clickhouse/clickhouse-server:26.8-alpine")
    assert not problems(P("a.sh"), "docker run -d -p 9000:9000 mirror.gcr.io/clickhouse/clickhouse-server:26.8-alpine@sha256:0000000000000000000000000000000000000000000000000000000000000000")
    assert problems(P("a.sh"), 'node_image="${KIND_NODE_IMAGE:-kindest/node:v1.36.4}"')
    assert problems(P("a.sh"), "kind create cluster --name x")
    assert not problems(P("a.sh"), "kind create cluster --name x --image mirror.gcr.io/kindest/node:v1.37.0@sha256:0000000000000000000000000000000000000000000000000000000000000000")
    assert buildx_problems(P("w.yml"), "      - uses: docker/setup-buildx-action@v4\n      - run: x\n")
    assert not buildx_problems(P("w.yml"), "      - uses: docker/setup-buildx-action@v4\n        with:\n          driver-opts: image=mirror.gcr.io/moby/buildkit:buildx-stable-1@sha256:0000000000000000000000000000000000000000000000000000000000000000\n      - run: x\n")
    ka = "      - name: Install kind\n        uses: helm/kind-action@abc # v1\n        with:\n          install_only: true\n"
    assert kind_action_problems(P("w.yml"), ka), "kind-action without node_image must fail"
    assert kind_action_problems(P("w.yml"), ka + "          node_image: kindest/node:v1.37.0\n"), "a bare node_image must fail"
    assert not kind_action_problems(P("w.yml"), ka + "          node_image: mirror.gcr.io/kindest/node:v1.37.0@sha256:" + "0" * 64 + "\n      - run: x\n")
    print("check-hub-images self-test ok")
    return 0


if __name__ == "__main__":
    sys.exit(self_test() if "--self-test" in sys.argv else main())
