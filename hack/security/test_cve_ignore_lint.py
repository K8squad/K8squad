#!/usr/bin/env python3
# Table-driven tests for cve_ignore_lint.py (ISI-8487).
#
# Run:  python3 -m unittest hack.security.test_cve_ignore_lint   (from repo root)
#   or: python3 hack/security/test_cve_ignore_lint.py
#
# Covers the cases the inlined lint could not be tested against before extraction:
# expired / undated / unjustified / inherited-comment (F3) / malformed-date / valid, plus the
# cross-file parity gate (F2) in desync and in-parity forms.

import datetime as dt
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cve_ignore_lint as lint  # noqa: E402

TODAY = dt.date(2026, 12, 21)
GRYPE_RE = lint.FILES[1][1]


def _write(tmpdir, name, body):
    path = os.path.join(tmpdir, name)
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(body)
    return path


# Each case: (name, trivyignore_body, grype_body, expect_error_substrings, expect_clean)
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
        "inherited_comment_f3",
        # Second bare entry must NOT inherit the first entry's justification comment.
        "# CVE-2026-31789 expires:2027-01-14 justification:real one\n"
        "CVE-2026-31789\n"
        "CVE-9999-00001\n",
        ["CVE-9999-00001", "lacks a preceding justification"],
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
                with tempfile.TemporaryDirectory() as tmp:
                    path = _write(tmp, ".trivyignore", body)
                    errors, warnings = lint.run([(path, None)], TODAY)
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
        with tempfile.TemporaryDirectory() as tmp:
            path = _write(
                tmp, ".trivyignore",
                "# CVE-2026-31789 expires:2026-12-26 justification:renew soon\nCVE-2026-31789\n",
            )
            errors, warnings = lint.run([(path, None)], TODAY)
            self.assertEqual(errors, [])
            self.assertTrue(any("within 7 days" in w for w in warnings))

    def test_missing_file_is_error(self):
        errors, warnings = lint.run([("/nonexistent/.trivyignore", None)], TODAY)
        self.assertTrue(any("missing" in e for e in errors))


class GrypeEntryShape(unittest.TestCase):
    def test_yaml_keys_skipped_only_vuln_rules_linted(self):
        body = (
            "ignore:\n"
            "  # CVE-2026-111497 expires:2027-01-21 justification:node runtime base\n"
            "  - vulnerability: CVE-2026-111497\n"
        )
        with tempfile.TemporaryDirectory() as tmp:
            path = _write(tmp, ".grype.yaml", body)
            errors, warnings = lint.run([(path, GRYPE_RE)], TODAY)
            self.assertEqual(errors, [], f"clean grype file should pass; errors={errors}")

    def test_grype_inherited_comment_f3(self):
        body = (
            "ignore:\n"
            "  # CVE-2026-111497 expires:2027-01-21 justification:node runtime base\n"
            "  - vulnerability: CVE-2026-111497\n"
            "  - vulnerability: CVE-9999-00002\n"
        )
        with tempfile.TemporaryDirectory() as tmp:
            path = _write(tmp, ".grype.yaml", body)
            errors, warnings = lint.run([(path, GRYPE_RE)], TODAY)
            self.assertTrue(
                any("CVE-9999-00002" in e and "justification" in e for e in errors),
                f"second grype entry must not inherit; errors={errors}",
            )


class CrossFileParity(unittest.TestCase):
    def test_desync_errors(self):
        trivy = "# CVE-2026-31789 expires:2027-01-14 justification:openssl base\nCVE-2026-31789\n"
        grype = (
            "ignore:\n"
            "  # CVE-2026-31789 expires:2027-01-07 justification:openssl base\n"
            "  - vulnerability: CVE-2026-31789\n"
        )
        with tempfile.TemporaryDirectory() as tmp:
            tp = _write(tmp, ".trivyignore", trivy)
            gp = _write(tmp, ".grype.yaml", grype)
            errors, warnings = lint.run([(tp, None), (gp, GRYPE_RE)], TODAY)
            self.assertTrue(
                any("cross-file expiry desync" in e and "CVE-2026-31789" in e for e in errors),
                f"expected desync error; errors={errors}",
            )

    def test_in_parity_clean(self):
        trivy = "# CVE-2026-31789 expires:2027-01-14 justification:openssl base\nCVE-2026-31789\n"
        grype = (
            "ignore:\n"
            "  # CVE-2026-31789 expires:2027-01-14 justification:openssl base\n"
            "  - vulnerability: CVE-2026-31789\n"
        )
        with tempfile.TemporaryDirectory() as tmp:
            tp = _write(tmp, ".trivyignore", trivy)
            gp = _write(tmp, ".grype.yaml", grype)
            errors, warnings = lint.run([(tp, None), (gp, GRYPE_RE)], TODAY)
            self.assertEqual(errors, [], f"same date in both files must pass; errors={errors}")

    def test_trivy_only_id_not_flagged(self):
        # A clusterctl id present ONLY in .trivyignore (the F1 coverage gap) is not a parity error.
        trivy = "# CVE-2026-55555 expires:2027-01-14 justification:clusterctl vendored\nCVE-2026-55555\n"
        grype = (
            "ignore:\n"
            "  # CVE-2026-31789 expires:2027-01-14 justification:openssl base\n"
            "  - vulnerability: CVE-2026-31789\n"
        )
        with tempfile.TemporaryDirectory() as tmp:
            tp = _write(tmp, ".trivyignore", trivy)
            gp = _write(tmp, ".grype.yaml", grype)
            errors, warnings = lint.run([(tp, None), (gp, GRYPE_RE)], TODAY)
            self.assertEqual(errors, [], f"single-file id must not trip parity; errors={errors}")


class RealRepoFiles(unittest.TestCase):
    """The checked-in .trivyignore + .grype.yaml must themselves pass today."""

    def test_checked_in_files_clean_today(self):
        repo_root = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
        trivy = os.path.join(repo_root, ".trivyignore")
        grype = os.path.join(repo_root, ".grype.yaml")
        if not (os.path.exists(trivy) and os.path.exists(grype)):
            self.skipTest("escape-hatch files not present in this checkout")
        errors, warnings = lint.run(
            [(trivy, None), (grype, GRYPE_RE)], dt.date.today()
        )
        self.assertEqual(errors, [], f"checked-in escape hatches must lint clean; errors={errors}")


if __name__ == "__main__":
    unittest.main(verbosity=2)
