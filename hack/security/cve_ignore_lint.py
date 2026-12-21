#!/usr/bin/env python3
# cve_ignore_lint.py — the expiry/justification gate for the curated CVE escape hatches
# (.trivyignore + .grype.yaml), extracted from the inlined `trivyignore (expiry lint)` step
# in .github/workflows/security.yml so it is unit-testable (ISI-8487, cursor #1151 follow-up).
#
# Discipline enforced (reviewed-like-code, Story 14.4 / ISI-2245 §6.2; ISI-7285 for .grype.yaml):
#   * Every live suppression entry MUST have, on the comment line DIRECTLY above it, BOTH an
#     `expires:YYYY-MM-DD` date and a `justification:` clause.
#   * No entry may be past its `expires:` date (expired suppression == gate failure).
#   * A comment-only `expires:` marker is itself linted (a stale marker fails even if formatted
#     as prose).
#   * (ISI-8487 F3) A justification comment is consumed by the entry directly below it and does
#     NOT leak down to a later bare entry — `prev_comment` is reset after each entry line so an
#     undated/unjustified suppression can never inherit the block above it and pass.
#   * (ISI-8487 F2) A CVE id suppressed in BOTH files must carry the SAME `expires:` date in each.
#     This catches the 7-day cross-file desync ISI-8470 fixed by hand (the grype mirror lagging
#     the .trivyignore renewal) before it can reappear green.
#
# Exit code is 0 when clean (warnings allowed), 1 when any entry is expired / undated /
# unjustified / malformed / cross-file-desynced. Warnings (expiry within WARN_WINDOW) never fail.
#
# Usage:  python3 hack/security/cve_ignore_lint.py [file ...]
# With no args it lints the two canonical files relative to the repo root (cwd).

import datetime as dt
import re
import sys

# Fail-soft lead-time: warn (never fail) when an entry is within this many days of expiry, so the
# weekly Monday cron announces the deadline instead of the gate flipping red cold on a PR days
# later (ISI-4695). Tune here.
WARN_WINDOW = dt.timedelta(days=7)

EXPIRES_RE = re.compile(r"expires:(\d{4}-\d{2}-\d{2})")
DATE_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")

# A vulnerability id token: CVE-…, GHSA-…, GO-…, or a bare Trivy numeric/AVD id.
ID_RE = re.compile(r"(CVE-\d{4}-\d+|GHSA-[0-9a-z]{4}-[0-9a-z]{4}-[0-9a-z]{4}|GO-\d{4}-\d+|AVD-[A-Z0-9-]+|\b\d{4,7}\b)")

# The structured (non-bare-number) id forms. Used for the comment-id↔entry-id parity check
# (ISI-8487, cursor #1154 C4a) where matching bare numbers against a comment could collide with
# the expiry date's digits; a Trivy bare-numeric entry simply skips that cross-check.
STRUCTURED_ID_RE = re.compile(r"CVE-\d{4}-\d+|GHSA-[0-9a-z]{4}-[0-9a-z]{4}-[0-9a-z]{4}|GO-\d{4}-\d+|AVD-[A-Z0-9-]+")

# Matches a .grype.yaml `vulnerability:` rule key whether it is the list item's first key
# (`- vulnerability: CVE-…`) or a later key under a multi-key rule (`    vulnerability: CVE-…`
# beneath `- fix-state: fixed`). Anchoring only on `^-` (cursor #1154 C3) let a non-first-key
# rule slip the gate entirely — unjustified, undated, and invisible to the parity pass.
GRYPE_ENTRY_RE = re.compile(r"^-?\s*(vulnerability|vulnerabilities):")

# Per-file shape. `entry_re` identifies a live suppression line:
#   * .trivyignore keeps its stricter "any stray non-comment line is an entry" reading (None).
#   * .grype.yaml entries are the "vulnerability:" ignore rules, so YAML keys (ignore:, future
#     config) are structurally skipped.
FILES = [
    (".trivyignore", None),
    (".grype.yaml", GRYPE_ENTRY_RE),
]


def _entry_id(line):
    """Extract the vulnerability id from a live entry line, or None if it carries no id.

    .grype.yaml entries read `vulnerability: CVE-…` (optionally list-prefixed); .trivyignore
    entries are the bare id.
    """
    m = re.match(r"-?\s*vulnerabilit(?:y|ies):\s*(\S+)", line)
    token = m.group(1) if m else line.split()[0] if line.split() else ""
    idm = ID_RE.search(token)
    return idm.group(1) if idm else None


def _comment_id(comment):
    """The structured id a justification comment is about, or None."""
    if not comment:
        return None
    m = STRUCTURED_ID_RE.search(comment)
    return m.group(0) if m else None


def lint_file(path, entry_re, today, text=None):
    """Lint one escape-hatch file.

    Returns (errors, warnings, entries) where `entries` is a list of
    (vuln_id, line_no, expires_date_or_None) for every live suppression, used for the
    cross-file parity pass.
    """
    if text is None:
        try:
            with open(path, encoding="utf-8") as fh:
                text = fh.read()
        except FileNotFoundError:
            return (
                [f"{path}: missing — the curated CVE escape hatch must exist "
                 "(seeded empty is fine; absent is not)."],
                [],
                [],
            )

    lines = text.splitlines()
    file_errors = []
    file_warnings = []
    entries = []
    prev_comment = None
    for i, raw in enumerate(lines, 1):
        line = raw.strip()
        if line.startswith("#"):
            prev_comment = line
            # Even a comment-only expiry marker must not be stale — an expired suppression is a
            # gate failure no matter how it is formatted.
            for m in EXPIRES_RE.finditer(line):
                d = m.group(1)
                try:
                    parsed = dt.date.fromisoformat(d) if DATE_RE.match(d) else None
                except ValueError:
                    parsed = None
                if parsed is None:
                    file_errors.append(f"{path} line {i}: malformed expiry date '{d}'")
                elif parsed < today:
                    file_errors.append(f"{path} line {i}: entry expired on {d} — remove, renew, or re-justify")
                elif parsed < today + WARN_WINDOW:
                    file_warnings.append(f"{path} line {i}: entry expires on {d} (within 7 days) — renew before it gates the fleet")
            continue
        if not line:
            # A blank line breaks the "directly above" relationship: a justification comment does
            # not reach an entry separated from it by whitespace (cursor #1154 C4b).
            prev_comment = None
            continue
        if entry_re is not None and not entry_re.match(line):
            continue
        # A live suppression entry. It is only valid when the comment line directly above it
        # carries BOTH an expiry date and a written justification.
        if prev_comment is None or "justification:" not in prev_comment:
            file_errors.append(f"{path} line {i}: '{line}' lacks a preceding justification: comment")
        expires = None
        if prev_comment is None or not EXPIRES_RE.search(prev_comment):
            file_errors.append(f"{path} line {i}: '{line}' lacks a preceding expires:YYYY-MM-DD date")
        else:
            expires = EXPIRES_RE.search(prev_comment).group(1)
        vuln_id = _entry_id(line)
        # The justification must be about THIS id — a renewal must not carry a comment forward
        # whose id (and reasoning) is for a different CVE (cursor #1154 C4a). Only compared when
        # both sides carry a structured id, so Trivy bare-numeric entries are exempt.
        if vuln_id is not None and STRUCTURED_ID_RE.fullmatch(vuln_id):
            cid = _comment_id(prev_comment)
            if cid is not None and cid != vuln_id:
                file_errors.append(
                    f"{path} line {i}: entry '{vuln_id}' sits under a justification written for "
                    f"a different id '{cid}' — the comment must name the id it suppresses"
                )
        if vuln_id is not None:
            entries.append((vuln_id, i, expires))
        # ISI-8487 F3: consume the justification — it belongs to THIS entry only. Without this
        # reset the next bare entry inherits this comment's expires:/justification: and passes.
        prev_comment = None
    return file_errors, file_warnings, entries


def cross_file_parity(per_file_entries):
    """ISI-8487 F2: a vuln id must hold ONE expires: date everywhere it is suppressed.

    Any disagreement is an error, whether the two entries live in different files (the ISI-8470
    mirror-desync class) or in the same file twice (cursor #1154 C5-1 — no same-file exemption).
    ISO dates sort lexically, so the error nudges the renewal toward the EARLIER date: restoring
    parity by pushing the earlier date forward silently extends a live suppression on bookkeeping
    rather than re-verification, which is exactly what produced the #1151 desync (cursor #1154 C5-2).
    """
    errors = []
    seen = {}  # id -> (path, line, expires)
    for path, entries in per_file_entries:
        for vuln_id, line_no, expires in entries:
            if expires is None:
                continue  # already flagged as undated by lint_file
            if vuln_id in seen:
                o_path, o_line, o_expires = seen[vuln_id]
                if o_expires != expires:
                    earlier = min(o_expires, expires)
                    errors.append(
                        f"expiry desync for {vuln_id}: "
                        f"{o_path} line {o_line} expires:{o_expires} vs "
                        f"{path} line {line_no} expires:{expires} — every suppression of an id must "
                        f"share one date; renew both to the earlier date ({earlier}) unless each "
                        f"carrier was independently re-verified to the later one"
                    )
            else:
                seen[vuln_id] = (path, line_no, expires)
    return errors


def run(files, today):
    """Pure entry point: returns (errors, warnings)."""
    errors = []
    warnings = []
    per_file_entries = []
    for path, entry_re in files:
        fe, fw, entries = lint_file(path, entry_re, today)
        errors.extend(fe)
        warnings.extend(fw)
        per_file_entries.append((path, entries))
    errors.extend(cross_file_parity(per_file_entries))
    return errors, warnings


def main(argv):
    if len(argv) > 1:
        # Explicit paths: apply the .grype.yaml entry shape to *.yaml/*.yml, trivyignore reading
        # otherwise, so ad-hoc invocations lint the right way.
        files = [
            (p, GRYPE_ENTRY_RE if p.endswith((".yaml", ".yml")) else None)
            for p in argv[1:]
        ]
    else:
        files = FILES

    errors, warnings = run(files, dt.date.today())

    for w in warnings:
        print(f"::warning::cve-ignore-lint: {w}")
    if errors:
        for e in errors:
            print(f"::error::cve-ignore-lint: {e}")
        return 1
    msg = "cve-ignore lint: no entries past expiry, every entry justified and dated, cross-file dates in parity."
    if warnings:
        msg += f" ({len(warnings)} entr{'y' if len(warnings) == 1 else 'ies'} expiring within 7 days — renew soon.)"
    print(msg)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
