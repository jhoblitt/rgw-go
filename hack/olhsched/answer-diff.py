"""Compare two trees' answers, schedule by schedule, for one part of a run.

Where verdict-diff.py counts the shapes of lines, this pairs the two trees by
the schedule that produced them and says which way each answer moved. That is
how the invariants are read: a change of answer is allowed in one direction and
not the other, and the direction is invisible in a tally.

It reads the lines of OUTDIR/<tree>-PART.tsv whose first three fields name the
family, the arm and the release and that carry `seed=`, `put=` and `del=` --
V33ADV's line shape. A family with another shape needs its own reader.

usage: answer-diff.py OUTDIR PART A B
"""
import collections
import re
import sys

out, part, a, b = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]


def load(tree):
    rows = {}
    for line in open("%s/%s-%s.tsv" % (out, tree, part)):
        fields = line.rstrip("\n").split("\t")
        m = re.search(r"put=(\S+) del=(\S+)", line)
        seed = re.search(r"\bseed=(\d+)", line)
        if len(fields) < 4 or not m or not seed:
            continue
        rows[(fields[0], fields[1], fields[2], seed.group(1))] = {
            "put": m.group(1),
            "del": m.group(2),
            "verdicts": fields[-1],
        }
    return rows


ra, rb = load(a), load(b)
shared = sorted(set(ra) & set(rb))
print("schedules: %s=%d %s=%d paired=%d" % (a, len(ra), b, len(rb), len(shared)))

moves = {"put": collections.Counter(), "del": collections.Counter()}
verdicts = collections.Counter()
first = {}
for k in shared:
    x, y = ra[k], rb[k]
    for which in ("put", "del"):
        moves[which][(x[which], y[which])] += 1
        if x[which] != y[which]:
            first.setdefault((which, x[which], y[which]), k)
    verdicts[(x["verdicts"], y["verdicts"])] += 1
    if x["verdicts"] != y["verdicts"]:
        first.setdefault(("verdicts", x["verdicts"], y["verdicts"]), k)

for which in ("put", "del"):
    print("\nthe %s's answer, %s -> %s:" % (which, a, b))
    for (x, y), n in sorted(moves[which].items()):
        print("  %-12s -> %-12s %6d%s" % (x, y, n, "   CHANGED" if x != y else ""))
print("\nverdicts that differ, %s -> %s:" % (a, b))
for (x, y), n in sorted(verdicts.items()):
    if x != y:
        print("  %-30s -> %-30s %6d" % (x[:30], y[:30], n))
if first:
    print("\nthe first schedule of each change, to read in the tsv:")
    for key, k in sorted(first.items()):
        print("  %-60s %s" % (" ".join(key)[:60], " ".join(k)))
