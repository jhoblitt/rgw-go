#!/usr/bin/env bash
# Prints the containers there are of a release's cluster, running or not, one a
# line with its state, and nothing when there are none. ROOKET_ENGINE is the
# container engine, as it is rooket's; without it that is podman when
# installed, else docker.
#
# Usage: nodes.sh squid|tentacle
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly here
readonly script=nodes.sh
# shellcheck source=hack/rooket/lib.sh
source "${here}/lib.sh"
use_release "${1:-}"

engine=${ROOKET_ENGINE:-}
[[ -n "${engine}" ]] || engine=$(command -v podman || command -v docker) || die "no podman or docker on PATH"
"${engine}" ps --all --filter "label=io.x-k8s.kind.cluster=${ROOKET_NAME}" --format '{{.Names}} {{.Status}}'
