#!/usr/bin/env python3
"""Tests for the night's own code, run with: python3 -m unittest bench.ditto.score_test

The behaviours this file pins, none of them starting a server or needing root:

- A night whose guard trims one bigwrite point on both targets suspends exactly the
  changed area's, the figure's and the aggregate's weekly comparisons — asserted as a
  whole set, so an implementation that over-suspends elsewhere fails the same test —
  and every other entity keeps comparing and stays out of the uncompared list.
- A point the guard skipped on DittoFS in one repeat and on the baseline in another is a
  failure naming both sides, not the last one the loop saw.
- An unreadable summary night and a band file that is not the scoring's own shape are
  skipped and the scoring proceeds; a regression to crashing on either fails here.
- A week of nights whose steps failed with tonight's point sets intact suspends the
  weekly comparisons for the honest reason: the summary says no comparable value,
  not differing compositions, and the comparison's figure still scores.
- A night with the SMB comparison off (COMPARISONS=nfs) scores the NFS figure with no
  failure, no aggregate and no SMB line, says the comparison is off in its title, and
  passes night.sh's own exit gate, the consumer of the summary; the same gate still fails
  a night that ran the NFS comparison and lost its figure.
- A COMPARISONS that names no comparison stops night.sh at its start, exit 2, before the
  root check, so the test runs as any user.
- The loopback_only parser, through the real function with a stubbed ss, covering every
  address form ss prints wide enough to refuse and the loopback and silent forms that
  pass, plus a present-but-erroring ss refusing closed the way the round-6 fix promised.
- The mountd check, through the real mountd_serves against a live process that
  really runs under the name rpc.mountd (its /proc command line is its own), so
  the pid-name check is exercised for real; a MOUNT v3 registration missing from
  rpcbind refuses, no rpcinfo on PATH refuses, and a pid that names something
  else is refused without killing anything.
- An nfs_night.sh night is scored as its one comparison, apart from night.sh's: its
  four areas and figure, no aggregate, nothing off, and a night slower than its week
  flagged below the 7-day median on its figure and every area.
- A night missing any one of the small operations', throughput, latency or untar points
  on both targets, its steps all ok, leaves that point's area incomplete and the night
  without its figure, rather than scored on fewer points.
- The load beside nfs_night.sh's write probe has its writes a second scored as a point of
  their own: halved on DittoFS, that point alone drops to half.
- Every step nfs_night.sh records against a target is one score.py maps to areas, so
  a step renamed in the script is never scored as nothing.
- bigwrite, through the real function with stub servers, fio and df: every point starts
  on its target restarted over empty data before the guard reads df, so a target that
  still holds a deleted point's bytes, as DittoFS's journal does, skips exactly the
  points one that frees them skips; a restart that fails ends the step; and the stop it
  restarts with sits above the subcommands, where night.sh bigwrite can call it.
- Only the scheduled night, the one dt starts, takes its date's results directory, the
  history's and the published pages' night: a run by hand goes to <date>-<time>/ even when
  it starts first, so it never pushes that day's night out; a smoke run goes to
  smoke-<date>-<time>/, and a second scheduled run of a day beside the first.
- A competitor night run with an explicit BIG_LIST, which night.sh records, reports the
  large-writes area the list left out not measured, a note and no failure, and scores the
  other three areas, which its title says; nfs-v41 keeps its full set, and a night with no
  record of an explicit list that lost the same points stays incomplete.

The fixtures are synthetic nights written out to a real directory and scored by the
real score.py in a subprocess; the summary's extra carries the assertions. The stub ss
prints the column forms ss itself prints; the users fields are shaped for the test and
say so at their use.
"""
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
BIG = ["30g-t1", "30g-t2", "30g-t4", "100g-t1", "90g-t4"]
MATRIX = ["seq-read-1m-t8", "seq-write-1m-t8", "rand-read-4k-t1", "rand-write-4k-t1",
          "rand-read-4k-t8", "rand-write-4k-t8"]
MAILBOX_SCENARIOS = ["01-logon-outlook-start-u2", "02-mail-flow-u2", "03-folder-resort-u1",
                     "04-search-reindex-u2", "05-ost-full-sync-u2", "06-logoff-compaction-u2"]


def fio(bw_bytes):
    return {"jobs": [{"jobname": "x", "read": {"bw_bytes": bw_bytes}, "write": {"bw_bytes": bw_bytes}}]}


def write_night(work, date, trim_90g=False):
    """One complete synthetic night; trim_90g guard-skips 90g-t4 on both NFS targets."""
    night = os.path.join(work, date)
    os.makedirs(night, exist_ok=True)
    for name, content in [("started", "1790000000"), ("commit", "e" * 40), ("harness", "c" * 8)]:
        with open(os.path.join(night, name), "w") as f:
            f.write(content)
    rows = []
    for t in ["dittofs", "samba", "dittofs-nfs", "knfsd"]:
        for s in ["start", "matrix", "mailbox", "files", "bigwrite"]:
            if t in ("dittofs-nfs", "knfsd") and s == "mailbox":
                continue
            if t in ("dittofs", "samba") and s == "bigwrite":
                continue
            rows.append(f"{s}\t{t}\t1\tok\t1")
    with open(os.path.join(night, "steps.tsv"), "w") as f:
        f.write("step\ttarget\trepeat\tstatus\tseconds\nbuild\t-\t-\tok\t1\n" + "\n".join(rows) + "\n")
    for t in ["dittofs", "samba", "dittofs-nfs", "knfsd"]:
        b = os.path.join(night, "r1", t)
        os.makedirs(os.path.join(b, "matrix"), exist_ok=True)
        for nm in MATRIX:
            with open(os.path.join(b, "matrix", nm + ".json"), "w") as f:
                json.dump(fio(50 * 2**20), f)
        os.makedirs(os.path.join(b, "files"), exist_ok=True)
        for s in ["4k", "64k", "1792k"]:
            for k in ["create", "read"]:
                with open(os.path.join(b, "files", f"files-{s}-{k}.json"), "w") as f:
                    json.dump(fio(6 * 2**20), f)
        if t in ("dittofs", "samba"):
            os.makedirs(os.path.join(b, "mailbox"), exist_ok=True)
            with open(os.path.join(b, "mailbox", "wall.tsv"), "w") as f:
                f.write("mailbox-logon-outlook-start-u2\t9.5\n"
                        "mailbox-folder-resort-u1\t9.5\n"
                        "mailbox-logoff-compaction-u2\t9.5\n")
            for sc in MAILBOX_SCENARIOS:
                with open(os.path.join(b, "mailbox", f"{sc}-20260101-010101.json"), "w") as f:
                    json.dump({"jobs": [{"jobname": "ost-read", "read": {"bw_bytes": 10 * 2**20,
                                         "lat_ns": {"bins": {"8000": 500000}}}, "write": {"bw_bytes": 0}}]}, f)
        else:
            os.makedirs(os.path.join(b, "bigwrite"), exist_ok=True)
            for p in BIG:
                if trim_90g and p == "90g-t4":
                    with open(os.path.join(b, "bigwrite", "skipped.tsv"), "a") as f:
                        f.write(f"bigwrite-{p}\tskipped: over 85% of the disk\n")
                    continue
                with open(os.path.join(b, "bigwrite", f"bigwrite-{p}.json"), "w") as f:
                    json.dump(fio(700 * 2**20), f)
    return night


def score(night, env=None):
    """Run the real score.py over a night directory with a controlled environment, asserting
    the run itself succeeds. The night's own mode variables never leak in from the caller:
    a SMOKE or CALIBRATION in the shell running the tests must not decide what they score."""
    environ = {k: v for k, v in os.environ.items()
               if k not in ("SMOKE", "CALIBRATION", "SCENARIO_HOST", "STOP_AFTER", "STOP_AT")}
    environ.update(env or {})
    r = subprocess.run([sys.executable, os.path.join(HERE, "score.py"), night, "."],
                       capture_output=True, text=True, env=environ)
    assert r.returncode == 0, r.stderr
    return r.stdout, json.load(open(os.path.join(night, "summary.json")))["results"]["extra"]


def nfs_only(night):
    """night as night.sh leaves it with COMPARISONS=nfs: no SMB target ran, no SMB step is
    in steps.tsv, and the comparisons file names the one comparison that did run."""
    for t in ("dittofs", "samba"):
        shutil.rmtree(os.path.join(night, "r1", t))
    with open(os.path.join(night, "steps.tsv")) as f:
        rows = [r for r in f if r.split("\t")[1] not in ("dittofs", "samba")]
    with open(os.path.join(night, "steps.tsv"), "w") as f:
        f.writelines(rows)
    with open(os.path.join(night, "comparisons"), "w") as f:
        f.write("nfs\n")
    return night


def night_gate(night):
    """night.sh's own exit gate on a scored night, its inline Python run as finish runs it:
    0 when the summary has every figure of the comparisons it ran and no failure."""
    src = open(os.path.join(HERE, "night.sh")).read()
    code = next(c for c in re.findall(r"python3 -c '([^']*)'", src) if 'e["figures"]' in c)
    return subprocess.run([sys.executable, "-c", code, os.path.join(night, "summary.json")]).returncode


def extract_function(name):
    """One function out of night.sh, source worth running with a stub on PATH."""
    src = open(os.path.join(HERE, "night.sh")).read()
    start = src.index(name + "() {")
    return src[start:src.index("\n}\n", start) + 3]


STUB_PRELUDE = "log(){ echo \"log: $*\"; }\n"


class ScoreComparisonSuspension(unittest.TestCase):
    """Exactly which entities a trimmed bigwrite point suspends, from a like-for-like night."""

    def test_trimmed_point_suspends_exactly_the_changed_area_figure_and_aggregate(self):
        work = tempfile.mkdtemp()
        try:
            with self.subTest(step="calibration week"):
                out, extra = score(write_night(work, "2026-11-10"), {"CALIBRATION": "yes"})
                self.assertIsNotNone(extra["score"])
            out, extra = score(write_night(work, "2026-11-24", trim_90g=True))
            # The classifying three, exactly: the whole night's uncompared list is asserted,
            # so an implementation that suspends more entities fails here, and unbanded is
            # empty, so the calendar's entities all carry bands.
            self.assertEqual(sorted(extra["uncompared"]),
                             sorted(["nfs:large sequential writes", "nfs:score", "score"]))
            self.assertEqual(extra["unbanded"], [])
            self.assertIn("Skipped by the disk guard, dropped from the figure: bigwrite-90g-t4", out)
            self.assertEqual(extra["dropped"], ["bigwrite-90g-t4"])
            # The figures still score what each comparison measured.
            self.assertIsNotNone(extra["figures"]["smb"]["score"])
            self.assertIsNotNone(extra["figures"]["nfs"]["score"])
        finally:
            shutil.rmtree(work)

    def test_a_one_sided_skip_drops_the_point_not_the_whole_area(self):
        """A point the guard skips on DittoFS alone is dropped from that comparison's figure;
        it must not turn its area, the NFS figure and the aggregate into None."""
        work = tempfile.mkdtemp()
        try:
            night = write_night(work, "2026-11-24")
            b = os.path.join(night, "r1", "dittofs-nfs", "bigwrite")
            os.remove(os.path.join(b, "bigwrite-90g-t4.json"))
            with open(os.path.join(b, "skipped.tsv"), "w") as f:
                f.write("bigwrite-90g-t4\tskipped: over 85% of the disk\n")
            _, extra = score(night)
            fig = extra["figures"]["nfs"]
            self.assertIsNotNone(fig["score"], "a one-sided skip took the NFS figure")
            self.assertIsNotNone(fig["areas"]["large sequential writes"])
            self.assertNotIn("bigwrite-90g-t4", fig["points"])
            self.assertIsNotNone(extra["score"])
            self.assertIn("bigwrite-90g-t4 skipped by the disk guard on dittofs-nfs only: "
                          "dropped from the figure", extra["failures"])
        finally:
            shutil.rmtree(work)

    def test_point_skipped_on_each_side_in_different_repeats_names_both(self):
        work = tempfile.mkdtemp()
        try:
            night = write_night(work, "2026-11-24")
            shutil.copytree(os.path.join(night, "r1"), os.path.join(night, "r2"))
            # r1: DittoFS skips the point while the kernel's server measures it; r2 the reverse.
            for r, t in (("r1", "dittofs-nfs"), ("r2", "knfsd")):
                b = os.path.join(night, r, t, "bigwrite")
                os.remove(os.path.join(b, "bigwrite-90g-t4.json"))
                with open(os.path.join(b, "skipped.tsv"), "w") as f:
                    f.write("bigwrite-90g-t4\tskipped: over 85% of the disk\n")
            _, extra = score(night)
            want = ("bigwrite-90g-t4 skipped by the disk guard on dittofs-nfs and on knfsd, "
                    "each in a repeat the other measured: dropped from the figure")
            self.assertIn(want, extra["failures"], f"failures {extra['failures']}, want one naming both sides")
            self.assertEqual(extra["dropped"], [], "a point one side measured in each repeat is no both-sides drop")
        finally:
            shutil.rmtree(work)

    def test_unreadable_history_and_band_files_are_skipped_not_fatal(self):
        work = tempfile.mkdtemp()
        try:
            score(write_night(work, "2026-11-10"))
            with open(os.path.join(work, "2026-11-10", "summary.json"), "w") as f:
                f.write("{ truncated")
            with open(os.path.join(work, "band.json"), "w") as f:
                json.dump("not a scoring's own file", f)
            out, extra = score(write_night(work, "2026-11-11"))
            self.assertIn("No noise band yet", out)
            self.assertIsNotNone(extra["score"])
        finally:
            shutil.rmtree(work)

    def test_a_step_that_failed_all_week_is_not_incomparable_point_sets(self):
        """A week of incomplete nights with tonight's point sets must suspend the groups
        for the honest reason: the summary distinguishes no-comparable-value from
        differing compositions, and this fixture is the first case."""
        work = tempfile.mkdtemp()
        try:
            # Calibrated outside the week and one clean night after it, so the saved band
            # outlives the window that built it — the merge's own property.
            score(write_night(work, "2026-11-10"), {"CALIBRATION": "yes"})
            score(write_night(work, "2026-11-11"))
            for d in ["2026-11-16", "2026-11-17", "2026-11-18", "2026-11-19",
                      "2026-11-20", "2026-11-21", "2026-11-22"]:
                night = write_night(work, d)
                # The NFS comparison incomplete, its point sets untouched: the results stay
                # on disk and the step's status alone makes the figure None, which is the
                # week the wording has to name as a missing value, not a changed set.
                with open(os.path.join(night, "steps.tsv")) as f:
                    rows = f.read().replace("files\tknfsd\t1\tok", "files\tknfsd\t1\tfail")
                with open(os.path.join(night, "steps.tsv"), "w") as f:
                    f.write(rows)
                score(night)
            out, extra = score(write_night(work, "2026-11-23"))
            self.assertIn("No value for", out)
            self.assertNotIn("Different point sets", out)
            self.assertIsNotNone(extra["figures"]["nfs"]["score"])
            self.assertTrue(all(reason == "no value" for reason in extra["uncompared_reasons"].values()))
            self.assertIn("nfs:score", extra["uncompared"])
        finally:
            shutil.rmtree(work)


class ComparisonOff(unittest.TestCase):
    """A comparison COMPARISONS leaves out is neither scored nor missing, and a bad value
    stops the night."""

    def test_smb_off_is_neither_failed_nor_missing(self):
        work = tempfile.mkdtemp()
        try:
            score(write_night(work, "2026-11-10"), {"CALIBRATION": "yes"})
            night = nfs_only(write_night(work, "2026-11-24"))
            out, extra = score(night)
            self.assertEqual(extra["failures"], [], "a comparison left off is no failure")
            self.assertEqual(sorted(extra["figures"]), ["nfs"], "figures hold the comparisons that ran")
            self.assertIsNotNone(extra["figures"]["nfs"]["score"])
            self.assertIsNone(extra["score"], "no aggregate with one comparison off")
            self.assertEqual(extra["off"], ["smb"])
            title = out.splitlines()[0]
            self.assertTrue(title.startswith("DittoFS at 100% of knfsd over NFS"), title)
            self.assertTrue(title.endswith("; the SMB comparison off"), title)
            self.assertNotIn("incomplete", out)
            self.assertNotIn("over SMB", out)
            self.assertEqual(open(os.path.join(night, "alert")).read(), "clear\n")
            self.assertEqual(night_gate(night), 0, "night.sh's gate fails a night with SMB off")
        finally:
            shutil.rmtree(work)

    def test_gate_still_fails_a_ran_comparison_without_its_figure(self):
        work = tempfile.mkdtemp()
        try:
            night = nfs_only(write_night(work, "2026-11-24"))
            with open(os.path.join(night, "steps.tsv")) as f:
                rows = f.read().replace("files\tknfsd\t1\tok", "files\tknfsd\t1\tfail")
            with open(os.path.join(night, "steps.tsv"), "w") as f:
                f.write(rows)
            _, extra = score(night)
            self.assertIsNone(extra["figures"]["nfs"]["score"])
            self.assertNotEqual(night_gate(night), 0, "night.sh's gate passes a night with no NFS figure")
            both = write_night(work, "2026-11-25")
            score(both)
            self.assertEqual(night_gate(both), 0, "night.sh's gate fails a whole night of both comparisons")
        finally:
            shutil.rmtree(work)

    def test_gate_requires_nfs_v41_when_it_ran(self):
        work = tempfile.mkdtemp()
        try:
            with open(os.path.join(work, "summary.json"), "w") as f:
                json.dump({"results": {"extra": {"failures": [],
                                                 "figures": {"nfs": {"score": 1.0},
                                                             "nfs-v41": {"score": None}}}}}, f)
            self.assertNotEqual(night_gate(work), 0,
                                "a night with nfs-v41 enabled must fail without its figure")
        finally:
            shutil.rmtree(work)

    def test_bad_comparisons_stop_the_night_at_its_start(self):
        for value, want in (("nfs cifs", "'cifs' is no comparison"), ("nfs,smb", "'nfs,smb' is no comparison"),
                            (" ", "names no comparison")):
            with self.subTest(COMPARISONS=value):
                r = subprocess.run([os.path.join(HERE, "night.sh")], capture_output=True, text=True,
                                   env={**os.environ, "COMPARISONS": value})
                self.assertEqual(r.returncode, 2, r.stdout + r.stderr)
                self.assertIn(want, r.stderr)


class LoopbackRowParsing(unittest.TestCase):
    """The address forms ss prints, through the real loopback_only with a stub ss on PATH.
    The users fields are shaped for the test: kernel nfsd sockets carry none."""

    CASES = [
        (["tcp LISTEN 0 4096 127.0.0.1:2049 0.0.0.0:*"], False),
        (["tcp LISTEN 0 4096 [::1]:2049 [::]:*"], False),
        ([], False),  # nothing listens: the port is unreachable, which passes
        (["tcp LISTEN 0 4096 0.0.0.0:111 0.0.0.0:*"], True),
        (["tcp LISTEN 0 4096 [::]:111 [::]:*"], True),
        (["tcp LISTEN 0 4096 *:2049 *:*"], True),
        (["tcp LISTEN 0 4096 192.168.4.22:2049 0.0.0.0:*"], True),
        (["tcp LISTEN 0 4096 [::ffff:127.0.0.1]:2049 [::]:*"], False),
        (["udp UNCONN 0 0 127.0.0.1:2049 0.0.0.0:*"], False),
        (["udp UNCONN 0 0 0.0.0.0:33615 0.0.0.0:*"], True),
    ]

    def run_loopback_only(self, rows):
        work = tempfile.mkdtemp()
        try:
            with open(os.path.join(work, "ss"), "w") as f:
                f.write("#!/bin/sh\n")
                for row in rows:
                    f.write(f"echo '{row}'\n")
                f.write("exit 0\n")
            os.chmod(os.path.join(work, "ss"), 0o755)
            r = subprocess.run(["bash", "-c", STUB_PRELUDE + extract_function("loopback_only")
                                + "\nloopback_only 2049"], capture_output=True, text=True,
                               env={**os.environ, "PATH": work + ":" + os.environ["PATH"]})
            return r
        finally:
            shutil.rmtree(work)

    def test_loopback_only_addresses(self):
        for rows, refuse in self.CASES:
            with self.subTest(rows=rows):
                r = self.run_loopback_only(rows)
                self.assertEqual(r.returncode != 0, refuse, (rows, r.returncode, r.stdout, r.stderr))
                if refuse:
                    self.assertIn("wider than loopback", r.stdout)

    def test_loopback_only_fails_closed_when_ss_errors(self):
        """ss present, ss erroring: the check that did not run is a refusal, not a pass."""
        work = tempfile.mkdtemp()
        try:
            with open(os.path.join(work, "ss"), "w") as f:
                f.write("#!/bin/sh\necho 'ss: inet_diag: undiagnosed' >&2\nexit 1\n")
            os.chmod(os.path.join(work, "ss"), 0o755)
            r = subprocess.run(["bash", "-c", STUB_PRELUDE + extract_function("loopback_only")
                                + "\nloopback_only 2049"], capture_output=True, text=True,
                               env={**os.environ, "PATH": work + ":" + os.environ["PATH"]})
            self.assertNotEqual(r.returncode, 0)
            self.assertIn("ss failed for port 2049", r.stdout)
        finally:
            shutil.rmtree(work)


COMPACT_MATRIX = ["seq-read-1m-t1", "seq-read-1m-t8", "seq-write-1m-t1", "seq-write-1m-t8",
                  "rand-read-4k-t1", "rand-read-4k-t8", "rand-write-4k-t1", "rand-write-4k-t8"]
COMPACT_BIG = ["30g-t1", "30g-t4"]


def competitor_night(work, date, systems=("juicefs",), v41=True):
    """A night.sh night with the NFS comparison plus one compact competitor comparison per
    system, and both protocol versions when v41 is set."""
    night = write_night(work, date)
    # The fixture's full night is a sample of the matrix; the compact set needs 1-thread
    # sequential points too, on every side of a comparison.
    for t in ("dittofs-nfs", "knfsd"):
        for nm in COMPACT_MATRIX:
            path = os.path.join(night, "r1", t, "matrix", nm + ".json")
            if not os.path.exists(path):
                with open(path, "w") as f:
                    json.dump(fio(50 * 2**20), f)
    rows, extra = [], []
    for s in systems:
        rows.append(f"start\t{s}\t1\tok\t1")
        for step in ("matrix", "files", "bigwrite"):
            rows.append(f"{step}\t{s}\t1\tok\t1")
        b = os.path.join(night, "r1", s)
        os.makedirs(os.path.join(b, "matrix"), exist_ok=True)
        for nm in COMPACT_MATRIX:
            with open(os.path.join(b, "matrix", nm + ".json"), "w") as f:
                json.dump(fio(25 * 2**20), f)
        os.makedirs(os.path.join(b, "files"), exist_ok=True)
        for sz in ("4k", "64k", "1792k"):
            for k in ("create", "read"):
                with open(os.path.join(b, "files", f"files-{sz}-{k}.json"), "w") as f:
                    json.dump(fio(3 * 2**20), f)
        os.makedirs(os.path.join(b, "bigwrite"), exist_ok=True)
        for p in COMPACT_BIG:
            with open(os.path.join(b, "bigwrite", f"bigwrite-{p}.json"), "w") as f:
                json.dump(fio(350 * 2**20), f)
        if v41:
            rows.append(f"start\t{s}-v41\t1\tok\t1")
            for step in ("matrix", "files", "bigwrite"):
                rows.append(f"{step}\t{s}-v41\t1\tok\t1")
            shutil.copytree(b, os.path.join(night, "r1", s + "-v41"))
    if v41:
        for t in ("dittofs-nfs", "knfsd"):
            rows.append(f"start\t{t}-v41\t1\tok\t1")
            for step in ("matrix", "files", "bigwrite"):
                rows.append(f"{step}\t{t}-v41\t1\tok\t1")
            shutil.copytree(os.path.join(night, "r1", t), os.path.join(night, "r1", t + "-v41"))
    with open(os.path.join(night, "steps.tsv"), "a") as f:
        f.write("\n".join(rows) + "\n")
    named = ["nfs"] + list(systems)
    if v41:
        named += [s + "-v41" for s in systems] + ["nfs-v41"]
    with open(os.path.join(night, "comparisons"), "w") as f:
        f.write(" ".join(named) + "\n")
    return night


class CompetitorComparisons(unittest.TestCase):
    """A competitor run scores each system against the same DittoFS target, at both protocol
    versions, and its figures never enter the aggregate or the banded nightly entities."""

    def test_one_dittofs_run_feeds_both_versions_and_every_system(self):
        work = tempfile.mkdtemp()
        try:
            score(competitor_night(work, "2026-11-10"), {"CALIBRATION": "yes"})
            out, extra = score(competitor_night(work, "2026-11-11"))
            self.assertEqual(extra["failures"], [])
            self.assertEqual(sorted(extra["figures"]),
                             sorted(["nfs", "nfs-v41", "juicefs", "juicefs-v41"]))
            for c in extra["figures"]:
                self.assertIsNotNone(extra["figures"][c]["score"], c)
            self.assertIsNone(extra["score"], "a competitor figure never enters the aggregate")
            self.assertEqual(extra["off"], ["smb"])
            # The compact set is what a competitor comparison scores.
            self.assertEqual(len(extra["figures"]["juicefs"]["points"]), 16)
            self.assertEqual(len(extra["figures"]["nfs-v41"]["points"]), 16,
                             "nfs-v41 must score the compact set")
            self.assertEqual(len(extra["figures"]["nfs"]["points"]), 19)
            band = json.load(open(os.path.join(work, "band.json")))["bands"]
            self.assertFalse([k for k in band if k.startswith("juicefs")],
                             "a competitor entity entered the banded nightly set")
            title = out.splitlines()[0]
            self.assertTrue(title.startswith("DittoFS at 100% of knfsd over NFS"), title)
            self.assertIn("vs JuiceFS over NFS vs JuiceFS", title)
        finally:
            shutil.rmtree(work)

    def test_the_aggregate_is_smb_and_nfs_only(self):
        """With SMB complete, a competitor figure must not enter the aggregate."""
        work = tempfile.mkdtemp()
        try:
            night = competitor_night(work, "2026-11-11")
            with open(os.path.join(night, "comparisons"), "w") as f:
                f.write("smb nfs nfs-v41 juicefs juicefs-v41\n")
            _, extra = score(night)
            self.assertIsNotNone(extra["score"])
            want = (extra["figures"]["smb"]["score"] * extra["figures"]["nfs"]["score"]) ** 0.5
            self.assertAlmostEqual(extra["score"], want, places=9)
        finally:
            shutil.rmtree(work)

    def test_an_s3_guard_skip_is_a_note_and_does_not_fail_the_gate(self):
        work = tempfile.mkdtemp()
        try:
            night = competitor_night(work, "2026-11-11")
            b = os.path.join(night, "r1", "juicefs", "bigwrite")
            for p in COMPACT_BIG:
                os.remove(os.path.join(b, f"bigwrite-{p}.json"))
            with open(os.path.join(b, "skipped.tsv"), "w") as f:
                f.write("bigwrite-30g-t1\tskipped: over 85%\nbigwrite-30g-t4\tskipped: over 85%\n")
            _, extra = score(night)
            self.assertEqual(extra["failures"], [], "the S3 two-copy guard is a note, not a failure")
            self.assertTrue(any("area empty" in n for n in extra["notes"]), extra["notes"])
            self.assertIsNone(extra["figures"]["juicefs"]["score"])
            self.assertEqual(night_gate(night), 0,
                             "a guard-emptied competitor area must not fail the night")
        finally:
            shutil.rmtree(work)

    def test_a_competitor_failure_leaves_only_its_comparisons_incomplete(self):
        work = tempfile.mkdtemp()
        try:
            night = competitor_night(work, "2026-11-11")
            with open(os.path.join(night, "steps.tsv")) as f:
                rows = f.read().replace("matrix\tjuicefs\t1\tok", "matrix\tjuicefs\t1\tfail")
            with open(os.path.join(night, "steps.tsv"), "w") as f:
                f.write(rows)
            _, extra = score(night)
            self.assertIsNotNone(extra["figures"]["nfs"]["score"])
            self.assertIsNone(extra["figures"]["juicefs"]["score"])
            self.assertIsNotNone(extra["figures"]["juicefs-v41"]["score"],
                                 "a v3 failure must not take the v4.1 comparison")
        finally:
            shutil.rmtree(work)


# Each area's step and its points that have a result of their own; the latency step's writes a
# second come from the same results as its 99th percentiles.
NFS_NIGHT_POINTS = {
    "small operations": ("smallops", ["getattr-conn", "getattr-node", "lookup-conn", "lookup-node"]),
    "throughput": ("throughput", [f"v{v}-{rw}-n{n}" for v in ("3", "41") for rw in ("read", "write")
                                  for n in (1, 4)]),
    "latency under load": ("latency", ["write-p99", "write-random-p99"]),
    "untar": ("untar", ["untar-wall"]),
}


def write_nfs_night(work, date, slower=1.0, drop=None):
    """One complete synthetic nfs_night.sh night, each target with its results where
    nfs_night.sh writes them and DittoFS slower than knfsd by the factor slower on every
    point; drop is a point whose result neither target has, its step still ok."""
    night = os.path.join(work, date)
    os.makedirs(night)
    for name, content in [("started", "1790000000"), ("commit", "e" * 40), ("harness", "c" * 8),
                          ("comparisons", "nfs-night\n")]:
        with open(os.path.join(night, name), "w") as f:
            f.write(content)
    rows = [f"{s}\t{t}\t1\tok\t1" for t in ("dittofs-nfs", "knfsd")
            for s in ("start", "smallops", "latency", "throughput", "untar")]
    with open(os.path.join(night, "steps.tsv"), "w") as f:
        f.write("step\ttarget\trepeat\tstatus\tseconds\nbuild\t-\t-\tok\t1\n" + "\n".join(rows) + "\n")
    for t in ("dittofs-nfs", "knfsd"):
        k = slower if t == "dittofs-nfs" else 1.0
        b = os.path.join(night, "r1", t)
        docs = {f"smallops/{n}": {"op": n.split("-")[0], "conns": 1, "depth": 32, "calls": round(400000 / k),
                                  "seconds": 20.0} for n in NFS_NIGHT_POINTS["small operations"][1]}
        docs.update({f"latency/{n}": {"op": "write", "conns": 1, "depth": 32, "calls": round(90000 / k),
                                      "seconds": 20.0, "probes": 4000, "p99_ms": 1.5 * k}
                     for n in NFS_NIGHT_POINTS["latency under load"][1]})
        docs.update({f"throughput/{n}": fio(round(900 * 2**20 / k)) for n in NFS_NIGHT_POINTS["throughput"][1]})
        for rel, doc in docs.items():
            if rel.split("/")[1] == drop:
                continue
            os.makedirs(os.path.join(b, os.path.dirname(rel)), exist_ok=True)
            with open(os.path.join(b, rel + ".json"), "w") as f:
                json.dump(doc, f)
        os.makedirs(os.path.join(b, "untar"))
        if drop != "untar-wall":
            with open(os.path.join(b, "untar", "wall.tsv"), "w") as f:
                f.write(f"untar-wall\t{80 * k:.3f}\n")
    return night


class NFSNight(unittest.TestCase):
    """nfs_night.sh's nights, scored by the real score.py as night.sh's are."""

    def test_an_nfs_night_is_scored_apart_and_flagged_below_its_median(self):
        work = tempfile.mkdtemp()
        try:
            score(write_nfs_night(work, "2026-11-10"), {"CALIBRATION": "yes"})
            out, extra = score(write_nfs_night(work, "2026-11-11"))
            self.assertEqual(sorted(extra["figures"]), ["nfs-night"], "the night holds its one comparison")
            fig = extra["figures"]["nfs-night"]
            self.assertAlmostEqual(fig["score"], 1.0)
            self.assertEqual(sorted(fig["areas"]), sorted(["small operations", "throughput", "latency under load", "untar"]))
            self.assertEqual(len(fig["points"]), 17)
            self.assertIsNone(extra["score"], "a night of one comparison has no aggregate")
            self.assertEqual((extra["off"], extra["failures"], extra["flags"]), ([], [], []))
            self.assertTrue(out.startswith("DittoFS at 100% of knfsd over NFS end to end"), out)

            out, extra = score(write_nfs_night(work, "2026-11-12", slower=1.5))
            self.assertAlmostEqual(extra["figures"]["nfs-night"]["score"], 1 / 1.5, places=4)
            for entity in ["nfs-night:score", "nfs-night:small operations", "nfs-night:throughput",
                           "nfs-night:latency under load", "nfs-night:untar", "nfs-night:write-p99",
                           "nfs-night:write-rate", "nfs-night:write-random-p99", "nfs-night:write-random-rate"]:
                self.assertIn(entity, extra["flags"])
            self.assertIn("Below their 7-day median: ", out)
            self.assertEqual(extra["failures"], [], "a flag fails nothing")
        finally:
            shutil.rmtree(work)

    def test_the_rate_of_the_load_beside_the_write_probe_is_a_point_of_its_own(self):
        """The load's writes a second are scored apart from the probe's p99, higher is better: a
        load answered half as often shows, whatever the p99 did."""
        for run, point in [("write-p99", "write-rate"), ("write-random-p99", "write-random-rate")]:
            with self.subTest(point=point):
                work = tempfile.mkdtemp()
                try:
                    night = write_nfs_night(work, "2026-11-11")
                    path = os.path.join(night, "r1", "dittofs-nfs", "latency", f"{run}.json")
                    with open(path) as f:
                        doc = json.load(f)
                    with open(path, "w") as f:
                        json.dump({**doc, "calls": doc["calls"] // 2}, f)
                    out, extra = score(night)
                    ratios = {n: p["ratio"] for n, p in extra["figures"]["nfs-night"]["points"].items()}
                    self.assertIn(point, ratios)
                    self.assertAlmostEqual(ratios[point], 0.5)
                    self.assertEqual([n for n, r in ratios.items() if r != 1.0], [point])
                    self.assertIn("2250 vs 4500 a second", out)
                    with open(os.path.join(night, "points.csv")) as f:
                        self.assertIn(f"dittofs-nfs,{point},latency under load,2250,ops/s,higher", f.read())
                finally:
                    shutil.rmtree(work)

    def test_a_night_missing_a_point_leaves_its_area_incomplete(self):
        for area, (step, points) in NFS_NIGHT_POINTS.items():
            for point in points:
                with self.subTest(point=point):
                    work = tempfile.mkdtemp()
                    try:
                        out, extra = score(write_nfs_night(work, "2026-11-11", drop=point))
                        self.assertIn("incomplete, no figure tonight", out.splitlines()[0])
                        fig = extra["figures"]["nfs-night"]
                        self.assertIsNone(fig["areas"][area])
                        self.assertIsNone(fig["score"])
                        self.assertEqual([f for f in extra["failures"] if f.startswith(f"NFS end to end {area}: incomplete")],
                                         [f"NFS end to end {area}: incomplete, {label_of(point)} not measured"],
                                         extra["failures"])
                    finally:
                        shutil.rmtree(work)

    def test_a_smoke_night_still_reports_its_named_point_missing(self):
        """The smoke exception belongs to the compact comparisons only: nfs-night keeps its
        named set, so a missing point is still an incomplete area."""
        work = tempfile.mkdtemp()
        try:
            _, extra = score(write_nfs_night(work, "2026-11-11", drop="v41-write-n1"),
                             {"SMOKE": "yes"})
            self.assertIsNone(extra["figures"]["nfs-night"]["areas"]["throughput"])
            self.assertIsNone(extra["figures"]["nfs-night"]["score"])
        finally:
            shutil.rmtree(work)

    def test_every_step_nfs_night_records_maps_to_areas(self):
        with open(os.path.join(HERE, "nfs_night.sh")) as f:
            src = f.read()
        steps = set(re.search(r'^STEPS="([^"]+)"$', src, re.M).group(1).split())
        steps |= set(re.findall(r'^\s*(?:if )?step (\w+) "\$target"', src, re.M))
        self.assertIn("start", steps)
        mapped = set(load_score().COMPARISONS["nfs-night"]["steps"])
        self.assertLessEqual(steps, mapped, f"recorded but scored as nothing: {sorted(steps - mapped)}")


def load_score():
    """score.py as a module, for the tables a test checks a script against."""
    sys.path.insert(0, HERE)
    try:
        import score as module
    finally:
        sys.path.remove(HERE)
    return module


def label_of(point):
    return load_score().label(point)


class MountdServes(unittest.TestCase):
    """The mountd check, through the real mountd_serves against a live process whose
    /proc command line really is rpc.mountd."""

    def serve_result(self, work, pid, rpcinfo_rc):
        with open(os.path.join(work, "knfsd-mountd.pid"), "w") as f:
            f.write(str(pid))
        # None means rpcinfo is not on PATH at all: rpcinfo ships beside coreutils in usrmerge
        # systems, so a bare directory carrying only what the check needs (cat, tr) really
        # exercises the missing-tool path.
        path = work + ":" + os.environ["PATH"]
        if rpcinfo_rc is None:
            bare = os.path.join(work, "bare")
            os.makedirs(bare, exist_ok=True)
            for tool in ("cat", "tr"):
                os.symlink(f"/usr/bin/{tool}", os.path.join(bare, tool))
            path = bare
        else:
            with open(os.path.join(work, "rpcinfo"), "w") as f:
                f.write(f"#!/bin/sh\nexit {rpcinfo_rc}\n")
            os.chmod(os.path.join(work, "rpcinfo"), 0o755)
        return subprocess.run(
            ["/bin/bash", "-c", STUB_PRELUDE + f'WORK="{work}"' + "\n" + extract_function("mountd_serves")
             + "\nmountd_serves"], capture_output=True, text=True,
            env={**os.environ, "PATH": path})

    def test_live_named_process(self):
        """A live process named rpc.mountd with a MOUNT v3 registration passes; one without
        it is refused, rpcinfo missing from PATH is refused, and a pid that names something
        else is refused alive."""
        work = tempfile.mkdtemp()
        try:
            ours = subprocess.Popen(["bash", "-c", 'exec -a rpc.mountd sleep 30'])
            other = subprocess.Popen(["bash", "-c", 'exec -a innocent sleep 30'])
            try:
                r = self.serve_result(work, ours.pid, 0)
                self.assertEqual(r.returncode, 0, r.stdout + r.stderr)

                for rc, want in ((1, "no MOUNT 3 registered"), (None, "no rpcinfo")):
                    with self.subTest(rpcinfo=rc):
                        r = self.serve_result(work, ours.pid, rc)
                        self.assertNotEqual(r.returncode, 0)
                        self.assertIn(want, r.stdout)

                r = self.serve_result(work, other.pid, 0)
                self.assertNotEqual(r.returncode, 0)
                self.assertIn("no mountd of ours", r.stdout)
                self.assertIsNone(other.poll(), "the foreign pid must be refused, not killed")
            finally:
                for p in (ours, other):
                    p.kill()
                    p.wait()
        finally:
            shutil.rmtree(work)


class BigwriteRestart(unittest.TestCase):
    """bigwrite through the real function. The stub disk is 437 GiB with 244 GiB of the host's
    own, the perf host's before a night; the stub fio adds what a point writes to what the
    target holds when the target keeps deleted bytes, and the stub stop empties it, as the
    real one wipes the data."""

    POINTS = "30g:1 30g:2 30g:4 100g:1 90g:4"

    def run_bigwrite(self, keeps, fail_start_at=0):
        work = tempfile.mkdtemp()
        try:
            bin_dir, here = os.path.join(work, "bin"), os.path.join(work, "here")
            os.makedirs(bin_dir)
            os.makedirs(here)
            stubs = {
                os.path.join(bin_dir, "df"): "case \"$*\" in\n"
                "*--output=used*) echo Used; echo $((244 * 2**30 + $(cat \"$HELD\"))) ;;\n"
                "*--output=size*) echo 1B-blocks; echo $((437 * 2**30)) ;;\n"
                "esac\n",
                os.path.join(bin_dir, "fio"): "for a; do case \"$a\" in --name=*) n=${a#*=} ;; "
                "--size=*) s=${a#*=} ;; --numjobs=*) j=${a#*=} ;; esac; done\n"
                "echo \"fio $n\" >>\"$CALLS\"\n"
                "test \"$KEEPS\" = no || echo $(($(cat \"$HELD\") + j * ${s%g} * 2**30)) >\"$HELD\"\n",
                # The restart's start, as night.sh start TARGET; the FAIL_AT-th one fails.
                os.path.join(here, "night.sh"): "echo \"$*\" >>\"$CALLS\"\n"
                "test \"$(grep -c '^start ' \"$CALLS\")\" -ne \"$FAIL_AT\"\n",
            }
            for path, body in stubs.items():
                with open(path, "w") as f:
                    f.write("#!/usr/bin/env bash\n" + body)
                os.chmod(path, 0o755)
            held = os.path.join(work, "held")
            with open(held, "w") as f:
                f.write("0\n")
            prelude = (STUB_PRELUDE + "drop_caches() { :; }\n"
                       "stop() { echo \"stop $1\" >>\"$CALLS\"; echo 0 >\"$HELD\"; }\n")
            r = subprocess.run(
                ["bash", "-c", "set -euo pipefail\n" + prelude + extract_function("tobytes")
                 + extract_function("bigwrite") + "\nbigwrite"], capture_output=True, text=True,
                env={**os.environ, "PATH": bin_dir + ":" + os.environ["PATH"], "HERE": here,
                     "DIR": os.path.join(work, "mnt", "dittofs-nfs"), "RES": os.path.join(work, "res"),
                     "DATA": os.path.join(work, "data"), "BIG_LIST": self.POINTS, "HELD": held,
                     "CALLS": os.path.join(work, "calls"), "KEEPS": "yes" if keeps else "no",
                     "FAIL_AT": str(fail_start_at)})
            skips = []
            if os.path.exists(os.path.join(work, "res", "bigwrite", "skipped.tsv")):
                with open(os.path.join(work, "res", "bigwrite", "skipped.tsv")) as f:
                    skips = [line.split("\t")[0] for line in f]
            with open(os.path.join(work, "calls")) as f:
                calls = f.read().splitlines()
            return r, skips, calls
        finally:
            shutil.rmtree(work)

    def test_a_target_that_keeps_deleted_bytes_gets_the_same_room(self):
        runs = {keeps: self.run_bigwrite(keeps) for keeps in (True, False)}
        for keeps, (r, skips, calls) in runs.items():
            with self.subTest(keeps=keeps):
                self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
                # 90 GiB x 4 is past 85% of the disk on any side; nothing else is.
                self.assertEqual(skips, ["bigwrite-90g-t4"], "a skip one side only would have")
                want = []
                for p in self.POINTS.split():
                    size, t = p.split(":")
                    want += ["stop dittofs-nfs", "start dittofs-nfs"]
                    if p != "90g:4":
                        want.append(f"fio bigwrite-{size}-t{t}")
                self.assertEqual(calls, want, "each point restarts its target before it runs")

    def test_a_restart_that_fails_ends_the_step(self):
        r, _, calls = self.run_bigwrite(True, fail_start_at=2)
        self.assertNotEqual(r.returncode, 0, "a step whose restart failed passes")
        self.assertIn("did not start again before bigwrite-30g-t2", r.stdout)
        self.assertEqual(calls, ["stop dittofs-nfs", "start dittofs-nfs", "fio bigwrite-30g-t1",
                                 "stop dittofs-nfs", "start dittofs-nfs"], "points ran past a failed restart")

    def test_what_bigwrite_calls_sits_above_the_subcommands(self):
        """night.sh STEP runs the script only down to its subcommand dispatch, so a function
        defined below it is a command not found in the step."""
        with open(os.path.join(HERE, "night.sh")) as f:
            src = f.read()
        dispatch = src.index('\ncase "${1:-}" in\n')
        for fn in ("stop", "tobytes", "drop_caches", "log", "big_list"):
            with self.subTest(function=fn):
                self.assertLess(re.search(rf"^{fn}\(\) ", src, re.M).start(), dispatch)


class BigListSelection(unittest.TestCase):
    """night.sh runs an explicit BIG_LIST as given; without one a compact pair defaults to the
    30 GiB points the score and the shared DittoFS directory need."""

    def run_big_list(self, big_list_full, big_list_set):
        r = subprocess.run(
            ["bash", "-c", "set -euo pipefail\n" + extract_function("big_list") + "\nbig_list"],
            capture_output=True, text=True,
            env={**{k: v for k, v in os.environ.items()
                     if k not in ("BIG_LIST_FULL", "BIG_LIST_SET")},
                 "BIG_LIST_FULL": big_list_full, "BIG_LIST_SET": big_list_set})
        self.assertEqual(r.returncode, 0, r.stderr)
        return r.stdout.strip()

    def test_unset_list_keeps_the_compact_default(self):
        self.assertEqual(self.run_big_list("30g:1 30g:2 30g:4 100g:1 90g:4", ""), "30g:1 30g:4")

    def test_explicit_list_is_honoured(self):
        self.assertEqual(self.run_big_list("1g:1", "yes"), "1g:1")

    def test_the_explicit_flag_is_captured_before_the_defaults_and_exported(self):
        with open(os.path.join(HERE, "night.sh")) as f:
            src = f.read()
        flag = src.index('if test -z "${BIG_LIST_SET:-}"')
        self.assertLess(flag, src.index(': "${BIG_LIST:=1g:1}"'))
        self.assertLess(src.index('BIG_LIST_DEFAULT="30g:1 30g:2 30g:4 100g:1 90g:4"'), flag)
        self.assertLess(flag, src.index(': "${BIG_LIST:=$BIG_LIST_DEFAULT}"'))
        self.assertIn("export BIG_LIST_SET", src[flag:flag + 800])

    def test_the_explicit_flag_survives_the_harness_reexec(self):
        """An unset BIG_LIST stays unset across night.sh's re-exec: the child inherits BIG_LIST
        filled with the default, and must not read that as an explicit list."""
        with open(os.path.join(HERE, "night.sh")) as f:
            src = f.read()
        start = src.index("BIG_LIST_DEFAULT=")
        end = src.index("export BIG_LIST_SET", start) + len("export BIG_LIST_SET")
        capture = "\n".join(line for line in src[start:end].splitlines()
                             if not line.lstrip().startswith("#"))
        self.assertIn("export BIG_LIST_SET", capture)
        script = ("set -euo pipefail\n" + capture + "\n"
                  ': "${BIG_LIST:=$BIG_LIST_DEFAULT}"\n'
                  "export BIG_LIST BIG_LIST_SET\n"
                  + extract_function("big_list") + "\n"
                  'if test "${CHILD:-}" = 1; then\n'
                  '  BIG_LIST_FULL="$BIG_LIST"; big_list\n'
                  "else\n"
                  '  CHILD=1 exec bash -c "$SCRIPT"\n'
                  "fi\n")
        cases = [(True, "30g:1 30g:4"), (False, "1g:1"), ("old", "30g:1 30g:4"),
                 ("old-explicit", "1g:1"), ("default", "30g:1 30g:2 30g:4 100g:1 90g:4")]
        for unset, want in cases:
            env = {k: v for k, v in os.environ.items() if k not in ("BIG_LIST", "BIG_LIST_SET", "CHILD")}
            env["SCRIPT"] = script
            env["WORK"] = "/var/tmp/dittofs-perf"
            if unset is False:
                env["BIG_LIST"] = "1g:1"
            elif unset == "old":
                # A pre-change starter exports its filled default without BIG_LIST_SET.
                env["BIG_LIST"] = "30g:1 30g:2 30g:4 100g:1 90g:4"
            elif unset == "old-explicit":
                env["BIG_LIST"] = "1g:1"
            elif unset == "default":
                env["BIG_LIST"] = "30g:1 30g:2 30g:4 100g:1 90g:4"
            argv0 = "bash"
            if unset in ("old", "old-explicit"):
                argv0 = "/var/tmp/dittofs-perf/harness/abc/bench/ditto/night.sh"
            r = subprocess.run(["bash", "-c", script, argv0], capture_output=True, text=True, env=env)
            self.assertEqual(r.returncode, 0, r.stderr)
            self.assertEqual(r.stdout.strip(), want)

    def test_the_pair_loop_exports_the_selected_list(self):
        """night.sh's pair loop up to its targets, run as written: the bigwrite list each pair
        exports, for the default list and for explicit ones."""
        with open(os.path.join(HERE, "night.sh")) as f:
            src = f.read()
        start = src.index("\nexport BIGWRITE_BOX\n")
        loop = src[start:src.index('            for target in "${order[@]}"; do', start)]
        loop = loop.replace('if test -x "$WORK/build/bin/dfs"; then', "if true; then")
        script = ("set -euo pipefail\n" + extract_function("tobytes") + extract_function("big_list")
                  + "REPEATS=1 DAY=0 SMOKE=no FLOOR_MIBS=100 START_BOX=420 COMPARISONS='nfs nfs-v41'\n"
                  + "THREADS_LIST='1 2 4 8' BS_LIST='4k 64k 1m' RW_LIST=read FILE_SETS=4k\n"
                  + loop + '            echo "$pair $BIG_LIST"\n        done\n    done\nfi\n')
        for big_list, flag, want in (
                ("30g:1 30g:2 30g:4 100g:1 90g:4", "no",
                 ["nfs 30g:1 30g:2 30g:4 100g:1 90g:4", "nfs-v41 30g:1 30g:4"]),
                ("1g:1", "yes", ["nfs 1g:1", "nfs-v41 1g:1"]),
                ("30g:2 100g:1", "yes", ["nfs 30g:2 100g:1", "nfs-v41 30g:2 100g:1"]),
                ("30g:1 30g:2 30g:4 100g:1 90g:4", "yes",
                 ["nfs 30g:1 30g:2 30g:4 100g:1 90g:4", "nfs-v41 30g:1 30g:2 30g:4 100g:1 90g:4"]),
                ("100g:1", "no", ["nfs 100g:1 30g:1 30g:4", "nfs-v41 30g:1 30g:4"])):
            with self.subTest(BIG_LIST=big_list, BIG_LIST_SET=flag):
                env = {k: v for k, v in os.environ.items()
                       if k not in ("BIG_LIST_FULL", "THREADS_LIST_FULL", "BS_LIST_FULL",
                                    "RW_LIST_FULL", "FILE_SETS_FULL", "COMPACT_BIG_LIST")}
                r = subprocess.run(["bash", "-c", script], capture_output=True, text=True,
                                   env={**env, "BIG_LIST": big_list, "BIG_LIST_SET": flag})
                self.assertEqual(r.returncode, 0, r.stderr)
                self.assertEqual(r.stdout.splitlines(), want)

    def trimmed_night(self, work, v41=False, big_list=None):
        """A competitor night whose bigwrite ran 1g:1 alone on every target; big_list writes
        night.sh's record of the explicit list an operator set."""
        night = competitor_night(work, "2026-11-11", systems=("s3fs",), v41=v41)
        for t in os.listdir(os.path.join(night, "r1")):
            b = os.path.join(night, "r1", t, "bigwrite")
            if not os.path.isdir(b):
                continue
            for name in os.listdir(b):
                if name.startswith("bigwrite-") and name.endswith(".json"):
                    os.remove(os.path.join(b, name))
            with open(os.path.join(b, "bigwrite-1g-t1.json"), "w") as f:
                json.dump(fio(350 * 2**20), f)
        if big_list is not None:
            with open(os.path.join(night, "big_list"), "w") as f:
                f.write(big_list + "\n")
        return night

    def test_a_compact_night_that_lost_its_30g_points_is_incomplete(self):
        """No record of an explicit list: the 30 GiB points were lost, not left out."""
        work = tempfile.mkdtemp()
        try:
            night = self.trimmed_night(work)
            out, extra = score(night)
            fig = extra["figures"]["s3fs"]
            self.assertIsNone(fig["areas"]["large sequential writes"])
            self.assertIsNone(fig["score"])
            self.assertNotIn("unmeasured", fig)
            self.assertIn("NFS vs s3fs large sequential writes: incomplete, large sequential writes, 30G x 1 thread not measured",
                          extra["failures"])
            self.assertIsNotNone(extra["figures"]["nfs"]["score"])
            self.assertEqual(night_gate(night), 1)
        finally:
            shutil.rmtree(work)

    def test_an_explicit_big_list_scores_a_competitor_on_its_other_areas(self):
        work = tempfile.mkdtemp()
        try:
            night = self.trimmed_night(work, big_list="1g:1")
            out, extra = score(night)
            fig = extra["figures"]["s3fs"]
            self.assertIn("unmeasured", fig)
            self.assertEqual(fig["unmeasured"], ["large sequential writes"])
            self.assertIsNone(fig["areas"]["large sequential writes"])
            seq, rnd, files = (fig["areas"][a] for a in ("sequential", "random", "small files"))
            self.assertAlmostEqual(fig["score"], (seq * rnd * files) ** (1 / 3), places=9)
            other = sum(len(v) for a, v in load_score().COMPACT_POINTS.items() if a != "large sequential writes")
            self.assertEqual(len(fig["points"]), other, "the figure holds the points it is scored on")
            self.assertEqual(extra["failures"], [])
            self.assertIn("NFS vs s3fs large sequential writes: not measured, the night's BIG_LIST (1g:1) "
                          "left out 30G x 1 thread, 30G x 4 threads", extra["notes"])
            lines = out.splitlines()
            self.assertRegex(lines[0], r"; vs s3fs over NFS vs s3fs \d+% on 3 of 4 areas")
            self.assertIn("Large sequential writes not measured", lines)
            self.assertIsNotNone(extra["figures"]["nfs"]["score"])
            self.assertNotIn("unmeasured", extra["figures"]["nfs"])
            self.assertEqual(night_gate(night), 0)
            # The competitor alone, as COMPARISONS=s3fs runs it: its figure heads the title.
            with open(os.path.join(night, "comparisons"), "w") as f:
                f.write("s3fs\n")
            out, _ = score(night)
            self.assertRegex(out.splitlines()[0], r"^DittoFS at \d+% of s3fs over NFS vs s3fs on 3 of 4 areas;")
            self.assertEqual(night_gate(night), 0)
        finally:
            shutil.rmtree(work)

    def test_a_blank_list_is_no_list(self):
        """A record with nothing in it leaves nothing out: the lost 30 GiB points are a failure."""
        work = tempfile.mkdtemp()
        try:
            night = self.trimmed_night(work, big_list=" ")
            _, extra = score(night)
            fig = extra["figures"]["s3fs"]
            self.assertNotIn("unmeasured", fig)
            self.assertIsNone(fig["score"])
            self.assertEqual(night_gate(night), 1)
        finally:
            shutil.rmtree(work)

    def test_an_unmeasured_area_shows_no_figures_and_keeps_its_points(self):
        """A list naming 30g:1 alone: the area is not measured and its measured 30g:1 is not shown,
        not even as the worst point where s3fs beats DittoFS fourfold, but the night stores it, as
        it stores every point it measured."""
        work = tempfile.mkdtemp()
        try:
            night = competitor_night(work, "2026-11-11", systems=("s3fs",), v41=False)
            for t in os.listdir(os.path.join(night, "r1")):
                p = os.path.join(night, "r1", t, "bigwrite", "bigwrite-30g-t4.json")
                if os.path.exists(p):
                    os.remove(p)
            s3fs_30g_t1 = os.path.join(night, "r1", "s3fs", "bigwrite", "bigwrite-30g-t1.json")
            with open(s3fs_30g_t1, "w") as f:
                json.dump(fio(4 * 700 * 2**20), f)
            with open(os.path.join(night, "big_list"), "w") as f:
                f.write("30g:1\n")
            out, extra = score(night)
            fig = extra["figures"]["s3fs"]
            self.assertEqual(fig["points"]["bigwrite-30g-t1"]["ratio"], 0.25)
            self.assertEqual(fig["unmeasured"], ["large sequential writes"])
            self.assertIn("bigwrite-30g-t1", fig["points"])
            seq, rnd, files = (fig["areas"][a] for a in ("sequential", "random", "small files"))
            self.assertAlmostEqual(fig["score"], (seq * rnd * files) ** (1 / 3), places=9)
            self.assertIn("Large sequential writes not measured", out.splitlines())
            worst = [l for l in out.splitlines() if l.startswith("Worst over NFS vs s3fs:")]
            self.assertEqual(len(worst), 1)
            self.assertNotIn("large sequential writes", worst[0])
            self.assertNotIn("30G, 1 thread n/a", out)
        finally:
            shutil.rmtree(work)

    def test_a_smoke_run_scores_what_it_measured_under_an_explicit_list(self):
        """A smoke run scores the points it measured, so an explicit list leaves nothing out."""
        work = tempfile.mkdtemp()
        try:
            night = self.trimmed_night(work, big_list="1g:1")
            _, extra = score(night, env={"SMOKE": "yes"})
            fig = extra["figures"]["s3fs"]
            self.assertNotIn("unmeasured", fig)
            self.assertIn("bigwrite-1g-t1", fig["points"])
            self.assertIsNotNone(fig["areas"]["large sequential writes"])
            self.assertFalse([n for n in extra["notes"] if "BIG_LIST" in n], extra["notes"])
        finally:
            shutil.rmtree(work)

    def test_an_explicit_big_list_leaves_nfs_v41_incomplete(self):
        """nfs-v41 is a core figure on the compact set: an explicit list never trims it."""
        work = tempfile.mkdtemp()
        try:
            night = self.trimmed_night(work, v41=True, big_list="1g:1")
            _, extra = score(night)
            self.assertIsNone(extra["figures"]["nfs-v41"]["score"])
            self.assertNotIn("unmeasured", extra["figures"]["nfs-v41"])
            self.assertIn("NFSv4.1 large sequential writes: incomplete, large sequential writes, 30G x 1 thread not measured",
                          extra["failures"])
            self.assertIsNotNone(extra["figures"]["s3fs-v41"]["score"])
            self.assertEqual(night_gate(night), 1)
        finally:
            shutil.rmtree(work)

    def test_the_night_records_an_explicit_list_alone(self):
        with open(os.path.join(HERE, "night.sh")) as f:
            line = next(x for x in f if '"$NIGHT/big_list"' in x and not x.lstrip().startswith("#"))
        for flag, want in (("yes", "1g:1\n"), ("no", None)):
            with self.subTest(BIG_LIST_SET=flag):
                night = tempfile.mkdtemp()
                try:
                    r = subprocess.run(["bash", "-c", "set -euo pipefail\n" + line], capture_output=True, text=True,
                                       env={**os.environ, "NIGHT": night, "BIG_LIST": "1g:1", "BIG_LIST_SET": flag})
                    self.assertEqual(r.returncode, 0, r.stderr)
                    path = os.path.join(night, "big_list")
                    self.assertEqual(open(path).read() if os.path.exists(path) else None, want)
                finally:
                    shutil.rmtree(night)


class NightDirectory(unittest.TestCase):
    """night_dir, the run's results directory, through the real function with date stubbed."""

    STAMP = "2026-12-17-020532"

    def night_dir(self, work, smoke="no", dt_out=None):
        bin_dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, bin_dir)
        with open(os.path.join(bin_dir, "date"), "w") as f:
            f.write(f"#!/bin/sh\necho {self.STAMP}\n")
        os.chmod(os.path.join(bin_dir, "date"), 0o755)
        env = {k: v for k, v in os.environ.items() if k not in ("DT_OUT", "SMOKE", "WORK")}
        env.update(PATH=bin_dir + os.pathsep + env.get("PATH", ""), WORK=work, SMOKE=smoke)
        if dt_out is not None:
            env["DT_OUT"] = dt_out
        r = subprocess.run(["bash", "-c", "set -euo pipefail\n" + extract_function("night_dir") + "\nnight_dir"],
                           capture_output=True, text=True, env=env)
        self.assertEqual(r.returncode, 0, r.stderr)
        return r.stdout.strip()

    def test_only_the_scheduled_night_takes_the_date(self):
        work = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, work)
        day, stamp = os.path.join(work, "2026-12-17"), os.path.join(work, self.STAMP)
        self.assertEqual(self.night_dir(work, dt_out="/out"), day, "the scheduled night")
        self.assertEqual(self.night_dir(work), stamp, "a run by hand, the date still free")
        self.assertEqual(self.night_dir(work, smoke="yes", dt_out="/out"),
                         os.path.join(work, "smoke-" + self.STAMP), "a smoke run")
        os.mkdir(day)
        self.assertEqual(self.night_dir(work, dt_out="/out"), stamp, "a second scheduled run")

    def test_the_night_is_named_by_night_dir(self):
        with open(os.path.join(HERE, "night.sh")) as f:
            src = f.read()
        self.assertEqual(len(re.findall(r'^NIGHT=', src, re.M)), 1)
        self.assertIn('\nNIGHT="$(night_dir)"\n', src)


if __name__ == "__main__":
    unittest.main()
