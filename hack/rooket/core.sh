#!/usr/bin/env bash
# Reports the cores that crashing Ceph clients left in a release's toolbox, as
# backtraces fit for a public artifact, or checks that a crash yields one. The
# work and what may be published are hack/corereport's.
#
# Usage: core.sh squid|tentacle DIR
#        core.sh --self-test squid|tentacle
set -euo pipefail

# DIR is the caller's, so it is resolved before the command runs from the
# repository's root.
args=("$@")
if [[ "${1:-}" != --self-test && -n "${2:-}" ]]; then
	args[1]=$(realpath -m "$2")
fi
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
exec go run ./hack/corereport "${args[@]}"
