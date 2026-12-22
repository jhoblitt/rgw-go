#!/usr/bin/env bash
# Fails when a lifecycle worker the integration specs started for one
# release's cluster still runs, on this host or in the cluster's toolbox, and
# names it. The specs' worker dies with them (internal/testutil/cephtest,
# StartKept); one that did not would act on the next suite's buckets. It is
# found by its cephx entity, client.rgw.lc-worker.<cluster>.<gateway>
# (test/integration/lc_worker_helpers_test.go), in its command line, or its
# keeper's.
#
# Usage: no-lc-worker.sh squid|tentacle
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly here
readonly script=no-lc-worker.sh
# shellcheck source=hack/rooket/lib.sh
source "${here}/lib.sh"
use_release "${1:-}"

# The brackets keep the scan's own command line, which holds the pattern,
# from matching it. grep exits 1 for no match, and 2 when a process exits
# under it.
# shellcheck disable=SC2016 # the scanning shell expands them
readonly scan='grep -laEs -e "$0" /proc/[0-9]*/cmdline || [ "$?" -le 2 ]'
readonly pattern="--name=[c]lient[.]rgw[.]lc-worker[.]${ROOKET_NAME}[.]"

on_host=$(sh -c "${scan}" "${pattern}")
in_toolbox=$(toolbox sh -c "${scan}" "${pattern}")
if [[ -n "${on_host}${in_toolbox}" ]]; then
	die "a lifecycle worker is left behind; kill it first: on the host ${on_host:-none}, in the toolbox ${in_toolbox:-none}"
fi
