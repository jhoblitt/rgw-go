# shellcheck shell=bash
# Sourced by the other scripts here: where the work directory is, and where
# the repository is. Not a command of its own.

# olhsched_work echoes the work directory, made if it is missing. Everything
# the harness writes -- exported trees, logs, tallies -- goes under it.
# OLHSCHED_WORK names it; otherwise it is olhsched/ under TMPDIR, which must
# be set and must not be /tmp (see the README).
olhsched_work() {
  local work=${OLHSCHED_WORK:-}
  if [ -z "$work" ]; then
    if [ -z "${TMPDIR:-}" ]; then
      echo "set OLHSCHED_WORK or TMPDIR to a directory for the exported trees and logs" >&2
      return 1
    fi
    case "${TMPDIR%/}" in
      /tmp | /tmp/*)
        echo "TMPDIR is $TMPDIR; this repository's scratch never goes under /tmp (README)" >&2
        return 1
        ;;
    esac
    work=${TMPDIR%/}/olhsched
  fi
  mkdir -p "$work" || return 1
  echo "$work"
}

# olhsched_repo echoes the top of the checkout this script belongs to, so that
# a worktree runs against its own branches and never another's.
olhsched_repo() {
  git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel
}
