#!/usr/bin/env bash
# Writes the host's client config for a release's running cluster to out/, as
# up.sh does for one it starts, so that another checkout can use the cluster,
# and what manifest.json says of a cluster with no data set: its release and
# the site its radosgw serves. make populate completes it.
# It fails with status 3 when there is no cluster of the name, which make
# cluster-shared may then start; no other failure says anything of the cluster.
#
# Usage: attach.sh squid|tentacle
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly here
readonly script=attach.sh
# shellcheck source=hack/rooket/lib.sh
source "${here}/lib.sh"
use_release "${1:-}"
refuse_other_cluster

clusters=$("${rooket}" list) || die "rooket cannot list the clusters"
if ! awk -v name="${ROOKET_NAME}" '$1 == name { found = 1 } END { exit !found }' <<<"${clusters}"; then
	echo "${script}: there is no cluster ${ROOKET_NAME}" >&2
	exit 3
fi
image=$(cluster_image) || die "the cluster ${ROOKET_NAME} does not answer"
use_site
write_client_config "${image}"
jq -n --arg release "${release}" --arg ceph_version "${image##*:v}" --arg rooket_name "${ROOKET_NAME}" \
	--arg realm "${realm}" --arg zonegroup "${zonegroup}" --arg zone "${zone}" \
	'{release: $release, ceph_version: $ceph_version, rooket_name: $rooket_name, realm: $realm, zonegroup: $zonegroup, zone: $zone}' \
	>"${out}/manifest.json"
