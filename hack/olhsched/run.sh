#!/usr/bin/env bash
# usage: run.sh TAG SEEDS FOCUS TREE...
# Copies the families into each TREE's driver specs and runs the specs FOCUS
# matches, tree after tree, under one hold of a host build slot. Each tree's
# tallies go to out/TAG/<tree>-<part>.tsv and its output to logs/TAG-<tree>.log,
# both under the work directory.
#
# SEEDS is how many schedules each random family draws. Every family at 2000 on
# two trees is the full run; see the README for what that costs.
#
# GOBUILD, when set, is the command every go command runs through: on a host
# that serialises builds it is that wrapper, and one run.sh takes one slot for
# every tree (in-slot.sh), not one per tree.
set -euo pipefail
# shellcheck source=hack/olhsched/lib.sh
. "$(dirname "$0")/lib.sh"
tag=${1:?usage: run.sh TAG SEEDS FOCUS TREE...}
seeds=${2:?usage: run.sh TAG SEEDS FOCUS TREE...}
focus=${3:?usage: run.sh TAG SEEDS FOCUS TREE...}
shift 3
[ "$#" -gt 0 ] || { echo "name at least one tree (export.sh makes them)" >&2; exit 1; }
here=$(cd "$(dirname "$0")" && pwd)
work=$(olhsched_work)
mkdir -p "$work/out/$tag" "$work/logs" "$work/tmp"
for tree in "$@"; do
  [ -d "$work/trees/$tree/internal/driver" ] || {
    echo "no tree $tree under $work/trees; run export.sh first" >&2
    exit 1
  }
  cp "$here"/testdata/*_test.go "$work/trees/$tree/internal/driver/"
done
export OLHSCHED_HERE=$here OLHSCHED_WORK=$work OLHSCHED_TAG=$tag OLHSCHED_FOCUS=$focus
export V21ADV_OUT=$work/out/$tag
export V21ADV_SEEDS=$seeds V22ADV_SEEDS=$seeds V23R_SEEDS=$seeds V33ADV_SEEDS=$seeds
# The go build's own scratch, kept beside the work the run writes.
export TMPDIR=$work/tmp GOWORK=off
exec ${GOBUILD:-} bash "$here/in-slot.sh" "$@"
