#!/usr/bin/env bash
# usage: summ.sh TAG A B
# Diffs the summary lines, those naming tree=, of every part A wrote in run TAG
# against B's, with the tree's own name taken out. One screen, where cmp.sh is
# every schedule.
set -uo pipefail
# shellcheck source=hack/olhsched/lib.sh
. "$(dirname "$0")/lib.sh"
tag=${1:?usage: summ.sh TAG A B}
a=${2:?usage: summ.sh TAG A B}
b=${3:?usage: summ.sh TAG A B}
out=$(olhsched_work)/out/$tag
diff <(cat "$out/$a"-*.tsv | grep 'tree=' | sed "s/tree=$a/tree=X/" | sort) \
     <(cat "$out/$b"-*.tsv | grep 'tree=' | sed "s/tree=$b/tree=X/" | sort)
