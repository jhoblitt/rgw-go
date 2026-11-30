#!/usr/bin/env bash
# usage: export-wt.sh NAME [WORKTREE]
# Exports a worktree's working files as the tree NAME: its HEAD's Go sources
# with the worktree's own internal/, changed and untracked files included, laid
# over them. WORKTREE defaults to the checkout this script belongs to.
#
# This is how a branch is measured before it is committed; export.sh is for a
# ref that is.
set -euo pipefail
# shellcheck source=hack/olhsched/lib.sh
. "$(dirname "$0")/lib.sh"
name=${1:?usage: export-wt.sh NAME [WORKTREE]}
wt=${2:-$(olhsched_repo)}
tree=$("$(dirname "$0")/export.sh" "$name" HEAD "$wt")
git -C "$wt" diff --name-only HEAD -- internal | while read -r f; do
  if [ -e "$wt/$f" ]; then
    mkdir -p "$(dirname "$tree/$f")"
    cp "$wt/$f" "$tree/$f"
  else
    rm -f "$tree/$f"
  fi
done
git -C "$wt" ls-files --others --exclude-standard -- internal | while read -r f; do
  mkdir -p "$(dirname "$tree/$f")"
  cp "$wt/$f" "$tree/$f"
done
echo "$tree"
