#!/usr/bin/env python3
"""verify-quickstart-smoke-sync.py — bind the published quickstart to the locked smoke lane.

ISI-8508 (ISI-8503 D4): the quickstart in docs/getting-started/quickstart.md documents a
credit-free install path, and hack/getting-started-smoke.sh runs that same path verbatim on a
throwaway cluster in CI (getting-started-smoke.yml). The smoke script is PARAMETERISED — it uses
shell vars (RELEASE, CRDS_CHART, SQUAD, ...) whose `${VAR:-default}` defaults are the literal
identifiers a reader copy-pastes from the doc. If a default drifts on one side only (someone
renames a chart path, flips the catalog flag, or bumps the example squad in the script but not the
doc, or vice-versa), the documented commands silently stop matching the lane CI proves green.

This guard binds the two so they cannot diverge, in BOTH directions:

  script -> doc : every canonical identifier the locked script runs (chart paths, release names,
                  namespaces, example squad, the defaultCatalog flag, model, timeout) must appear
                  literally in the doc's smoke-sync region.  Catches "script changed, doc stale".

  doc -> script : every `helm upgrade --install <rel> <chart>` and `kubectl apply -f <squad>` inside
                  the doc's smoke-sync region must use a (release, chart) / squad the script
                  actually uses.  Catches "doc shows a command the lane never runs".

The bound region is delimited in the doc by `<!-- smoke-sync:begin -->` / `<!-- smoke-sync:end -->`
so the doc's heavier control-plane / Gateway sections (which the credit-free lane does NOT run) are
deliberately out of scope.

Pure stdlib; no cluster, no toolchain. Exit 0 = in sync, exit 1 = drift (with a specific reason).
"""
from __future__ import annotations

import pathlib
import re
import sys

REPO = pathlib.Path(__file__).resolve().parent.parent
SCRIPT = REPO / "hack" / "getting-started-smoke.sh"
DOC = REPO / "docs" / "getting-started" / "quickstart.md"

BEGIN = "<!-- smoke-sync:begin"
END = "<!-- smoke-sync:end -->"


def fail(msg: str) -> "NoReturn":  # type: ignore[valid-type]
    print(f"QUICKSTART<->SMOKE DRIFT: {msg}", file=sys.stderr)
    print(
        "\nThe quickstart's smoke-sync region and hack/getting-started-smoke.sh must agree.\n"
        "Edit docs/getting-started/quickstart.md and hack/getting-started-smoke.sh together,\n"
        "then re-run: make verify-quickstart-sync",
        file=sys.stderr,
    )
    sys.exit(1)


def script_default(text: str, var: str) -> str:
    """Return the default of a `VAR="${VAR:-default}"` assignment in the smoke script."""
    m = re.search(rf'^{var}="\$\{{{var}:-([^}}]*)\}}"', text, re.MULTILINE)
    if not m:
        fail(f"could not find default for ${var} in {SCRIPT.name} (script restructured?)")
    return m.group(1)


def main() -> None:
    if not SCRIPT.exists():
        fail(f"{SCRIPT} not found")
    if not DOC.exists():
        fail(f"{DOC} not found")

    script = SCRIPT.read_text()
    doc_full = DOC.read_text()

    # --- carve out the bound region from the doc ------------------------------------------
    bi = doc_full.find(BEGIN)
    ei = doc_full.find(END)
    if bi == -1 or ei == -1 or ei < bi:
        fail(
            f"the smoke-sync markers ({BEGIN} ... {END}) are missing or out of order in "
            f"{DOC.name} — the guard cannot tell which commands are the credit-free lane"
        )
    region = doc_full[bi:ei]

    # --- the locked identifiers the script actually runs --------------------------------
    defaults = {
        "CRDS_RELEASE": script_default(script, "CRDS_RELEASE"),
        "CRDS_CHART": script_default(script, "CRDS_CHART"),
        "CRDS_NS": script_default(script, "CRDS_NS"),
        "RELEASE": script_default(script, "RELEASE"),
        "CHART": script_default(script, "CHART"),
        "CP_NS": script_default(script, "CP_NS"),
        "SQUAD": script_default(script, "SQUAD"),
        "CRD_TIMEOUT": script_default(script, "CRD_TIMEOUT"),
    }
    # DEFAULT_MODEL is inlined as ${DEFAULT_MODEL:-claude-sonnet-4} in the helm --set.
    mm = re.search(r"modelConfig\.default\.model=\$\{DEFAULT_MODEL:-([^}]*)\}", script)
    if not mm:
        fail("could not find the modelConfig.default.model --set in the smoke script")
    default_model = mm.group(1)

    # Sanity: the script must really use these vars the way the doc documents them, else the
    # binding is vacuous. Assert the two installs, the catalog flag, and the apply are present.
    for needle in (
        'helm upgrade --install "$CRDS_RELEASE" "$CRDS_CHART"',
        'helm upgrade --install "$RELEASE" "$CHART"',
        "--set tools.defaultCatalog.enabled=true",
        'kubectl apply -f "$SQUAD"',
    ):
        if needle not in script:
            fail(f"the smoke script no longer contains `{needle}` — binding would be vacuous")

    # --- direction script -> doc: every canonical identifier must appear in the doc region ---
    required_in_doc = {
        f"CRDs chart ({defaults['CRDS_CHART']})": defaults["CRDS_CHART"],
        f"CRDs release ({defaults['CRDS_RELEASE']})": defaults["CRDS_RELEASE"],
        f"CRDs namespace ({defaults['CRDS_NS']})": defaults["CRDS_NS"],
        f"control-plane chart ({defaults['CHART']})": defaults["CHART"],
        f"control-plane release ({defaults['RELEASE']})": defaults["RELEASE"],
        f"control-plane namespace ({defaults['CP_NS']})": defaults["CP_NS"],
        f"example squad ({defaults['SQUAD']})": defaults["SQUAD"],
        f"CRD timeout ({defaults['CRD_TIMEOUT']})": defaults["CRD_TIMEOUT"],
        f"default model ({default_model})": default_model,
        "defaultCatalog flag": "tools.defaultCatalog.enabled=true",
    }
    for label, token in required_in_doc.items():
        if token not in region:
            fail(
                f"the smoke lane uses {label} but `{token}` does not appear in the quickstart's "
                f"smoke-sync region — the doc is stale relative to {SCRIPT.name}"
            )

    # --- direction doc -> script: doc commands must not introduce unknown charts/releases/squads --
    known_charts = {defaults["CRDS_CHART"], defaults["CHART"]}
    known_releases = {defaults["CRDS_RELEASE"], defaults["RELEASE"]}

    for rel, chart in re.findall(
        r"helm upgrade --install\s+(\S+)\s+(\S+)", region
    ):
        if rel not in known_releases:
            fail(
                f"the quickstart's smoke-sync region installs release `{rel}`, which the locked "
                f"lane never uses (lane releases: {sorted(known_releases)})"
            )
        if chart not in known_charts:
            fail(
                f"the quickstart's smoke-sync region installs chart `{chart}`, which the locked "
                f"lane never uses (lane charts: {sorted(known_charts)})"
            )

    for squad in re.findall(r"kubectl apply -f\s+(\S+)", region):
        if squad != defaults["SQUAD"]:
            fail(
                f"the quickstart's smoke-sync region applies `{squad}`, but the locked lane applies "
                f"`{defaults['SQUAD']}`"
            )

    print(
        "OK: docs/getting-started/quickstart.md smoke-sync region is in sync with "
        "hack/getting-started-smoke.sh\n"
        f"     (charts {sorted(known_charts)}, releases {sorted(known_releases)}, "
        f"squad {defaults['SQUAD']}, model {default_model}, timeout {defaults['CRD_TIMEOUT']})."
    )


if __name__ == "__main__":
    main()
