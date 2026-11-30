#!/usr/bin/env bash
# usage: export.sh NAME REF [REPO]
# Exports REF's Go sources as the tree NAME under the work directory, replacing
# any tree of that name, and prints its path. REPO defaults to the checkout
# this script belongs to.
#
# A tree is an export, not a worktree: the harness runs several commits at once
# and writes its families into each one, which a shared worktree cannot take.
set -euo pipefail
# shellcheck source=hack/olhsched/lib.sh
. "$(dirname "$0")/lib.sh"
name=${1:?usage: export.sh NAME REF [REPO]}
ref=${2:?usage: export.sh NAME REF [REPO]}
repo=${3:-$(olhsched_repo)}
work=$(olhsched_work)
tree=$work/trees/$name
rm -rf "$tree"
mkdir -p "$tree"
git -C "$repo" archive "$ref" go.mod go.sum internal test/bench/seam | tar -x -C "$tree"
echo "$tree"
