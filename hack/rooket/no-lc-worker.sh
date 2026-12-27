#!/usr/bin/env bash
# Fails when a lifecycle worker the integration specs started for one
# release's cluster still runs, on this host or in the cluster's toolbox, and
# names it. The specs' worker dies with them (internal/testutil/cephtest,
# StartKept); one that did not would act on the next suite's buckets. It is
# found by its cephx entity, client.rgw.lc-worker.<cluster>.<gateway>
# (test/integration/lc_worker_helpers_test.go), in its command line, or its
# keeper's.
#
# NAME is looked for in place of the cluster's, for the script's own spec, whose
# worker no other check on the cluster may take for one left behind.
#
# Usage: no-lc-worker.sh squid|tentacle [NAME]
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly here
readonly script=no-lc-worker.sh
# shellcheck source=hack/rooket/lib.sh
source "${here}/lib.sh"
use_release "${1:-}"

name=${2:-${ROOKET_NAME}}
on_host=$(lc_workers "${name}" sh)
in_toolbox=$(lc_workers "${name}" toolbox sh)
if [[ -n "${on_host}${in_toolbox}" ]]; then
	die "a lifecycle worker is left behind; kill it first: on the host ${on_host:-none}, in the toolbox ${in_toolbox:-none}"
fi
