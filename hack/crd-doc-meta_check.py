#!/usr/bin/env python3
"""Self-check for hack/crd-doc-meta.yaml (ISI-8505).

Validates that every minimal example in the sidecar is a schema-valid instance of
its CRD (config/crd/bases), so the "minimal valid YAML example" on each generated
reference page really is valid. Fails loudly on the first bad example.

Run: python3 hack/crd-doc-meta_check.py
"""
from __future__ import annotations

import sys
from pathlib import Path

import yaml
from jsonschema import Draft4Validator

REPO = Path(__file__).resolve().parent.parent
BASES = REPO / "config" / "crd" / "bases"
META = REPO / "hack" / "crd-doc-meta.yaml"


def crd_schema_by_singular() -> dict:
    out = {}
    for b in BASES.glob("ksquad.io_*.yaml"):
        d = yaml.safe_load(b.read_text())
        spec = d["spec"]
        out[spec["names"]["singular"]] = spec["versions"][0]["schema"]["openAPIV3Schema"]
    return out


def main() -> int:
    meta = yaml.safe_load(META.read_text())
    schemas = crd_schema_by_singular()
    failures = []
    for singular, entry in meta.items():
        schema = schemas.get(singular)
        if schema is None:
            failures.append(f"{singular}: no CRD base found")
            continue
        try:
            obj = yaml.safe_load(entry["example"])
        except yaml.YAMLError as e:
            failures.append(f"{singular}: example is not valid YAML: {e}")
            continue
        errs = sorted(Draft4Validator(schema).iter_errors(obj), key=lambda e: e.path)
        for e in errs:
            loc = "/".join(str(p) for p in e.path) or "<root>"
            failures.append(f"{singular}: {loc}: {e.message}")
    if failures:
        print("CRD doc example validation FAILED:")
        for f in failures:
            print(f"  - {f}")
        return 1
    print(f"OK: all {len(meta)} minimal examples validate against their CRD schema")
    return 0


if __name__ == "__main__":
    sys.exit(main())
