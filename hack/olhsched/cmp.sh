#!/usr/bin/env bash
# usage: cmp.sh TAG A B
# For each part A wrote in run TAG, prints the lines that differ from B's part
# of the same name, each file sorted first, since a random family's tallies
# come out in schedule order and the order carries nothing.
#
# This is the differential: a family's value is what one tree answers and the
# other does not.
set -uo pipefail
# shellcheck source=hack/olhsched/lib.sh
. "$(dirname "$0")/lib.sh"
tag=${1:?usage: cmp.sh TAG A B}
a=${2:?usage: cmp.sh TAG A B}
b=${3:?usage: cmp.sh TAG A B}
out=$(olhsched_work)/out/$tag
for fa in "$out/$a"-*.tsv; do
  part=${fa#"$out/$a"-}
  fb="$out/$b-$part"
  if [ ! -e "$fb" ]; then
    echo "=== $part: only in $a"
    continue
  fi
  d=$(diff <(sort "$fa") <(sort "$fb"))
  if [ -n "$d" ]; then
    echo "=== $part"
    echo "$d"
  fi
done
