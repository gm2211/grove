#!/usr/bin/env python3
"""Moves the pins in this directory to the latest Specify release and the tools it was checked with.

    images/formal-tools/update.py [--specify X.Y.Z]

Specify's release names its own archive's SHA-256, and its reusable workflow (formal.yml) and
LemmaScript installer name the version and the linux/amd64 SHA-256 of every tool its gate runs. This
takes those versions, downloads a tool's archive for each platform only when its version changed,
and refuses one whose linux/amd64 hash is not the one Specify names. The arm64 archives, which
Specify does not name, are pinned to what the same release serves now. Nothing downloaded is run.

Prints the new Specify version, or nothing when every pin was already current. Run by
.github/workflows/formal-tools.yml every day; needs python3 and npm.
"""

import argparse
import base64
import hashlib
import json
import pathlib
import re
import subprocess
import sys
import tarfile
import tempfile
import urllib.request

HERE = pathlib.Path(__file__).resolve().parent
GITHUB = "https://github.com"
TRIPLES = {
    "linux_amd64": "x86_64-unknown-linux-gnu",
    "linux_arm64": "aarch64-unknown-linux-gnu",
    "darwin_arm64": "aarch64-apple-darwin",
}


def fail(message):
    sys.exit(f"update.py: {message}")


def get(url):
    with urllib.request.urlopen(url, timeout=60) as r:
        return r.read().decode()


def download_hash(url):
    digest = hashlib.sha256()
    print(f"hashing {url}", file=sys.stderr)
    with urllib.request.urlopen(url, timeout=60) as r:
        while chunk := r.read(1 << 20):
            digest.update(chunk)
    return digest.hexdigest()


def read_pins(tool):
    lines = (HERE / "pins" / f"{tool}.env").read_text().splitlines()
    return dict(line.split("=", 1) for line in lines if line and not line.startswith("#"))


def write_pins(tool, values):
    """Replaces values in place, so the comments and the order stay."""
    path = HERE / "pins" / f"{tool}.env"
    out, left = [], dict(values)
    for line in path.read_text().splitlines():
        key = line.split("=", 1)[0]
        out.append(f"{key}={left.pop(key)}" if key in left else line)
    if left:
        fail(f"pins/{tool}.env has no line for {', '.join(left)}")
    for value in values.values():
        if not re.fullmatch(r"[A-Za-z0-9._+-]+", value):
            fail(f"unusable value {value!r} for {tool}")
    path.write_text("\n".join(out) + "\n")


def one(pattern, text, what):
    found = re.search(pattern, text, re.M | re.S)
    if not found:
        fail(f"cannot find {what} in this Specify release; its layout changed")
    return found.group(1)


def workflow_input(workflow, name):
    return one(rf"^      {re.escape(name)}:\n(?:        [^\n]*\n)*?        default: '?([^\s']+)'?$", workflow, name)


def as_tuple(version):
    return tuple(int(n) for n in version.split("."))


def repin(tool, version, urls, named, extra=None):
    """Pins tool to version: urls maps a pin key to its archive, named is (key, SHA-256 Specify names)."""
    if read_pins(tool)["VERSION"] == version:
        if named and read_pins(tool)[named[0]] != named[1]:
            fail(f"Specify names another SHA-256 for {tool} {version} than pins/{tool}.env")
        return
    values = {key: download_hash(url) for key, url in urls.items()}
    if named and values[named[0]] != named[1]:
        fail(f"{tool} {version}: downloaded {values[named[0]]}, Specify names {named[1]}")
    write_pins(tool, {"VERSION": version, **values, **(extra or {})})


def update_npm(wanted, integrities):
    path = HERE / "npm" / "package.json"
    package = json.loads(path.read_text())
    if package["dependencies"] != wanted:
        package["dependencies"] = wanted
        path.write_text(json.dumps(package, indent=2) + "\n")
        subprocess.run(
            ["npm", "install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund"],
            cwd=HERE / "npm",
            check=True,
            stdout=sys.stderr,
        )
    lock = json.loads((HERE / "npm" / "package-lock.json").read_text())
    for name, integrity in integrities.items():
        got = lock["packages"][f"node_modules/{name}"]["integrity"]
        if got != integrity:
            fail(f"npm serves {name} with integrity {got}, Specify names {integrity}")


def quint_evaluator_version(quint, integrity):
    """The evaluator release a Quint package downloads on first use."""
    url = f"https://registry.npmjs.org/@informalsystems/quint/-/quint-{quint}.tgz"
    with tempfile.TemporaryFile() as f:
        with urllib.request.urlopen(url, timeout=60) as r:
            data = r.read()
        if "sha512-" + base64.b64encode(hashlib.sha512(data).digest()).decode() != integrity:
            fail(f"Quint {quint} does not match the integrity Specify names")
        f.write(data)
        f.seek(0)
        with tarfile.open(fileobj=f, mode="r:gz") as tar:
            source = tar.extractfile("package/dist/src/rust/binaryManager.js").read().decode()
    return one(r"QUINT_EVALUATOR_VERSION = '(v[0-9.]+)'", source, "Quint's evaluator version")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--specify", help="a Specify version instead of the latest release")
    want = parser.parse_args().specify

    before = {p: p.read_bytes() for p in [*(HERE / "pins").iterdir(), *(HERE / "npm").glob("package*.json")]}
    where = f"download/v{want}" if want else "latest/download"
    sums = get(f"{GITHUB}/gm2211/specify/releases/{where}/SHA256SUMS")
    found = re.search(r"^([0-9a-f]{64})\s+\*?specify-([0-9]+\.[0-9]+\.[0-9]+)\.tgz$", sums, re.M)
    if not found:
        fail("the Specify release names no specify-X.Y.Z.tgz in its SHA256SUMS")
    sha, version = found.groups()
    pinned = read_pins("specify")
    if not want and as_tuple(version) < as_tuple(pinned["VERSION"]):
        fail(f"the latest Specify release is {version}, older than the pinned {pinned['VERSION']}")
    if version == pinned["VERSION"] and sha != pinned["SHA256"]:
        fail(f"Specify {version}'s archive changed after it was pinned")
    write_pins("specify", {"VERSION": version, "SHA256": sha})

    raw = f"https://raw.githubusercontent.com/gm2211/specify/v{version}"
    workflow = get(f"{raw}/.github/workflows/formal.yml")
    lemma = get(f"{raw}/scripts/install-lemmascript.sh")
    installer = get(f"{raw}/src/actions/install.rs")

    v = workflow_input(workflow, "lean-version")
    lean = f"{GITHUB}/leanprover/lean4/releases/download/v{v}/lean-{v}"
    # Specify names the hash of this same linux archive.
    repin(
        "lean",
        v,
        {
            "SHA256_linux_amd64": f"{lean}-linux.tar.zst",
            "SHA256_linux_arm64": f"{lean}-linux_aarch64.tar.zst",
            "SHA256_darwin_arm64": f"{lean}-darwin_aarch64.tar.zst",
        },
        ("SHA256_linux_amd64", workflow_input(workflow, "lean-sha256")),
    )

    v = workflow_input(workflow, "apalache-version")
    repin(
        "apalache",
        v,
        {"SHA256": f"{GITHUB}/apalache-mc/apalache/releases/download/v{v}/apalache.tgz"},
        ("SHA256", workflow_input(workflow, "apalache-sha256")),
    )

    v = workflow_input(workflow, "ael-version")
    ael = f"{GITHUB}/0xff-ai/ael/releases/download/v{v}/ael"
    repin(
        "ael",
        v,
        {f"SHA256_{p}": f"{ael}-{t}.tar.gz" for p, t in TRIPLES.items()},
        ("SHA256_linux_amd64", workflow_input(workflow, "ael-sha256")),
    )

    v = workflow_input(workflow, "verus-version")
    verus = f"{GITHUB}/verus-lang/verus/releases/download/release/{v}/verus-{v}"
    rust = workflow_input(workflow, "verus-rust-toolchain")
    repin(
        "verus",
        v,
        {
            "SHA256_linux_amd64": f"{verus}-x86-linux.zip",
            "SHA256_linux_arm64": f"{verus}-arm64-linux.zip",
            "SHA256_darwin_arm64": f"{verus}-arm64-macos.zip",
        },
        ("SHA256_linux_amd64", workflow_input(workflow, "verus-sha256")),
        {"RUST_TOOLCHAIN": rust},
    )

    v = one(r"^dafny_version=([0-9.]+)$", lemma, "Dafny's version")
    dafny = f"{GITHUB}/dafny-lang/dafny/releases/download/v{v}/dafny-{v}"
    repin(
        "dafny",
        v,
        {
            "SHA256_linux_amd64": f"{dafny}-x64-ubuntu-22.04.zip",
            "SHA256_linux_arm64": f"https://api.nuget.org/v3-flatcontainer/dafny/{v}/dafny.{v}.nupkg",
            "SHA256_darwin_arm64": f"{dafny}-arm64-macos-13.zip",
        },
        ("SHA256_linux_amd64", one(r"^dafny_sha256=([0-9a-f]{64})$", lemma, "Dafny's SHA-256")),
    )

    quint = workflow_input(workflow, "quint-version")
    quint_integrity = workflow_input(workflow, "quint-integrity")
    npm_before = json.loads((HERE / "npm" / "package.json").read_text())["dependencies"]
    lemmascript = one(r"^lemmascript_version=([0-9.]+)$", lemma, "LemmaScript's version")
    update_npm(
        {
            "@fission-ai/openspec": one(r"@fission-ai/openspec@([0-9.]+)", installer, "OpenSpec's version"),
            "@informalsystems/quint": quint,
            "lemmascript": lemmascript,
        },
        {
            "@informalsystems/quint": quint_integrity,
            "lemmascript": "sha512-" + one(r"^expected='([^']+)'$", lemma, "LemmaScript's integrity"),
        },
    )
    if npm_before["@informalsystems/quint"] != quint:
        v = quint_evaluator_version(quint, quint_integrity)
        base = f"{GITHUB}/informalsystems/quint/releases/download/evaluator%2F{v}/quint_evaluator"
        repin("quint-evaluator", v, {f"SHA256_{p}": f"{base}-{t}.tar.gz" for p, t in TRIPLES.items()}, None)

    if any(p.read_bytes() != data for p, data in before.items()):
        print(version)


if __name__ == "__main__":
    main()
