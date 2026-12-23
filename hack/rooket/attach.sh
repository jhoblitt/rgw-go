#!/usr/bin/env bash
# Writes the host's client config for a release's running cluster to out/, as
# up.sh does for one it starts, so that another checkout can use the cluster.
# It fails when there is no such cluster.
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

image=$(cluster_image) || die "no cluster ${ROOKET_NAME} answers"
write_client_config "${image}"
