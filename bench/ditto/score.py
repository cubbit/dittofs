#!/usr/bin/env python3
"""Scores a run of night.sh: score.py RUN_DIR REPO.

Reads the fio results under RUN_DIR/r<repeat>/<target>/ and writes RUN_DIR/points.csv (one row per
point, target and repeat) and RUN_DIR/summary.json (CTRF: the steps are its tests, the scores are
in its extra), then prints the Slack summary: the first line is the message, the rest its details.
RUN_DIR/alert says what the night means for the Slack alert (night.sh post): new, a flag or a
failure the 7 nights before did not have; same, only ones they had; clear, none.

A night may also hold competitor comparisons — NFS-Ganesha, JuiceFS, rclone and s3fs, at NFSv3
and NFSv4.1 — scored against the same DittoFS result directory at that version, on the compact
point set. Their figures are tracked, never flagged, and never enter the aggregate: the aggregate
is the core SMB and NFS figures alone. A night run with an explicit BIG_LIST, which night.sh
records in RUN_DIR/big_list, may leave out a competitor's 30 GiB points: that comparison's
large-writes area is then not measured, a note rather than a failure, and its figure is the
geometric mean of its other three areas, which the title says. nfs-v41 keeps its full point
set, so the same list leaves it incomplete. A smoke run scores what it measured instead, so
under any list it leaves no area unmeasured and scores nfs-v41 too.

The night holds two core comparisons, each DittoFS against a baseline: over SMB against Samba
(targets dittofs and samba) and over NFS against the kernel's NFS server (targets dittofs-nfs and
knfsd). A point's value on a target is the median of its repeats. Its ratio is DittoFS's
performance over its baseline's: a throughput as it is, a time or a latency inverted, so above 1
DittoFS is faster. Each area's score is the geometric mean of its points' ratios, and each
comparison's figure is the geometric mean of its four areas' scores, so each area weighs the
same. The aggregate is the geometric mean of the two figures, and exists only when both do: a
comparison is complete when every step feeding it finished and each of its points has a value
above zero on both its targets in every repeat. A night with an incomplete comparison posts the
complete figure and says which comparison is missing; a night with no complete comparison at all
says so, and stores no figure for later nights, though the points and areas it did measure are
still stored and feed the later medians. A comparison night.sh's COMPARISONS left out, which the
night's comparisons file does not name, is off: neither scored nor reported missing, so the
night has no aggregate, and its title says the comparison is off. A night with no such file ran
both.

Flags need a noise band, which is set once from the calibration nights (CALIBRATION=yes) and kept
in band.json beside the nights: a point, an area, a figure or the aggregate is flagged when it
falls below its 7-day median by more than its band, and a flag or a failure seen in the 7 nights
before is not reported as new. A point compares with the nights that measured it; an area with
nights whose points in that area are the same, a comparison's figure likewise over all its
points, and the aggregate only when both match, since a different set would move the median
without anything slower. band.json carries the scoring's
version; when the scoring changes its version too, and a stored band with another version is
rebuilt from the
calibration nights instead of trusted, merged so that a rebuild never drops an entity the
file already had. A band may lack entities — those a calibration week that lost a
comparison, or whose guard skipped points, never measured — and those never flag until a
later calibration week fills them in.

score.py scores nfs_night.sh's runs too, whose comparisons file names nfs-night: one comparison,
DittoFS against the kernel's NFS server end to end (RFC 20 section 6.10), in four areas, small
operations, throughput, latency under load and untar. Its runs, history and band sit in a
directory of their own, so its figure and 7-day medians never mix with night.sh's, and a night
of one comparison has no aggregate. Its points are named, so one missing on both targets leaves
its area incomplete rather than scored on fewer points.
"""
import csv
import glob
import json
import math
import os
import re
import statistics
import subprocess
import sys
import time

# The two comparisons: DittoFS against a baseline, each with its pair of targets, its four areas
# and the steps that feed them (a step that did not finish leaves them incomplete). The steps with
# no target of their own (lock, build; the steps.tsv row shows -) feed every comparison; the
# start steps belong to the comparison their target names.
NFS_AREAS = ("sequential", "random", "small files", "large sequential writes")
NFS_STEPS = {"start": NFS_AREAS, "matrix": ("sequential", "random"),
             "files": ("small files",), "bigwrite": ("large sequential writes",)}
# The points every competitor comparison scores: the matrix at 1 and 8 threads, the six small
# file points, and two 30 GiB large writes. A system measured every fourth night cannot carry
# the full set, and every side of its comparison, DittoFS included, scores this same set.
COMPACT_POINTS = {
    "sequential": ("seq-read-1m-t1", "seq-read-1m-t8", "seq-write-1m-t1", "seq-write-1m-t8"),
    "random": ("rand-read-4k-t1", "rand-read-4k-t8", "rand-write-4k-t1", "rand-write-4k-t8"),
    "small files": tuple(f"files-{s}-{k}" for s in ("4k", "64k", "1792k") for k in ("create", "read")),
    "large sequential writes": ("bigwrite-30g-t1", "bigwrite-30g-t4"),
}


def nfs_comparison(target, baseline, label, against, points=None, flags=True):
    """An NFS comparison of DittoFS against one baseline, scored point by point."""
    cmp = {"targets": (target, baseline), "label": label, "against": against,
           "unit": "MiB/s", "kind": "nfs", "areas": NFS_AREAS, "steps": NFS_STEPS}
    if points is not None:
        cmp["points"] = points
    if not flags:
        cmp["flags"] = False
    return cmp


COMPARISONS = {
    "smb": {
        "targets": ("dittofs", "samba"),
        "label": "SMB",
        "against": "Samba",
        "unit": "MiB/s",
        "kind": "smb",
        "areas": ("sequential", "random", "small files", "mailbox"),
        "steps": {"start": ("sequential", "random", "small files", "mailbox"),
                  "matrix": ("sequential", "random"), "mailbox": ("mailbox",),
                  "files": ("small files",)},
    },
    "nfs": nfs_comparison("dittofs-nfs", "knfsd", "NFS", "knfsd"),
    "nfs-v41": nfs_comparison("dittofs-nfs-v41", "knfsd-v41", "NFSv4.1", "knfsd",
                              points=COMPACT_POINTS),
    "ganesha": nfs_comparison("dittofs-nfs", "ganesha", "NFS vs Ganesha", "Ganesha",
                              points=COMPACT_POINTS, flags=False),
    "ganesha-v41": nfs_comparison("dittofs-nfs-v41", "ganesha-v41", "NFSv4.1 vs Ganesha", "Ganesha",
                                  points=COMPACT_POINTS, flags=False),
    "juicefs": nfs_comparison("dittofs-nfs", "juicefs", "NFS vs JuiceFS", "JuiceFS",
                              points=COMPACT_POINTS, flags=False),
    "juicefs-v41": nfs_comparison("dittofs-nfs-v41", "juicefs-v41", "NFSv4.1 vs JuiceFS", "JuiceFS",
                                  points=COMPACT_POINTS, flags=False),
    "rclone": nfs_comparison("dittofs-nfs", "rclone", "NFS vs rclone", "rclone",
                             points=COMPACT_POINTS, flags=False),
    "rclone-v41": nfs_comparison("dittofs-nfs-v41", "rclone-v41", "NFSv4.1 vs rclone", "rclone",
                                 points=COMPACT_POINTS, flags=False),
    "s3fs": nfs_comparison("dittofs-nfs", "s3fs", "NFS vs s3fs", "s3fs",
                           points=COMPACT_POINTS, flags=False),
    "s3fs-v41": nfs_comparison("dittofs-nfs-v41", "s3fs-v41", "NFSv4.1 vs s3fs", "s3fs",
                               points=COMPACT_POINTS, flags=False),
    "nfs-night": {
        "targets": ("dittofs-nfs", "knfsd"),
        "label": "NFS end to end",
        "against": "knfsd",
        "kind": "nfs-night",
        "areas": ("small operations", "throughput", "latency under load", "untar"),
        "steps": {"start": ("small operations", "throughput", "latency under load", "untar"),
                  "smallops": ("small operations",), "throughput": ("throughput",),
                  "latency": ("latency under load",), "untar": ("untar",)},
        "points": {
            "small operations": ("getattr-conn", "getattr-node", "lookup-conn", "lookup-node"),
            "throughput": tuple(f"v{v}-{rw}-n{n}" for v in ("3", "41") for rw in ("read", "write") for n in (1, 4)),
            "latency under load": ("write-p99", "write-rate", "write-random-p99", "write-random-rate"),
            "untar": ("untar-wall",),
        },
    },
}
# The competitor comparisons, tracked beside the core ones. Their regressions never flag and
# their guard skips, which the doubled S3 footprint causes, are notes rather than findings.
COMPETITOR_KEYS = ("ganesha", "juicefs", "rclone", "s3fs")


def is_competitor(cmp_name):
    return cmp_name.split("-")[0] in COMPETITOR_KEYS


# The two comparisons whose figures make the nightly aggregate. A competitor figure is tracked
# beside them and never enters it.
AGGREGATE = ("smb", "nfs")
# The nights, each the comparisons of one script's run: every night.sh comparison, and
# nfs_night.sh's one. A run's comparisons file names its night; a run without one is night.sh's
# aggregate, both comparisons run.
NIGHT_SH = tuple(c for c in COMPARISONS if c != "nfs-night" and not c.endswith("-night"))
NIGHTS = (NIGHT_SH, ("nfs-night",))


def family_of(cmp_name):
    """The night a comparison belongs to."""
    return next(f for f in NIGHTS if cmp_name in f)


def cmps_of(target, family):
    """Every comparison of the night family a target belongs to; none for no target (-) or an
    unknown one. One DittoFS run feeds every comparison at its protocol version."""
    return tuple(c for c in family if target in COMPARISONS[c]["targets"])
MIN_BAND = 0.05
# The noise-band format's version: anything that changes the scoring or the entity names bumps
# it, and a stored band.json with another version is rebuilt from the calibration nights.
BAND_VERSION = 2
FILE_SIZES = {"4k": 4096, "64k": 65536, "1792k": 1792 * 1024}
# The mailbox scenarios: how each one scores (see the simulator's README).
MAILBOX = {
    "logon-outlook-start": "wall",
    "mail-flow": "p99",
    "folder-resort": "wall",
    "search-reindex": "ost-read",
    "ost-full-sync": "p99",
    "logoff-compaction": "wall",
}
# What the summary shows of each area beside its score: {point} is DittoFS vs the baseline on
# that point.
FIGURES = {
    "smb": {
        "sequential": "1M x 8 threads, read {seq-read-1m-t8}, write {seq-write-1m-t8}",
        "random": "4K x 1 thread, read {rand-read-4k-t1}, write {rand-write-4k-t1}; "
                  "4K x 8 threads, read {rand-read-4k-t8}, write {rand-write-4k-t8}",
        "small files": "4K create {files-4k-create}, read {files-4k-read}; 64K create {files-64k-create}, "
                       "read {files-64k-read}; 1.75M create {files-1792k-create}, read {files-1792k-read}",
        "mailbox": "16 users, search re-index {mailbox-search-reindex-u16}, "
                   "mail flow p99 {mailbox-mail-flow-u16} ms, OST full sync p99 {mailbox-ost-full-sync-u16} ms",
    },
    "nfs": {
        "sequential": "1M x 8 threads, read {seq-read-1m-t8}, write {seq-write-1m-t8}",
        "random": "4K x 1 thread, read {rand-read-4k-t1}, write {rand-write-4k-t1}; "
                  "4K x 8 threads, read {rand-read-4k-t8}, write {rand-write-4k-t8}",
        "small files": "4K create {files-4k-create}, read {files-4k-read}; 64K create {files-64k-create}, "
                       "read {files-64k-read}; 1.75M create {files-1792k-create}, read {files-1792k-read}",
        "large sequential writes": "30G, 1 thread {bigwrite-30g-t1}, 4 threads {bigwrite-30g-t4}; "
                                   "90G, 4 threads {bigwrite-90g-t4}",
    },
    "nfs-night": {
        "small operations": "GETATTR/s, one connection {getattr-conn}, the node {getattr-node}; "
                            "LOOKUP/s, one connection {lookup-conn}, the node {lookup-node}",
        "throughput": "MiB/s, NFSv3 read {v3-read-n1}, write {v3-write-n1}, nconnect 4 read {v3-read-n4}, "
                      "write {v3-write-n4}; NFSv4.1 read {v41-read-n1}, write {v41-write-n1}, "
                      "nconnect 4 read {v41-read-n4}, write {v41-write-n4}",
        "latency under load": "4K writes in order, p99 {write-p99} ms, {write-rate} a second; "
                              "at random offsets, p99 {write-random-p99} ms, {write-random-rate} a second",
        "untar": "{untar-wall} s",
    },
}


COMPACT_FIGURES = {
    "sequential": "1M x 1 and 8 threads, read {seq-read-1m-t1} and {seq-read-1m-t8}, "
                  "write {seq-write-1m-t1} and {seq-write-1m-t8}",
    "random": "4K x 1 and 8 threads, read {rand-read-4k-t1} and {rand-read-4k-t8}, "
              "write {rand-write-4k-t1} and {rand-write-4k-t8}",
    "small files": "4K create {files-4k-create}, read {files-4k-read}; 64K create {files-64k-create}, "
                   "read {files-64k-read}; 1.75M create {files-1792k-create}, read {files-1792k-read}",
    "large sequential writes": "30G, 1 thread {bigwrite-30g-t1}, 4 threads {bigwrite-30g-t4}",
}
for _c in ("nfs-v41", "ganesha", "ganesha-v41", "juicefs", "juicefs-v41",
           "rclone", "rclone-v41", "s3fs", "s3fs-v41"):
    FIGURES[_c] = COMPACT_FIGURES


def load(path):
    with open(path) as f:
        return json.load(f)


def walls(path):
    """A wall.tsv's wall times, {point: seconds as text}; none when the file is missing."""
    if not os.path.exists(path):
        return {}
    with open(path) as f:
        return dict(line.rstrip("\n").split("\t") for line in f if line.strip())


def errors(doc):
    return [j["jobname"] for j in doc["jobs"] if j.get("error")]


def p99_ms(doc):
    """The 99th percentile latency of every I/O in a json+ result, reads and writes together."""
    bins = {}
    for job in doc["jobs"]:
        for side in ("read", "write"):
            lat = job[side].get("lat_ns") or job[side].get("clat_ns") or {}
            for ns, n in (lat.get("bins") or {}).items():
                bins[int(ns)] = bins.get(int(ns), 0) + n
    total, seen = sum(bins.values()), 0
    for ns in sorted(bins):
        seen += bins[ns]
        if seen >= 0.99 * total:
            return ns / 1e6
    return None


def measure(target_dir, kind):
    """Every point of one target in one repeat: {name: (area, value, unit, higher_is_better)},
    failures, and the names the disk guard skipped. The same point name exists in several
    comparisons (its targets differ), so the name alone says nothing about the comparison. The
    matrix and files steps feed every comparison; mailbox is smb's alone, bigwrite every NFS
    comparison's. nfs-night's steps are its own."""
    points, failures, skipped = {}, [], []
    def maybe_load(name, path, key="jobs"):
        """fio writes a note into its JSON output when its box kills it — `fio: terminating
        on signal 15` lands in front of the document — and a cut-down file ends mid-object,
        so either is a failure named for its point, not a scoring crash. A file whose JSON
        is whole but shapeless — no jobs array, or an empty one — is the same failure."""
        # key is the field a result is scored by: fio's jobs, or one of nfsops's.
        try:
            doc = load(path)
        except ValueError:
            failures.append(f"{name} result unreadable (cut down by its time box?)")
            return None
        if not isinstance(doc, dict) or not doc.get(key):
            failures.append(f"{name} result has no {key} (cut down by its time box?)")
            return None
        return doc

    if kind == "nfs-night":
        # nfsops's calls a second, its write probe's p99 and the writes a second of the load
        # beside it, fio's 1 MiB sequential MiB/s on each mount, and the untar's wall time.
        for path in sorted(glob.glob(f"{target_dir}/smallops/*.json")):
            name = os.path.basename(path)[:-5]
            doc = maybe_load(name, path, "seconds")
            if doc is not None:
                points[name] = ("small operations", doc.get("calls", 0) / doc["seconds"], "ops/s", True)
        for path in sorted(glob.glob(f"{target_dir}/latency/*.json")):
            name = os.path.basename(path)[:-5]
            doc = maybe_load(name, path, "p99_ms")
            if doc is not None:
                points[name] = ("latency under load", doc["p99_ms"], "ms p99", False)
                points[name.removesuffix("-p99") + "-rate"] = (
                    "latency under load", doc["calls"] / doc["seconds"], "ops/s", True)
        for path in sorted(glob.glob(f"{target_dir}/throughput/*.json")):
            name = os.path.basename(path)[:-5]
            doc = maybe_load(name, path)
            if doc is None:
                continue
            failures += [f"{j} error" for j in errors(doc)]
            side = "read" if "-read-" in name else "write"
            points[name] = ("throughput", doc["jobs"][0][side]["bw_bytes"] / 2**20, "MiB/s", True)
        wall = walls(f"{target_dir}/untar/wall.tsv")
        if "untar-wall" in wall:
            points["untar-wall"] = ("untar", float(wall["untar-wall"]), "s", False)
        return points, failures, skipped

    for path in sorted(glob.glob(f"{target_dir}/matrix/*.json")):
        name = os.path.basename(path)[:-5]
        if name == "layout":
            continue
        doc = maybe_load(name, path)
        if doc is None:
            continue
        failures += [f"{j} error" for j in errors(doc)]
        side = "read" if "-read-" in name else "write"
        area = "sequential" if name.startswith("seq-") else "random"
        points[name] = (area, doc["jobs"][0][side]["bw_bytes"] / 2**20, "MiB/s", True)
    for path in sorted(glob.glob(f"{target_dir}/files/*.json")):
        name = os.path.basename(path)[:-5]
        doc = maybe_load(name, path)
        if doc is None:
            continue
        failures += [f"{j} error" for j in errors(doc)]
        size = FILE_SIZES[name.split("-")[1]]
        side = "write" if name.endswith("-create") else "read"
        points[name] = ("small files", doc["jobs"][0][side]["bw_bytes"] / size, "files/s", True)
    if kind == "smb":
        wall = walls(f"{target_dir}/mailbox/wall.tsv")
        for path in sorted(glob.glob(f"{target_dir}/mailbox/[0-9][0-9]-*.json")):
            m = re.match(r"\d\d-(.+)-u(\d+)-\d{8}-\d{6}\.json$", os.path.basename(path))
            if not m or m.group(1) not in MAILBOX:
                continue
            name = f"mailbox-{m.group(1)}-u{m.group(2)}"
            doc = maybe_load(name, path)
            if doc is None:
                continue
            failures += [f"{name} {j} error" for j in errors(doc)]
            how = MAILBOX[m.group(1)]
            if how == "wall" and name in wall:
                points[name] = ("mailbox", float(wall[name]), "s", False)
            elif how == "p99" and p99_ms(doc):
                points[name] = ("mailbox", p99_ms(doc), "ms p99", False)
            elif how == "ost-read":
                bw = sum(j["read"]["bw_bytes"] for j in doc["jobs"] if j["jobname"] == "ost-read")
                points[name] = ("mailbox", bw / 2**20, "MiB/s", True)
    else:
        skipped_file = f"{target_dir}/bigwrite/skipped.tsv"
        if os.path.exists(skipped_file):
            with open(skipped_file) as f:
                skipped += [line.split("\t")[0] for line in f if line.strip()]
        for path in sorted(glob.glob(f"{target_dir}/bigwrite/*.json")):
            name = os.path.basename(path)[:-5]
            doc = maybe_load(name, path)
            if doc is None:
                continue
            failures += [f"{j} error" for j in errors(doc)]
            points[name] = ("large sequential writes", doc["jobs"][0]["write"]["bw_bytes"] / 2**20,
                            "MiB/s", True)
    return points, failures, skipped


def geomean(values):
    """The geometric mean, or None when there is nothing to average or a value is missing or not above zero."""
    values = list(values)
    if not values or any(v is None or v <= 0 for v in values):
        return None
    return math.exp(sum(map(math.log, values)) / len(values))


def headline(ratios, area_of, areas, complete=None):
    """Each of areas' score and their geometric mean, from {point: ratio}: None for an area not
    in complete, and for the headline unless all areas are."""
    complete = areas if complete is None else complete
    scores = {a: geomean(r for p, r in ratios.items() if area_of[p] == a) if a in complete else None
              for a in areas}
    return scores, geomean(scores.values())


def label(name):
    """A flagged entity or a point in plain words. A flag carries its comparison —
    nfs:bigwrite-100g-t1, smb:random or smb:score — except the aggregate, score; the caller
    adds the comparison where one is missing. A point name never contains a colon."""
    if name == "score":
        return "the aggregate figure"
    if ":" in name:
        cmp_name, _, name = name.partition(":")
    else:
        cmp_name = None
    if name == "score" and cmp_name in COMPARISONS:
        return f"the {COMPARISONS[cmp_name]['label']} figure"
    if name in COMPARISONS.get(cmp_name, {}).get("areas", ()):
        return f"the {name} area"
    m = re.match(r"(seq|rand)-(read|write)-(\w+)-t(\d+)$", name)
    if m:
        kind = "sequential" if m.group(1) == "seq" else "random"
        n = int(m.group(4))
        return f"{kind} {m.group(2)} {m.group(3).upper()} x {n} thread{'s' if n > 1 else ''}"
    m = re.match(r"files-(\w+)-(create|read)$", name)
    if m:
        size = "1.75M" if m.group(1) == "1792k" else m.group(1).upper()
        return f"{'creating' if m.group(2) == 'create' else 'reading'} {size} files"
    m = re.match(r"mailbox-(.+)-u(\d+)$", name)
    if m:
        return f"mailbox {m.group(1).split('-')[0]}, {m.group(2)} user{'s' if m.group(2) != '1' else ''}"
    m = re.match(r"bigwrite-(\w+)-t(\d+)$", name)
    if m:
        return f"large sequential writes, {m.group(1).upper()} x {m.group(2)} thread{'s' if int(m.group(2)) > 1 else ''}"
    m = re.match(r"(getattr|lookup)-(conn|node)$", name)
    if m:
        return f"{m.group(1).upper()} {'on one connection' if m.group(2) == 'conn' else 'across the node'}"
    m = re.match(r"v(3|41)-(read|write)-n(\d+)$", name)
    if m:
        return f"NFSv{'3' if m.group(1) == '3' else '4.1'} 1M sequential {m.group(2)}, nconnect {m.group(3)}"
    m = re.match(r"write-(random-)?(p99|rate)$", name)
    if m:
        return f"{'random ' if m.group(1) else ''}4K {'write p99' if m.group(2) == 'p99' else 'writes a second'} under load"
    if name == "untar-wall":
        return "the untar's wall time"
    return name


def pct(x):
    return f"{x * 100:.0f}%" if x is not None else "n/a"


def figure(name, points, targets):
    """DittoFS vs the baseline on a point, each the median of its repeats, files/s as MiB/s
    (times the file size) and the rest in its own unit; n/a for a point without a value."""
    if name not in points:
        return "n/a"
    p = points[name]
    scale = FILE_SIZES[name.split("-")[1]] / 2**20 if p["unit"] == "files/s" else 1
    values = (statistics.median(p[t]) * scale for t in targets)
    return " vs ".join(f"{v:.0f}" if v >= 10 else f"{v:.2g}" for v in values)


def figures_of(extra):
    """A night's extra as {comparison: figure-extra}: a summary from before the NFS comparison
    was one SMB figure in the flat keys, which maps to the same shape."""
    if "figures" in extra:
        return extra["figures"]
    return {"smb": extra}


def history(work, night):
    """The summaries of the nights before this one, oldest first. A night whose summary cannot
    be read — a run cut down before score.py finished — is skipped, not fatal: it can stay on
    the disk for its 30 days, so a crash would shadow every night after it too."""
    out = []
    for path in sorted(glob.glob(f"{work}/20[0-9][0-9]-[0-9][0-9]-[0-9][0-9]/summary.json")):
        if os.path.basename(os.path.dirname(path)) >= night:
            continue
        try:
            out.append(load(path)["results"]["extra"])
        except (ValueError, TypeError, KeyError, AttributeError):
            continue
    return out


def aggregate_of(scores, family):
    """The aggregate of one night's or one repeat's figure scores: the geometric mean of its
    night's comparisons', or None unless each exists. A night of one comparison has none."""
    values = [scores.get(c) for c in family]
    return geomean(values) if len(values) > 1 and all(v is not None for v in values) else None


def band(work, nights, family):
    """The noise band per entity from the calibration nights' repeats: every comparison's points,
    areas and figure, and the aggregate. Entities are named <comparison>:<point>, <comparison>:
    <area>, <comparison>:score, and the aggregate score alone. Each calibration repeat's areas
    and figures are computed as a night's are, and the aggregate's spread from the per-repeat
    aggregates, one value per repeat, so a comparison that moves opposite the other shows in it.
    The file carries the scoring's version: one changed on develop turns the stored bands into
    so much noise, so they are rebuilt instead of trusted."""
    path = f"{work}/band.json"
    stored = {}
    if os.path.exists(path):
        try:
            saved = load(path)
            # The file is the night's own output, so a mismatched version is a different
            # scoring's noise and a missing bands pair is a cut-down write: neither is a
            # reason to crash the scoring of every night that follows.
            if saved.get("version") == BAND_VERSION and isinstance(saved.get("bands"), dict):
                stored = saved["bands"]
        except (ValueError, TypeError, AttributeError):
            pass
    calibrations = [figures_of(n) for n in nights if n.get("mode") == "calibration"]
    if not calibrations:
        return stored or None
    spreads = {}
    for figures in calibrations:
        per_repeat_scores = {c: [] for c in family if COMPARISONS[c].get("flags", True)}
        for cmp_name, fig in figures.items():
            if not COMPARISONS[cmp_name].get("flags", True):
                continue
            for name, p in fig.get("points", {}).items():
                spreads.setdefault(f"{cmp_name}:{name}", []).extend(p["repeat_ratios"])
            repeats = {len(p["repeat_ratios"]) for p in fig.get("points", {}).values()}
            if fig.get("score") is None or len(repeats) != 1 or not repeats:
                continue
            complete = [a for a, v in fig["areas"].items() if v is not None]
            for i in range(repeats.pop()):
                areas, score = headline({name: p["repeat_ratios"][i] for name, p in fig["points"].items()},
                                         {name: p["area"] for name, p in fig["points"].items()},
                                         COMPARISONS[cmp_name]["areas"], complete)
                for name, v in list(areas.items()) + [("score", score)]:
                    if v is not None:
                        spreads.setdefault(f"{cmp_name}:{name}", []).append(v)
                if score is not None:
                    per_repeat_scores.setdefault(cmp_name, []).append(score)
        counts = {len(per_repeat_scores.get(c, ())) for c in AGGREGATE}
        # The aggregate's spread: one value per repeat whose figures all exist on this night.
        if counts and len(counts) == 1 and counts != {0}:
            n = counts.pop()
            for i in range(n):
                agg = aggregate_of({c: per_repeat_scores[c][i] for c in AGGREGATE
                                    if len(per_repeat_scores.get(c, ())) > i}, AGGREGATE)
                if agg is not None:
                    spreads.setdefault("score", []).append(agg)
    if not spreads:
        return stored or None
    result = {}
    for name, ratios in spreads.items():
        mid = statistics.median(ratios)
        dev = sorted(abs(r / mid - 1) for r in ratios)
        result[name] = max(MIN_BAND, dev[int(0.9 * (len(dev) - 1))])
    # The stored band is never lost to a rebuild: the window can only add entities, never
    # drop them. Without the merge, a week that lost a figure would keep the rebuilt band
    # out of the file, and once its nights left the window no entity at all would flag —
    # the ones the week measured included; with it, an NFS-less week leaves the SMB
    # entities saved where they were, and a later calibration week fills the rest in.
    # The price is a freeze on what is stored — stored wins, an entity's band never
    # refreshes on a later week — whose remedy is deleting band.json, which is also the
    # remedy after any change to what a point measures.
    result = {**result, **stored}
    with open(path, "w") as f:
        json.dump({"version": BAND_VERSION, "bands": result}, f, indent=1, sort_keys=True)
    return result


def drive_wear(run):
    """Per drive: GB written during the run and the wear indicator, from nvme smart-log."""
    out = {}
    for after in glob.glob(f"{run}/nvme-after-*.json"):
        dev = after.rsplit("-", 1)[1][:-5]
        try:
            a, b = load(after), load(f"{run}/nvme-before-{dev}.json")
            # A data unit is 1,000 blocks of 512 bytes.
            written = (a["data_units_written"] - b["data_units_written"]) * 512000 / 1e9
            out[dev] = {"written_gb": round(written, 1), "percent_used": a.get("percent_used", a.get("percentage_used"))}
        except (OSError, KeyError, ValueError):
            continue
    return out


def score_comparison(cmp_name, values, meta, steps, repeats, dropped, not_run=frozenset()):
    """One comparison's points, areas and figure, with why it is incomplete when it is. Points
    the disk guard skipped on either target are dropped rather than scored: on a host whose
    space trims them that is the normal way the set scales, and a dropped point is never scored
    for either side. A comparison that lost every point of an area to the guard has no figure
    there — main reports that area empty and the night as having no figure, not a scored zero.
    Which side a skip hit decides what main calls it: one side skipped while the other measured
    is a failure, both sides skipped is a note. not_run holds the named points the night's
    explicit BIG_LIST left out: an area that lost any of them is not measured, the figure's
    "unmeasured" names it, and the figure is the geometric mean of the other areas. A smoke run
    scores what it measured, so it leaves no area unmeasured."""
    cmp = COMPARISONS[cmp_name]
    ditto, base = cmp["targets"]
    attrs = {name: m for (c, name), m in meta.items() if c == cmp_name}
    incomplete = {}
    for s in steps:
        if s["status"] == "ok":
            continue
        # A step with a target belongs to every comparison sharing that target; one without
        # (the row shows -) touches all of them.
        belongs = cmps_of(s["target"], family_of(cmp_name))
        if belongs and cmp_name not in belongs:
            continue
        areas = cmp["areas"] if not belongs else cmp["steps"].get(s["step"], ())
        for a in areas:
            incomplete.setdefault(a, f"{s['step']} {s['target']} r{s['repeat']}: {s['status']}")
    allowed = {name for names in cmp.get("points", {}).values() for name in names}
    points = {}
    for name, by in values.items():
        # A smoke run's tiny points are not the compact names; the compact comparisons score
        # what they measured. A comparison with flags (the core ones, nfs-night) keeps its
        # named set even in a smoke run.
        loose = os.environ.get("SMOKE") == "yes" and COMPARISONS[cmp_name].get("kind") == "nfs" and bool(COMPARISONS[cmp_name].get("points"))
        if name not in attrs or name in dropped or (allowed and not loose and name not in allowed):
            continue
        area, unit, higher = attrs[name]
        missing = [t for t in (ditto, base) for r in repeats if not by.get(t, {}).get(r, 0) > 0]
        if missing:
            incomplete.setdefault(area, f"{label(name)} has no value on {missing[0]}")
            continue

        def perf(v, higher=higher):
            return v if higher else 1 / v

        d, b = by[ditto], by[base]
        points[name] = {"area": area, "unit": unit, "better": "higher" if higher else "lower",
                       ditto: [d[r] for r in repeats], base: [b[r] for r in repeats],
                       "ratio": perf(statistics.median(d.values())) / perf(statistics.median(b.values())),
                       "repeat_ratios": [perf(d[r]) / perf(b[r]) for r in repeats]}
    loose = os.environ.get("SMOKE") == "yes" and cmp.get("kind") == "nfs" and bool(cmp.get("points"))
    unmeasured = [] if loose else [a for a, names in cmp.get("points", {}).items() if not_run & set(names)]
    for a, names in cmp.get("points", {}).items():
        for name in names:
            if loose or a in unmeasured:
                continue
            if name not in attrs and name not in dropped:
                incomplete.setdefault(a, f"{label(name)} not measured")
    scored = [a for a in cmp["areas"] if a not in unmeasured]
    for a in scored:
        if not any(p["area"] == a for p in points.values()):
            incomplete.setdefault(a, "no points")
    areas, score = headline({n: p["ratio"] for n, p in points.items()},
                            {n: p["area"] for n, p in points.items()},
                            scored, [a for a in scored if a not in incomplete])
    fig = {"score": score, "areas": {a: areas.get(a) for a in cmp["areas"]}, "points": points}
    if unmeasured:
        fig["unmeasured"] = unmeasured
    return fig, incomplete


def main():
    run, repo = os.path.abspath(sys.argv[1]), sys.argv[2]
    work, night = os.path.dirname(run), os.path.basename(run)
    mode = "smoke" if os.environ.get("SMOKE") == "yes" else "calibration" if os.environ.get("CALIBRATION") == "yes" else "night"

    with open(f"{run}/steps.tsv") as f:
        steps = list(csv.DictReader(f, delimiter="\t"))
    failures = [f"{s['step']} {s['target']} r{s['repeat']}: {s['status']}" for s in steps if s["status"] != "ok"]

    # values[name][target] = {repeat: value}; the same point name exists in several comparisons
    # (its targets differ), so the name alone says nothing about the comparison, and the
    # attributes are keyed (comparison, name). attrs = (area, unit, higher_is_better)
    values, meta, rows = {}, {}, []
    # skips[target][name] = the repeats whose disk guard skipped that point on that target.
    skips = {}
    family, ran = AGGREGATE, list(AGGREGATE)
    if os.path.exists(f"{run}/comparisons"):
        named = open(f"{run}/comparisons").read().split()
        if "nfs-night" in named:
            family, ran = ("nfs-night",), ["nfs-night"]
        else:
            family = NIGHT_SH
            ran = [c for c in family if c in named]
    # Only the aggregate's comparisons can be "off": a competitor not run tonight is rotated
    # out, not a comparison the night promised. Another script's night has no aggregate at all.
    off = [] if family == ("nfs-night",) else [c for c in AGGREGATE if c not in ran]
    targets = []
    for c in family:
        for t in COMPARISONS[c]["targets"]:
            if t not in targets:
                targets.append(t)
    for rdir in sorted(glob.glob(f"{run}/r[0-9]*")):
        repeat = rdir.rsplit("/r", 1)[1]
        for target in targets:
            if not os.path.isdir(f"{rdir}/{target}"):
                continue
            shared = cmps_of(target, family)
            points, failed, skipped = measure(f"{rdir}/{target}", COMPARISONS[shared[0]]["kind"])
            failures += [f"fio {target} r{repeat}: {j}" for j in failed]
            if skipped:
                # A guard skip drops the point from every comparison that shares this target,
                # with the repeats it hit recorded: classification is per repeat, so a point
                # skipped on one target in one repeat and the other in another reads as what
                # each repeat actually saw.
                for n in skipped:
                    skips.setdefault(target, {}).setdefault(n, set()).add(repeat)
            for name, (area, value, unit, higher) in points.items():
                values.setdefault(name, {}).setdefault(target, {})[repeat] = value
                for cmp_name in shared:
                    meta[(cmp_name, name)] = (area, unit, higher)
                rows.append([night, repeat, target, name, area, f"{value:.4g}", unit, "higher" if higher else "lower"])
    with open(f"{run}/points.csv", "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(["night", "repeat", "target", "point", "area", "value", "unit", "better"])
        w.writerows(rows)
    # Per comparison, a point the guard skipped on one side while the other measured it is
    # one-sided: a real finding, named with the side it hit. Skipped on both sides it is a
    # dropped point, which the summary names once. Each side is decided on its own, so a point
    # one side skipped in one repeat and the other side in another names both.
    one_sided, cmp_dropped, skip_notes = {}, {c: set() for c in ran}, []
    for cmp_name in ran:
        ditto, base = COMPARISONS[cmp_name]["targets"]
        allowed = {name for names in COMPARISONS[cmp_name].get("points", {}).values() for name in names}
        loose = os.environ.get("SMOKE") == "yes" and COMPARISONS[cmp_name].get("kind") == "nfs" and bool(COMPARISONS[cmp_name].get("points"))
        for n in sorted(set(skips.get(ditto, {})) | set(skips.get(base, {}))):
            # A compact comparison scores a named set; a skip outside it is another
            # comparison's point, not its finding. A smoke run scores what it measured.
            if allowed and not loose and n not in allowed:
                continue
            sides = []
            if any(values.get(n, {}).get(base, {}).get(r, 0) > 0 for r in skips.get(ditto, {}).get(n, ())):
                sides.append(ditto)  # DittoFS skipped, the baseline measured
            if any(values.get(n, {}).get(ditto, {}).get(r, 0) > 0 for r in skips.get(base, {}).get(n, ())):
                sides.append(base)  # the baseline skipped, DittoFS measured
            if not sides:
                d_skip = skips.get(ditto, {}).get(n, set())
                s_skip = skips.get(base, {}).get(n, set())
                if d_skip & s_skip:
                    # Both sides explicitly skipped the same repeat: the host had no room.
                    cmp_dropped[cmp_name].add(n)
                    continue
                # One side skipped while the other has no value at all: a missing result,
                # not a dropped point.
                sides = [ditto] if d_skip else [base]
            one_sided[(cmp_name, n)] = sides
            where = (f"{sides[0]} only" if len(sides) == 1
                     else " and on ".join(sides) + ", each in a repeat the other measured")
            hint = "" if cmp_name == "nfs" else f" ({COMPARISONS[cmp_name]['label']})"
            text = f"{n} skipped by the disk guard on {where}: dropped from the figure{hint}"
            # A competitor skip caused by the two-copy guard is a harness bias, a note, not
            # a failure of the system. Its step failures still fail the night.
            # Only an S3-backed baseline's skip can be the doubled-footprint harness bias;
            # a DittoFS-side skip or a Ganesha skip stays a finding.
            s3_base = (sides == [base] and base.split("-")[0] in ("juicefs", "rclone", "s3fs")
                       and any(values.get(n, {}).get(ditto, {}).values()))
            (skip_notes if s3_base else failures).append(text)
    # The points both sides of every comparison skipped: the summary line names them once.
    dropped = sorted(set().union(*cmp_dropped.values()) if cmp_dropped else set())
    notes = list(skip_notes)

    repeats = sorted((rdir.rsplit("/r", 1)[1] for rdir in glob.glob(f"{run}/r[0-9]*")), key=int)
    # The explicit BIG_LIST night.sh recorded, as point names: a competitor's 30 GiB point it
    # left out was not run, which is not a lost value. Without the file the list was the default.
    big_list = None
    if os.path.exists(f"{run}/big_list"):
        big_list = open(f"{run}/big_list").read().split()
    ran_big = {"bigwrite-{}-t{}".format(*p.lower().split(":", 1)) for p in big_list or () if ":" in p}
    figures, incomplete = {}, {}
    for cmp_name in ran:
        # A point skipped on one side is dropped from that comparison's figure too, as it
        # always was: the failure below names the side that skipped it.
        skipped_here = cmp_dropped[cmp_name] | {n for (c, n) in one_sided if c == cmp_name}
        not_run = set()
        # A blank record is an operator's slip, not a list: it leaves nothing out.
        if big_list and is_competitor(cmp_name):
            not_run = {n for names in COMPARISONS[cmp_name].get("points", {}).values() for n in names
                       if n.startswith("bigwrite-") and n not in ran_big}
        fig, why = score_comparison(cmp_name, values, meta, steps, repeats, skipped_here, not_run)
        figures[cmp_name] = fig
        incomplete[cmp_name] = why
        for a in fig.get("unmeasured", ()):
            notes.append(f"{COMPARISONS[cmp_name]['label']} {a}: not measured, the night's BIG_LIST "
                         f"({' '.join(big_list)}) left out "
                         + ", ".join(label(n).split(", ", 1)[-1]
                                     for n in sorted(not_run & set(COMPARISONS[cmp_name]["points"][a]))))
    guard_emptied = set()
    for cmp_name, why in incomplete.items():
        allowed = {name for names in COMPARISONS[cmp_name].get("points", {}).values() for name in names}
        loose = os.environ.get("SMOKE") == "yes" and COMPARISONS[cmp_name].get("kind") == "nfs" and bool(COMPARISONS[cmp_name].get("points"))
        cmp_skips = set()
        for t in COMPARISONS[cmp_name]["targets"]:
            cmp_skips |= set(skips.get(t, {}))
        _, base_target = COMPARISONS[cmp_name]["targets"]
        for a, reason in why.items():
            area_points = COMPARISONS[cmp_name].get("points", {}).get(a, ())
            if is_competitor(cmp_name):
                # Only a competitor baseline's guard, including the S3 two-copy count, can
                # empty its area; a missing point it did not skip stays a failure.
                if area_points and all(n in skips.get(base_target, {}) for n in area_points):
                    guard_emptied.add((cmp_name, a))
                    notes.append(f"{COMPARISONS[cmp_name]['label']} {a} area empty: no room for any of its points")
                continue
            area_skips = cmp_skips & set(area_points) if area_points else cmp_skips
            measured_in_area = [n for (c, n), m in meta.items()
                                if c == cmp_name and m[0] == a and n not in cmp_dropped[cmp_name]
                                and (not allowed or loose or n in allowed)]
            if measured_in_area or not area_skips:
                # A partially-measured area scores what its measured points give it; an
                # unmeasured one with no skips behind it failed for some other reason.
                continue
            # An area with no point at all, every one of them taken by the disk guard —
            # skipped.tsv is bigwrite's alone, so a skip is always this comparison's — is
            # the host's room, not a performance finding: its incompleteness is said once
            # in the notes and never opens the alert, since a host without the room would
            # otherwise sit with its alert open for good. The night still fails, having no
            # figure for the comparison; the one-figure title names the comparison, and the
            # note under it the reason.
            if COMPARISONS[cmp_name].get("kind") == "nfs" and a == "large sequential writes":
                guard_emptied.add((cmp_name, a))
                notes.append(f"{COMPARISONS[cmp_name]['label']} {a} area empty: no room for any of its points")
    # One failure per area, each carrying its comparison: a joined line would turn any
    # change in the areas' set into a brand-new failure and broadcast it.
    failures += [f"{COMPARISONS[c]['label']} {a}: incomplete, {reason}"
                 for c, why in incomplete.items() for a, reason in why.items()
                 if (c, a) not in guard_emptied]
    score = aggregate_of({c: fig["score"] for c, fig in figures.items()}, AGGREGATE)

    nights = history(work, night)[-7:] if mode != "smoke" else []
    bands = band(work, nights, family) if mode == "night" else None
    seen_flags = {f for n in nights for f in n.get("flags", [])}
    seen_failures = {re.sub(r" r\d+:", ":", f) for n in nights for f in n.get("failures", [])}
    flags = []
    # The flagged entities: every comparison's points, areas and figure, and the aggregate.
    now = {}
    for cmp_name, fig in figures.items():
        if not COMPARISONS[cmp_name].get("flags", True):
            continue
        for name, p in fig["points"].items():
            now[f"{cmp_name}:{name}"] = p["ratio"]
        for a, v in fig["areas"].items():
            if v is not None:
                now[f"{cmp_name}:{a}"] = v
        if fig["score"] is not None:
            now[f"{cmp_name}:score"] = fig["score"]
    if score is not None:
        now["score"] = score

    def same_set(figs, cmp_name, area=None):
        """Whether a past night measured exactly tonight's points in one comparison, from
        the per-point ratios every summary stores. An area compares over the points of its
        own area; a comparison's figure and the aggregate over all of them. So a trimmed
        bigwrite point suspends the large-writes area, that comparison's figure and the
        aggregate, while the comparison's other areas keep flagging. A night that measured
        one point more or fewer holds none of tonight's, and
        both directions of that difference lie: a point that comes back after skipped nights
        drops tonight's area against smaller-set medians with nothing slower, and a point
        dropping out the other way hides a real drop. The point's own flag carries its
        regression; the group entities compare only against same-composition nights."""
        def names_of(points):
            return set(n for n, p in points.items() if area is None or p.get("area") == area)
        return names_of(figs.get(cmp_name, {}).get("points", {})) == names_of(figures[cmp_name]["points"])

    def group_entity(name):
        """(is-group, area): an area entity carries its own area, so its comparison holds
        nights that measured that area's points alone; a figure or the aggregate stands
        above the whole comparison and needs all its points matched."""
        if name == "score":
            return True, None
        cmp_name, _, sub = name.partition(":")
        if sub == "score":
            return True, None
        if sub in COMPARISONS[cmp_name]["areas"]:
            return True, sub
        return False, None

    def one(name):
        text = label(name)
        cmp_name = name.partition(":")[0]
        qualifies = cmp_name in COMPARISONS and COMPARISONS[cmp_name]["label"] not in text
        return f"{text} ({COMPARISONS[cmp_name]['label']})" if qualifies else text

    # An entity with a value tonight but no band never flags, silently or otherwise: the
    # summary says which are missing, so a host with a thin calibration week can see it.
    unbanded = []
    if bands:
        # Raw entity names persist, so dt history holds a stable vocabulary whatever the
        # display wording of the day; the summary line renders them.
        unbanded = [f for f in now if f not in bands]
    # past_of feeds the flag loop and the uncompared list; past_aggregates uses same_set alone.
    def past_of(name):
        is_group, group_area = group_entity(name)
        out = []
        for n in nights:
            figs = figures_of(n)
            if name == "score":
                # The aggregate sits on both comparisons: a past night counts only when
                # it measured tonight's points in both, which its figures then describe.
                if not all(same_set(figs, c) for c in AGGREGATE):
                    continue
                v = aggregate_of({c: figs.get(c, {}).get("score") for c in AGGREGATE}, AGGREGATE)
            else:
                cmp_name, _, sub = name.partition(":")
                # The group entities — a figure or an area — compare geomeans, so only a
                # same-composition night holds tonight's: the area's own points for an
                # area, all of the comparison's for the figure. A point's own flag is
                # where a changed point's regression belongs.
                if is_group and not same_set(figs, cmp_name, group_area):
                    continue
                fig = figs.get(cmp_name, {})
                if sub == "score":
                    v = fig.get("score")
                elif sub in fig.get("areas", {}):
                    v = fig.get("areas", {}).get(sub)
                else:
                    v = fig.get("points", {}).get(sub, {}).get("ratio")
            if v is not None:
                out.append(v)
        return out

    # A group entity with a band, cut from every comparison by differing compositions, flags
    # nowhere and lands in no list of the missing: a run of guard-skip nights suspends the
    # group flags without a word unless the summary says so.
    uncompared = []
    uncompared_reasons = {}
    if bands and nights:
        for name in now:
            if not group_entity(name)[0] or name not in bands or past_of(name):
                continue
            uncompared.append(name)
            # No comparable value this week has two causes and the summary must not say
            # "point sets" when a repeat of failed steps is what the week held: nights with
            # tonight's points existed, and the entity simply has no value in them.
            same_set_nights = 0
            for n in nights:
                figs = figures_of(n)
                if name == "score":
                    alike = all(same_set(figs, c) for c in AGGREGATE)
                else:
                    cmp_name, _, sub = name.partition(":")
                    alike = same_set(figs, cmp_name, group_entity(name)[1])
                if alike:
                    same_set_nights += 1
            uncompared_reasons[name] = ("no value" if same_set_nights
                                        else "different point sets")
    if bands and nights:
        for name, v in now.items():
            past = past_of(name)
            if past and name in bands and v < statistics.median(past) * (1 - bands[name]):
                flags.append(name)
    new_flags = [f for f in flags if f not in seen_flags]
    new_failures = [f for f in failures if re.sub(r" r\d+:", ":", f) not in seen_failures]

    with open(f"{run}/alert", "w") as f:
        f.write("new\n" if new_flags or new_failures else "same\n" if flags or failures else "clear\n")

    commit = open(f"{run}/commit").read().strip() if os.path.exists(f"{run}/commit") else ""
    since = next((n.get("commit") for n in reversed(nights) if n.get("commit")), "")
    commits = ""
    if commit and since and since != commit:
        count = subprocess.run(["git", "-C", repo, "rev-list", "--count", f"{since}..{commit}"],
                               capture_output=True, text=True).stdout.strip()
        commits = f" ({count or '?'} commits since `{since[:9]}`)"

    harness = open(f"{run}/harness").read().strip() if os.path.exists(f"{run}/harness") else ""
    extra = {"night": night, "mode": mode, "commit": commit, "harness": harness,
             "score": score, "figures": figures, "off": off, "flags": flags, "failures": failures,
             "dropped": dropped, "notes": notes, "uncompared": uncompared, "uncompared_reasons": uncompared_reasons,
             "unbanded": unbanded, "drives": drive_wear(run)}
    tests = [{"name": f"{s['step']} {s['target']} r{s['repeat']}".replace(" - r-", ""), "suite": ["ditto-nightly"],
              "status": {"ok": "passed", "skipped": "skipped"}.get(s["status"], "failed"), "rawStatus": s["status"],
              "duration": int(float(s["seconds"]) * 1000)} for s in steps]
    started = int(open(f"{run}/started").read()) * 1000 if os.path.exists(f"{run}/started") else 0
    summary = {"tests": len(tests), "passed": sum(t["status"] == "passed" for t in tests),
               "failed": sum(t["status"] == "failed" for t in tests), "skipped": sum(t["status"] == "skipped" for t in tests),
               "pending": 0, "other": 0, "start": started, "stop": int(time.time() * 1000)}
    with open(f"{run}/summary.json", "w") as f:
        json.dump({"reportFormat": "CTRF", "specVersion": "0.0.0", "generatedBy": "bench/ditto/score.py",
                   "results": {"tool": {"name": "ditto-nightly"}, "summary": summary, "tests": tests,
                               "environment": {"commit": commit, "branchName": "develop", "osPlatform": "linux"},
                               "extra": extra}}, f, indent=1)

    # The Slack summary: one post, the aggregate headline and both figures with their areas.
    complete = [c for c in ran if figures[c]["score"] is not None]
    mark = ":warning: " if new_flags or new_failures else ""

    def on_areas(c):
        """How many of a comparison's areas its figure covers, when an explicit BIG_LIST left
        one out, so the title never gives it as a full night's figure."""
        n = len(COMPARISONS[c]["areas"])
        left = n - len(figures[c].get("unmeasured", ()))
        return f" on {left} of {n} areas" if left < n else ""

    def past_aggregates(nights_which):
        """The aggregate over the nights whose figures are all there, as a night computes it —
        gated exactly as the aggregate's flags are: a night counts only when it measured
        tonight's points in both comparisons, so the "was x% last night" and the 7-day median
        beside the title never speak across differing point sets."""
        out = []
        for n in nights_which:
            figs = figures_of(n)
            if not all(same_set(figs, c) for c in AGGREGATE):
                continue
            v = aggregate_of({c: figs.get(c, {}).get("score") for c in AGGREGATE}, AGGREGATE)
            if v is not None:
                out.append(v)
        return out

    if score is not None and all(c in complete for c in AGGREGATE):
        past = past_aggregates(nights)
        trend = f", 7-day median {pct(statistics.median(past))}" if past else ""
        last = past_aggregates(nights[-1:])
        if past and last:
            trend = f"; was {pct(last[0])} last night{trend}"
        npts = sum(len(figures[c]["points"]) for c in AGGREGATE)
        title = f"{mark}DittoFS aggregate at {pct(score)} (vs Samba {pct(figures['smb']['score'])}"
        title += f" and vs knfsd {pct(figures['nfs']['score'])}; geometric mean of the figures, {npts} points{trend})"
        for c in complete:
            if c not in AGGREGATE:
                title += f"; vs {COMPARISONS[c]['against']} over {COMPARISONS[c]['label']} {pct(figures[c]['score'])}{on_areas(c)}"
        missing = [COMPARISONS[x]["label"] for x in ran if x not in complete]
        if missing:
            title += f"; the {' and '.join(missing)} comparison incomplete tonight"
    elif (shown := [c for c in complete if c in AGGREGATE or c == "nfs-v41"] or
          ([] if any(c in ran for c in AGGREGATE + ("nfs-v41",)) else complete)):
        c = shown[0]
        cmp = COMPARISONS[c]
        missing = [COMPARISONS[x]["label"] for x in ran if x not in complete]
        title = f"{mark}DittoFS at {pct(figures[c]['score'])} of {cmp['against']} over {cmp['label']}{on_areas(c)}"
        for x in shown[1:]:
            title += f", and at {pct(figures[x]['score'])} of {COMPARISONS[x]['against']} over {COMPARISONS[x]['label']}{on_areas(x)}"
        for x in complete:
            if x not in shown:
                title += f"; vs {COMPARISONS[x]['against']} over {COMPARISONS[x]['label']} {pct(figures[x]['score'])}{on_areas(x)}"
        if missing:
            title += f"; the {' and '.join(missing)} comparison incomplete tonight"
    else:
        why = "; ".join(f"{COMPARISONS[c]['label']} {a}: {reason}"
                        for c, areas in incomplete.items() for a, reason in areas.items())
        if why.count(";") > 2:
            # Eight clauses of the same refusal is one message too many: the first three,
            # and the count, carry all a reader needs to go look.
            picked = [p.strip() for p in why.split(";")[:3]]
            why = "; ".join(picked) + f"; and {why.count(';') + 1 - len(picked)} more"
        core = "core " if any(c in ran for c in AGGREGATE + ("nfs-v41",)) else ""
        title = f":x: Nightly performance: incomplete, no {core}figure tonight ({why or 'no points'})"
        for c in complete:
            if c not in AGGREGATE and c != "nfs-v41":
                title += f"; vs {COMPARISONS[c]['against']} over {COMPARISONS[c]['label']} {pct(figures[c]['score'])}{on_areas(c)}"
    if off:
        title += f"; the {' and '.join(COMPARISONS[c]['label'] for c in off)} comparison off"

    lines = []
    # Every comparison with points shows its areas, complete or not: a night that only lost its
    # mailbox still has its other three areas' scores to say.
    for c in ran:
        cmp = COMPARISONS[c]
        points = figures[c]["points"]
        if not points:
            continue
        unmeasured = figures[c].get("unmeasured", ())
        # An area the list left out shows no figures, so none of its points is the worst.
        shown = [n for n in points if points[n]["area"] not in unmeasured]
        if shown:
            worst = min(shown, key=lambda n: points[n]["ratio"])
            line = f"Worst over {cmp['label']}: {label(worst)} at {pct(points[worst]['ratio'])}."
            if c == "smb":
                logons = sorted((n for n in points if n.startswith("mailbox-logon")),
                                key=lambda n: int(n.rsplit("-u", 1)[1]))
                if logons:
                    n = logons[-1]
                    line += f" Mailbox, {n.rsplit('-u', 1)[1]} users: logon {1 / points[n]['ratio']:.1f}x Samba's time."
            lines.append(line)
        median = f" (median of {len(repeats)} repeats)" if len(repeats) > 1 else ""
        unit = f" in {cmp['unit']}" if "unit" in cmp else ""
        lines.append(f"{cmp['label']}, DittoFS vs {cmp['against']}{unit}{median}:")
        for a, v in figures[c]["areas"].items():
            # An area the list left out has no figures to show, even for a point it did run.
            if a in unmeasured:
                lines.append(f"{a.capitalize()} not measured")
                continue
            shown = re.sub(r"\{([\w-]+)\}", lambda m: figure(m.group(1), points, cmp["targets"]), FIGURES[c][a])
            lines.append(f"{a.capitalize()} {pct(v) if v is not None else 'incomplete'}: {shown}")
    if mode == "night" and not bands:
        lines.append("No noise band yet, so no flags: it comes from the calibration nights.")
    elif flags:
        old = len(flags) - len(new_flags)
        lines.append("Below their 7-day median: " + (", ".join(one(f) for f in new_flags) or "nothing new")
                     + (f" ({old} already flagged this week)" if old else ""))
    if failures:
        old = len(failures) - len(new_failures)
        lines.append("Failed: " + ("; ".join(new_failures) or "nothing new") + (f" ({old} failing this week already)" if old else ""))
    if dropped:
        lines.append("Skipped by the disk guard, dropped from the figure: " + ", ".join(dropped))
    if notes:
        lines.append("; ".join(notes))
    if uncompared:
        no_value = [one(f) for f in uncompared if uncompared_reasons[f] == "no value"]
        diff_sets = [one(f) for f in uncompared if uncompared_reasons[f] == "different point sets"]
        if diff_sets:
            lines.append("Different point sets this week: " + "; ".join(diff_sets) + " not compared")
        if no_value:
            # A week of incomplete nights with tonight's point sets: the sets match, the
            # values were never there. One line each; saying "different point sets" here
            # would name the one thing the week did not have.
            lines.append("No value for: " + "; ".join(no_value)
                         + " in a week that measured tonight's points")
    if unbanded:
        # Not the no-band-at-all case above: a band that exists yet lacks entities leaves
        # exactly those silent, and the summary says which.
        lines.append("No band yet for: " + "; ".join(one(f) for f in unbanded))
    wear = ", ".join(f"{d} {w['written_gb']} GB written, {w['percent_used']}% used" for d, w in extra["drives"].items())
    host = os.environ.get("SCENARIO_HOST") or os.uname().nodename.split(".")[0]
    lines.append(" · ".join(x for x in (f"develop `{commit[:9]}`{commits}" if commit else "", host, wear, f"`{run}/`") if x))
    print("\n".join([title] + lines))


if __name__ == "__main__":
    main()
