#!/usr/bin/env bash
# Prints, as JSON, what this checkout pins for a release's cluster: its rooket
# name, the directory of its client config, the Ceph version, and the digest
# of the values it is built from.
#
# Usage: pins.sh squid|tentacle
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly here
readonly script=pins.sh
# shellcheck source=hack/rooket/lib.sh
source "${here}/lib.sh"
use_release "${1:-}"

version=$(pinned_version)
digest=$(harness_digest)
printf '{"cluster":"%s","out":"%s","ceph_version":"%s","harness":"%s"}\n' "${ROOKET_NAME}" "${out}" "${version}" "${digest}"
