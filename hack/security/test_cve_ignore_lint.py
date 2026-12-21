#!/usr/bin/env python3
# Table-driven tests for cve_ignore_lint.py (ISI-8487, hardened per cursor review of PR #1154).
#
# Run:  python3 -m unittest hack.security.test_cve_ignore_lint   (from repo root)
#   or: python3 hack/security/test_cve_ignore_lint.py
#
# These test the lint LOGIC against synthetic fixtures via the lint_file(text=...) seam — they
# are deterministic (fixed `today`) and carry no dependency on the live .trivyignore/.grype.yaml
# state or on merge order. The live files are validated by the gate itself (the script run with
# no args in CI), not by a unit test whose pass/fail would drift with wall-clock and renewals.

import datetime as dt
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cve_ignore_lint as lint  # noqa: E402

TODAY = dt.date(2026, 12, 21)
GRYPE_RE = lint.GRYPE_ENTRY_RE


def lint_trivy(body):
    return lint.lint_file(".trivyignore", None, TODAY, text=body)


def lint_grype(body):
    return lint.lint_file(".grype.yaml", GRYPE_RE, TODAY, text=body)


# (name, body, expect_error_substrings, expect_clean) — all in .trivyignore bare-id shape.
TRIVY_CASES = [
    (
        "valid_dated_justified",
        "# CVE-2026-31789 expires:2027-01-14 justification:runtime-base-only openssl\nCVE-2026-31789\n",
        [],
        True,
    ),
    (
        "expired",
        "# CVE-2026-31789 expires:2026-12-01 justification:runtime-base-only openssl\nCVE-2026-31789\n",
        ["expired on 2026-12-01"],
        False,
    ),
    (
        "undated",
        "# CVE-2026-31789 justification:no expiry here\nCVE-2026-31789\n",
        ["lacks a preceding expires"],
        False,
    ),
    (
        "unjustified",
        "# CVE-2026-31789 expires:2027-01-14 no reason given\nCVE-2026-31789\n",
        ["lacks a preceding justification"],
        False,
    ),
    (
        "inherited_comment_consecutive_f3",
        # Second bare entry must NOT inherit the first entry's justification comment.
        "# CVE-2026-31789 expires:2027-01-14 justification:real one\n"
        "CVE-2026-31789\n"
        "CVE-9999-00001\n",
        ["CVE-9999-00001", "lacks a preceding justification"],
        False,
    ),
    (
        "inherited_comment_across_blank_c4b",
        # A blank line between comment and entry breaks "directly above".
        "# CVE-2026-31789 expires:2027-01-14 justification:openssl\n\n\nCVE-9999-22222\n",
        ["CVE-9999-22222", "lacks a preceding justification"],
        False,
    ),
    (
        "comment_id_mismatch_c4a",
        # Comment is about a DIFFERENT id than the entry it sits above.
        "# CVE-2026-00001 expires:2027-01-14 justification:about a different cve\nCVE-9999-11111\n",
        ["CVE-9999-11111", "different id", "CVE-2026-00001"],
        False,
    ),
    (
        "malformed_date",
        "# CVE-2026-31789 expires:2027-13-99 justification:bad date\nCVE-2026-31789\n",
        ["malformed expiry date"],
        False,
    ),
    (
        "warn_window_is_clean",
        # 5 days out: a warning, not an error — still exit clean.
        "# CVE-2026-31789 expires:2026-12-26 justification:renew soon\nCVE-2026-31789\n",
        [],
        True,
    ),
]


class TrivyIgnoreLint(unittest.TestCase):
    def test_single_file_cases(self):
        for name, body, expect_subs, expect_clean in TRIVY_CASES:
            with self.subTest(case=name):
                errors, warnings, _ = lint_trivy(body)
                if expect_clean:
                    self.assertEqual(errors, [], f"{name}: expected no errors, got {errors}")
                else:
                    self.assertTrue(errors, f"{name}: expected errors, got none")
                for sub in expect_subs:
                    self.assertTrue(
                        any(sub in e for e in errors),
                        f"{name}: expected an error containing {sub!r}; errors={errors}",
                    )

    def test_warn_window_emits_warning(self):
        errors, warnings, _ = lint_trivy(
            "# CVE-2026-31789 expires:2026-12-26 justification:renew soon\nCVE-2026-31789\n"
        )
        self.assertEqual(errors, [])
        self.assertTrue(any("within 7 days" in w for w in warnings))

    def test_missing_file_is_error(self):
        errors, warnings, _ = lint.lint_file("/nonexistent/.trivyignore", None, TODAY)
        self.assertTrue(any("missing" in e for e in errors))


class GrypeEntryShape(unittest.TestCase):
    def test_first_key_rule_clean(self):
        body = (
            "ignore:\n"
            "  # CVE-2026-111497 expires:2027-01-21 justification:node runtime base\n"
            "  - vulnerability: CVE-2026-111497\n"
        )
        errors, _, _ = lint_grype(body)
        self.assertEqual(errors, [], f"clean grype rule should pass; errors={errors}")

    def test_inherited_comment_f3(self):
        body = (
            "ignore:\n"
            "  # CVE-2026-111497 expires:2027-01-21 justification:node runtime base\n"
            "  - vulnerability: CVE-2026-111497\n"
            "  - vulnerability: CVE-9999-00002\n"
        )
        errors, _, _ = lint_grype(body)
        self.assertTrue(
            any("CVE-9999-00002" in e and "justification" in e for e in errors),
            f"second grype entry must not inherit; errors={errors}",
        )

    def test_non_first_key_rule_is_linted_c3(self):
        # `vulnerability:` as a later key of a multi-key rule must still be caught — undated and
        # unjustified here, so it must error rather than slip through silently.
        body = (
            "ignore:\n"
            "  - fix-state: fixed\n"
            "    vulnerability: CVE-9999-44444\n"
        )
        errors, _, entries = lint_grype(body)
        self.assertTrue(
            any("CVE-9999-44444" in e for e in errors),
            f"non-first-key grype rule must be linted; errors={errors}",
        )
        self.assertIn("CVE-9999-44444", [e[0] for e in entries],
                      "non-first-key rule must also feed the parity pass")


class CrossFileParity(unittest.TestCase):
    def _parity(self, trivy_body, grype_body):
        _, _, te = lint_trivy(trivy_body)
        _, _, ge = lint_grype(grype_body)
        return lint.cross_file_parity([(".trivyignore", te), (".grype.yaml", ge)])

    def test_desync_errors_and_recommends_earlier(self):
        trivy = "# CVE-2026-31789 expires:2027-01-14 justification:openssl base\nCVE-2026-31789\n"
        grype = (
            "ignore:\n"
            "  # CVE-2026-31789 expires:2027-01-21 justification:openssl base\n"
            "  - vulnerability: CVE-2026-31789\n"
        )
        errors = self._parity(trivy, grype)
        self.assertTrue(
            any("desync" in e and "CVE-2026-31789" in e for e in errors),
            f"expected desync error; errors={errors}",
        )
        # C5-2: nudge toward the earlier (conservative) date, not the extended one.
        self.assertTrue(any("earlier date (2027-01-14)" in e for e in errors),
                        f"desync error should recommend the earlier date; errors={errors}")

    def test_in_parity_clean(self):
        trivy = "# CVE-2026-31789 expires:2027-01-14 justification:openssl base\nCVE-2026-31789\n"
        grype = (
            "ignore:\n"
            "  # CVE-2026-31789 expires:2027-01-14 justification:openssl base\n"
            "  - vulnerability: CVE-2026-31789\n"
        )
        self.assertEqual(self._parity(trivy, grype), [])

    def test_same_file_duplicate_desync_c5_1(self):
        # Two entries for one id in the SAME file with different dates must also be flagged.
        trivy = (
            "# CVE-2026-31789 expires:2027-01-14 justification:openssl base\nCVE-2026-31789\n"
            "# CVE-2026-31789 expires:2027-02-01 justification:openssl base dup\nCVE-2026-31789\n"
        )
        _, _, te = lint_trivy(trivy)
        errors = lint.cross_file_parity([(".trivyignore", te)])
        self.assertTrue(
            any("desync" in e and "CVE-2026-31789" in e for e in errors),
            f"same-file duplicate disagreement must be flagged; errors={errors}",
        )

    def test_trivy_only_id_not_flagged(self):
        # A clusterctl id present ONLY in .trivyignore (the F1 coverage gap) is not a parity error.
        trivy = "# CVE-2026-55555 expires:2027-01-14 justification:clusterctl vendored\nCVE-2026-55555\n"
        grype = (
            "ignore:\n"
            "  # CVE-2026-31789 expires:2027-01-14 justification:openssl base\n"
            "  - vulnerability: CVE-2026-31789\n"
        )
        self.assertEqual(self._parity(trivy, grype), [])


class EndToEndPathBranch(unittest.TestCase):
    """One real-file-reading pass through run(), so the path branch isn't untested."""

    def test_run_reads_files_and_parity(self):
        import tempfile
        trivy = "# CVE-2026-31789 expires:2027-01-14 justification:openssl base\nCVE-2026-31789\n"
        grype = (
            "ignore:\n"
            "  # CVE-2026-31789 expires:2027-01-21 justification:openssl base\n"
            "  - vulnerability: CVE-2026-31789\n"
        )
        with tempfile.TemporaryDirectory() as tmp:
            tp = os.path.join(tmp, ".trivyignore")
            gp = os.path.join(tmp, ".grype.yaml")
            with open(tp, "w", encoding="utf-8") as fh:
                fh.write(trivy)
            with open(gp, "w", encoding="utf-8") as fh:
                fh.write(grype)
            errors, warnings = lint.run([(tp, None), (gp, GRYPE_RE)], TODAY)
            self.assertTrue(any("desync" in e for e in errors))


if __name__ == "__main__":
    unittest.main(verbosity=2)
