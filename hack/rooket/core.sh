#!/usr/bin/env bash
# Turns a core left by a crashing Ceph client into a symbolised backtrace for
# CI to upload.
#
# The core itself NEVER leaves the cluster. A client core holds the admin
# keyring in memory and this repository is public, so its artifacts are
# world-readable: a core could not be uploaded even privately, and unlike the
# admin reports it cannot be scrubbed, because the key material is in binary
# process memory rather than in fields a filter can cut. So this script emits
# text only -- backtraces, build ids, the core's size -- and holds to the same
# contract as diag.sh: nothing collected holds the admin keyring or an S3
# secret key. That contract is ENFORCED, not asserted: gdb is told to print
# no frame arguments, and the finished report is then grepped for key material
# and withheld if any survived.
#
# Cores land in /tmp of the crashing process's mount namespace, which for a
# Ceph client is the toolbox container. /tmp is chosen because it already
# exists and is world-writable in the Ceph image, where the toolbox does not
# run as root: an earlier version used /var/crash and failed with "Permission
# denied", and a core pattern naming a directory the process cannot write is
# one the kernel silently drops. The pattern itself is kernel-wide and so the
# runner's to set, not this script's; the integration workflow sets it, and
# this script reports what it reads rather than changing it.
#
# Every step is best effort and bounded: a wedged cluster costs a minute, a
# missing gdb or debuginfo downgrades the report rather than failing it, and
# nothing here fails the run. A diagnostic that breaks the build it was added
# to explain is worse than no diagnostic.
#
# Usage: core.sh squid|tentacle DIR
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly here
readonly script=core.sh
# shellcheck source=hack/rooket/lib.sh
source "${here}/lib.sh"
use_release "${1:-}"
dir=${2:-}
[[ -n "${dir}" ]] || die "usage: ${script} squid|tentacle DIR"
mkdir -p "${dir}"

readonly core_dir=/tmp
out=${dir}/cores.txt

kb() {
	timeout --kill-after=10 60 "${rooket}" kubectl "$@"
}
tb() {
	kb -n rook-ceph exec deploy/rook-ceph-tools -- "$@"
}

{
	echo "== core pattern as the runner's kernel has it"
	cat /proc/sys/kernel/core_pattern 2>/dev/null || echo "(unreadable)"
	echo
	echo "== cores in ${core_dir} of the ${release} toolbox"
} >"${out}"

cores=$(tb sh -c "ls -1 ${core_dir}/core.* 2>/dev/null" | tr -d '\r')
if [[ -z "${cores}" ]]; then
	echo "(none: no Ceph client crashed, or the kernel dropped the core)" >>"${out}"
	echo "${script}: no core in the ${release} toolbox"
	exit 0
fi

tb sh -c "ls -l ${core_dir}/core.*" >>"${out}" 2>&1

{
	echo
	echo "== build ids of the loaded Ceph libraries"
	# shellcheck disable=SC2016 # $f is the toolbox shell's, not ours
	tb sh -c 'for f in /usr/lib64/librados.so.2 /usr/lib64/libceph-common.so.2; do
		printf "%s " "$f"; readelf -n "$f" 2>/dev/null | sed -n "s/.*Build ID: //p" | tr -d "\n"; echo
	done' 2>&1
	echo
	echo "== radosgw-admin version"
	tb radosgw-admin --version 2>&1
} >>"${out}"

# gdb and the matching debuginfo are not in the Ceph image. Installing them is
# what names the frames a bare crash handler leaves as offsets, and it is the
# one thing worth the network in a failed run. If either is unavailable the
# report keeps the offsets, which are still tied to a build id, so a
# recurrence is never wasted.
if ! tb sh -c 'command -v gdb >/dev/null 2>&1'; then
	echo "${script}: installing gdb in the ${release} toolbox"
	tb sh -c 'dnf install -y --setopt=install_weak_deps=False gdb >/dev/null 2>&1' ||
		echo "(gdb could not be installed; frames stay as offsets)" >>"${out}"
fi

for c in ${cores}; do
	{
		echo
		echo "== backtrace for ${c}"
		# No core is copied out and no keyring is printed: only gdb's own
		# frame list leaves the pod.
		# Frame names and offsets only. gdb prints frame arguments by
		# default, and an argument of a Ceph client's auth path can be key
		# material -- a std::string holding a key, or a buffer gdb renders.
		# That is what makes this text safe to publish, rather than merely
		# smaller than a core.
		tb sh -c "gdb --batch --nx -q \
			-ex 'set pagination off' \
			-ex 'set print frame-arguments none' \
			-ex 'set print address off' \
			-ex 'set print entry-values no' \
			-ex 'thread apply all bt' \
			/usr/bin/radosgw-admin ${c} 2>&1" ||
			echo "(gdb failed on ${c}; the crash handler's offsets above are what there is)"
	} >>"${out}"
done

# The upload takes this whole directory, so the file guards itself rather than
# trusting the flags above. diag.sh's contract -- nothing collected holds the
# admin keyring or an S3 secret key -- is enforced here, on the same
# scrub-then-gate pattern integration-cluster.yml uses for the admin reports:
# if anything that looks like key material survived, the report is replaced by
# the reason it was withheld, which is still a useful signal.
if grep -qiE 'AQ[A-Za-z0-9+/=]{20,}|key *= *AQ|secret[_-]?key|cephx|keyring' "${out}"; then
	{
		echo "${script}: WITHHELD"
		echo
		echo "A keyring, cephx or secret-key pattern survived gdb's frame-only"
		echo "settings, so this report was not published. A core is in"
		echo "${core_dir} of the ${release} toolbox until the cluster is torn"
		echo "down; read it there, in place."
	} >"${out}.withheld"
	mv -f "${out}.withheld" "${out}"
	echo "${script}: withheld ${out}: it matched a key-material pattern"
	exit 0
fi

echo "${script}: wrote ${out}"
