"""Print the verdicts two trees of one run disagree about, by more than a
tolerance.

For each part both trees wrote, it sums runs= tallies (or counts lines) by the
line with its digits, seeds and drawn tags stripped, so that two runs of the
same family over different schedules compare: what is left is the shape of the
answer, and a shape one tree reaches far more often than the other is where to
look.

usage: verdict-diff.py OUTDIR A B [TOL]
"""
import collections
import glob
import os
import re
import sys

out, a, b = sys.argv[1], sys.argv[2], sys.argv[3]
tol = int(sys.argv[4]) if len(sys.argv) > 4 else 2


def load(path):
    c = collections.Counter()
    for line in open(path):
        line = line.rstrip("\n")
        m = re.search(r"runs=(\d+)", line)
        n = int(m.group(1)) if m else 1
        key = re.sub(r"runs=\d+|first-seed=\d+|seed=\d+", "", line)
        key = re.sub(r"\{[a-z0-9]{6}:", "{TAG:", key)
        key = re.sub(r"\d+ms", "Nms", key)
        key = re.sub(r"(positions|steps|step|k)=\d+", r"\1=N", key)
        key = re.sub(r"=\d+(\s|$)", r"=N\1", key)
        c[key] += n
    return c


for apath in sorted(glob.glob(os.path.join(out, a + "-*.tsv"))):
    part = os.path.basename(apath)[len(a) + 1:]
    bpath = os.path.join(out, b + "-" + part)
    if not os.path.exists(bpath):
        continue
    ca, cb = load(apath), load(bpath)
    diffs = []
    for k in sorted(set(ca) | set(cb)):
        if abs(ca[k] - cb[k]) > tol:
            diffs.append("  %s=%d %s=%d\t%s" % (a, ca[k], b, cb[k], k[:220]))
    if diffs:
        print("=== " + part)
        print("\n".join(diffs[:12]))
