"""Apply a mutation to an exported tree's sources, so that a family can be
shown to bite: revert the behaviour a family is meant to catch, run the family
on the mutated tree, and read which verdicts appear. A family that answers the
same on a tree whose behaviour is gone measures nothing.

A mutation is a file of whole-line replacements, each named by the path it
applies to, relative to the tree:

    # what the mutation reverts, and which family must notice
    file internal/driver/put_versioned.go
    --- old
    <the lines as they are, verbatim, tabs included>
    --- new
    <what to put there>

`file` may repeat, and one file may carry several old/new pairs. Each old block
must appear exactly once in its file: a pattern that moved is an error, not a
silent no-op, because a mutation that did not apply looks exactly like a
behaviour that was never there.

usage: mutate.py TREE MUTATION...
"""
import sys

tree = sys.argv[1]
if not sys.argv[2:]:
    raise SystemExit(__doc__)


def hunks(path):
    """The (file, old, new) triples of a mutation file, in order."""
    out, name, old, new, at = [], None, [], [], None
    for line in open(path):
        line = line.rstrip("\n")
        if line.startswith("file "):
            if at is not None:
                out.append((name, old, new))
                old, new = [], []
            name, at = line[len("file "):].strip(), None
        elif line == "--- old":
            if at == "new":
                out.append((name, old, new))
                old, new = [], []
            at = "old"
        elif line == "--- new":
            at = "new"
        elif at == "old":
            old.append(line)
        elif at == "new":
            new.append(line)
        elif line.startswith("#") or not line.strip():
            continue
        else:
            raise SystemExit("%s: stray line outside a block: %r" % (path, line))
    if at == "new":
        out.append((name, old, new))
    if not out:
        raise SystemExit("%s: no file/old/new blocks" % path)
    return out


def block(lines):
    return "".join(l + "\n" for l in lines)


for mut in sys.argv[2:]:
    for name, old, new in hunks(mut):
        if not name:
            raise SystemExit("%s: an old/new pair with no file" % mut)
        path = tree.rstrip("/") + "/" + name
        src = open(path).read()
        o, n = block(old), block(new)
        if src.count(o) != 1:
            raise SystemExit("%s: %s: the old block appears %d times" % (mut, name, src.count(o)))
        open(path, "w").write(src.replace(o, n))
        print("applied %s to %s" % (mut, name))
