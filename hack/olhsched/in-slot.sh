#!/usr/bin/env bash
# usage: run.sh TAG SEEDS FOCUS TREE...
# The part of a run that holds a build slot: one `go test` of the driver
# package per tree, in order. run.sh sets its environment and is the only
# caller; it is a second script so that one run holds one slot for every tree.
set -uo pipefail
here=${OLHSCHED_HERE:?run.sh sets this}
work=${OLHSCHED_WORK:?run.sh sets this}
tag=${OLHSCHED_TAG:?run.sh sets this}
focus=${OLHSCHED_FOCUS:?run.sh sets this}
tags=$(cd "$here/../.." && make print-go-tags)
for tree in "$@"; do
  # The families cover several branches at once, and each reads the test-only
  # exports the tree it runs on has: the tags say which ones are there.
  t=$tags
  if grep -q SetRelistCapForTest "$work/trees/$tree/internal/driver/olh_export_test.go"; then t=$t,v21cap; fi
  if grep -q SetRelistBackstopForTest "$work/trees/$tree/internal/driver/olh_export_test.go"; then t=$t,v21bs; fi
  if [ -e "$work/trees/$tree/internal/driver/link_removal.go" ]; then t=$t,v25; fi
  log=$work/logs/$tag-$tree.log
  rc=0
  (
    cd "$work/trees/$tree" || exit 1
    V21ADV_TREE="$tree" go test -trimpath "-tags=$t" -count=1 -timeout=90m \
      ./internal/driver/ -run 'TestDriver$' "-ginkgo.focus=$focus" -ginkgo.no-color
  ) > "$log" 2>&1 || rc=$?
  echo "exit=$rc" >> "$log"
  echo "== $tree (tags=$t)"
  tail -4 "$log"
done
