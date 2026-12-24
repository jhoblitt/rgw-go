#!/usr/bin/env bash
# Makes those of the pools rgw-go-align-MIB that a release's running cluster
# lacks: erasure-coded 2+1 with a stripe unit of half of MIB, so that a write's
# offset must be a multiple of MIB. Their CRUSH rule takes one OSD three times,
# as the cluster has one. checkcluster runs it (hack/checkcluster).
#
# Usage: aligned-pools.sh squid|tentacle MIB...
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly here
readonly script=aligned-pools.sh
# shellcheck source=hack/rooket/lib.sh
source "${here}/lib.sh"
use_release "${1:-}"
refuse_other_cluster
shift
(($#)) || die "usage: ${script} squid|tentacle MIB..."

# setcrushmap takes the version of the map that was read, and refuses the edit
# when another came between.
# shellcheck disable=SC2016 # the toolbox's shell expands it
toolbox bash -euo pipefail -c '
	ceph() { command ceph --connect-timeout=20 --rados-mon-op-timeout=20 "$@"; }
	if ! ceph osd crush rule ls | grep -qx rgw-go-align; then
		dir=$(mktemp -d)
		version=$(ceph osd getcrushmap -o "${dir}/map" 2>&1 | tail -n 1)
		crushtool -d "${dir}/map" -o "${dir}/text"
		id=$(awk "/^\tid [0-9]+\$/ && \$2 >= next_id { next_id = \$2 + 1 } END { print next_id + 0 }" "${dir}/text")
		{
			echo "rule rgw-go-align {"
			echo "	id ${id}"
			echo "	type erasure"
			for _ in 1 2 3; do printf "\tstep take default\n\tstep choose indep 1 type osd\n\tstep emit\n"; done
			echo "}"
		} >>"${dir}/text"
		crushtool -c "${dir}/text" -o "${dir}/map"
		ceph osd setcrushmap "${version}" -i "${dir}/map"
		rm -r "${dir}"
	fi
	pools=$(ceph osd pool ls)
	for mib in "$@"; do
		pool=rgw-go-align-${mib}
		! grep -qx "${pool}" <<<"${pools}" || continue
		ceph osd erasure-code-profile set "${pool}" k=2 m=1 "stripe_unit=$((mib << 19))" crush-failure-domain=osd --force
		ceph osd pool create "${pool}" 1 1 erasure "${pool}" rgw-go-align --autoscale-mode=off
		ceph osd pool application enable "${pool}" rados
	done
' "${script}" "$@"
