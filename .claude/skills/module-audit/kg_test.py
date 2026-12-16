"""Tests of kg.py, run as a command over a throwaway palace, never the user's.

Under any python3 (lint-repo runs it so) they check --help and the refusals, which come before
mempalace is imported. Under MemPalace's own Python they also check the facts' round trip:

  python3 .claude/skills/module-audit/kg_test.py
  "$(uv tool dir)/mempalace/bin/python" .claude/skills/module-audit/kg_test.py
"""
import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest

KG = os.path.join(os.path.dirname(os.path.abspath(__file__)), "kg.py")
HAS_MEMPALACE = importlib.util.find_spec("mempalace") is not None


def kg(*args, palace=None):
    env = {k: v for k, v in os.environ.items() if k != "MEMPALACE_PALACE"}
    if palace is not None:
        env["MEMPALACE_PALACE"] = palace
    return subprocess.run([sys.executable, KG, *args], env=env, capture_output=True, text=True, timeout=60)


class Refusals(unittest.TestCase):
    def setUp(self):
        self.palace = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.palace, True)

    def assertRefused(self, run, why):
        self.assertNotEqual(run.returncode, 0, f"exit 0, want a refusal ({why}); stdout {run.stdout!r}")
        self.assertIn(why, run.stderr, f"stderr {run.stderr!r}, want it to say {why!r}")
        self.assertEqual(os.listdir(self.palace), [], "a refused call wrote into the palace")

    def test_help_needs_no_palace(self):
        run = kg("--help")
        self.assertEqual(run.returncode, 0, f"--help with MEMPALACE_PALACE unset: exit {run.returncode}, stderr {run.stderr!r}")
        self.assertIn("supersede", run.stdout, "--help does not list the commands")

    def test_refuses_an_unset_palace(self):
        self.assertRefused(kg("query", "pkg/journal"), "MEMPALACE_PALACE")

    def test_refuses_a_palace_that_does_not_exist(self):
        self.assertRefused(kg("query", "pkg/journal", palace=os.path.join(self.palace, "nope")), "MEMPALACE_PALACE")

    def test_refuses_a_time_in_the_future(self):
        for args in (
            ["add", "pkg/journal", "audited", "x", "--from", "2999-01-01"],
            ["supersede", "pkg/journal", "decision", "a", "b", "--at", "2999-01-01T00:00:00Z"],
            ["invalidate", "pkg/journal", "decision", "a", "--ended", "2999-01-01"],
        ):
            with self.subTest(cmd=args[0]):
                self.assertRefused(kg(*args, palace=self.palace), "in the future")

    def test_refuses_a_time_that_is_not_iso(self):
        self.assertRefused(kg("add", "pkg/journal", "audited", "x", "--from", "yesterday", palace=self.palace), "not an ISO")


@unittest.skipUnless(HAS_MEMPALACE, "mempalace is not installed for this Python; run with \"$(uv tool dir)/mempalace/bin/python\"")
class Facts(unittest.TestCase):
    def setUp(self):
        self.palace = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.palace, True)

    def run_kg(self, *args):
        run = kg(*args, palace=self.palace)
        self.assertEqual(run.returncode, 0, f"kg.py {' '.join(args)}: exit {run.returncode}, stderr {run.stderr!r}")
        return json.loads(run.stdout)

    def current(self, entity):
        return {(f["predicate"], f["object"]) for f in self.run_kg("query", entity) if f["current"]}

    def test_a_superseded_decision_hands_over_at_one_instant(self):
        m = "pkg/journal"
        self.run_kg("add", m, "audited", "2026-12-16 at a5af228fa: report.md")
        self.run_kg("add", m, "decision", "bugs-2: ignore, deliberate")
        self.run_kg("supersede", m, "decision", "bugs-2: ignore, deliberate", "bugs-2: fix")
        got = self.current(m)
        want = {("audited", "2026-12-16 at a5af228fa: report.md"), ("decision", "bugs-2: fix")}
        self.assertEqual(got, want, "current facts after the supersede")
        facts = {f["object"]: f for f in self.run_kg("query", m)}
        old, new = facts["bugs-2: ignore, deliberate"], facts["bugs-2: fix"]
        self.assertEqual(old["valid_to"], new["valid_from"], "the old decision does not end where the new one starts")

    def test_an_invalidated_fact_is_no_longer_current(self):
        m = "pkg/remote"
        self.run_kg("add", m, "audit_epic", "2026-12-16-pkg-remote E1")
        self.run_kg("invalidate", m, "audit_epic", "2026-12-16-pkg-remote E1")
        self.assertEqual(self.current(m), set(), "an invalidated fact is still current")
        self.assertEqual(len(self.run_kg("timeline", m)), 1, "the timeline lost the invalidated fact")

    def test_a_fact_is_hidden_before_it_starts(self):
        self.run_kg("add", "pkg/engine", "audited", "x", "--from", "2026-12-01")
        self.assertEqual(self.run_kg("query", "pkg/engine", "--as-of", "2026-11-30"), [], "a fact shows before its start")


if __name__ == "__main__":
    unittest.main()
