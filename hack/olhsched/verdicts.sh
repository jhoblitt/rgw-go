#!/usr/bin/env bash
# usage: verdicts.sh TAG PART TREE...
# Sums the runs= tallies of PART by family and verdict, its first two columns,
# one block per tree, so that two trees' verdict counts sit side by side.
set -uo pipefail
# shellcheck source=hack/olhsched/lib.sh
. "$(dirname "$0")/lib.sh"
tag=${1:?usage: verdicts.sh TAG PART TREE...}
part=${2:?usage: verdicts.sh TAG PART TREE...}
shift 2
out=$(olhsched_work)/out/$tag
for tree in "$@"; do
  awk -F'\t' -v t="$tree" '{
    n = 0
    for (i = 1; i <= NF; i++) if ($i ~ /^runs=/) { sub(/^runs=/, "", $i); n = $i }
    if (n > 0) s[$1 "\t" $2] += n
  } END { for (k in s) print t "\t" k "\t" s[k] }' "$out/$tree-$part.tsv"
done | sort -t$'\t' -k2,3 -k1,1
