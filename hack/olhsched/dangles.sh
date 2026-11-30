#!/usr/bin/env bash
# usage: dangles.sh TAG TREE
# Counts, per part TREE wrote in run TAG, the lines that show a state the
# invariants forbid: a list entry naming nothing, an OLH naming a missing
# version, a delete answered 204 whose version stayed, or a marker delete
# undone. A non-zero count is what to read in out/TAG/TREE-<part>.tsv.
set -uo pipefail
# shellcheck source=hack/olhsched/lib.sh
. "$(dirname "$0")/lib.sh"
tag=${1:?usage: dangles.sh TAG TREE}
tree=${2:?usage: dangles.sh TAG TREE}
out=$(olhsched_work)/out/$tag
for f in "$out/$tree"-*.tsv; do
  part=${f#"$out/$tree"-}
  part=${part%.tsv}
  n=$(grep -c -E 'LISTED-NOT-STORED|OLH-NAMES-MISSING|LOST-DELETE|list=true\]|ACKED-DELETE-KEPT|ACKNOWLEDGED-MARKER-DELETE-UNDONE' "$f")
  echo "$part $n"
done
