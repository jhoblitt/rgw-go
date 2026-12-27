# shellcheck shell=bash
# shellcheck disable=SC2034,SC2154 # its variables are set and read by the scripts that source it
# Sourced by the hack/rooket scripts. Callers set `here` to this directory and
# `script` to their own name before sourcing it.

# The Rook release every cluster deploys, which supports both Ceph pins. Bump
# it by hand: rooket takes an exact tag, never a range.
readonly rook_version=v1.21.1
readonly rooket=${ROOKET:-rooket}

# The usage-log options go-ceph's CI sets (testing/containers/micro-osd.sh),
# which its rgw/admin suite's TestUsage needs, as option=value.
readonly usage_options=(rgw_enable_usage_log=true rgw_usage_log_tick_interval=1 rgw_usage_log_flush_threshold=1)
# What both gateways run with when they are compared, as option=value: no
# background worker beside the requests, no local read cache between the
# gateway and RADOS, the usage options, and a lifecycle day of 10 s, the day
# s3-tests' lifecycle tests wait on, which only a worker an LC mode runs uses
# (README.md, "Lifecycle runs").
readonly parity_options=(rgw_dynamic_resharding=false rgw_enable_gc_threads=false rgw_enable_lc_threads=false
	rgw_run_sync_thread=false rgw_d3n_l1_local_datacache_enabled=false "${usage_options[@]}" rgw_lc_debug_interval=10)

# entity_options prints, one a line, the parity options rgw-go-up.sh sets on
# the entity of the gateway $1, rgw-go or radosgw. rgw_enable_lc_threads is
# the LC mode's (README.md, "Lifecycle runs"): rgw-go's is $2, true or false,
# and radosgw's is left to the object store's rgwConfig, which make lc-mode
# changes and Rook writes at each reconcile, so that a mode holds.
entity_options() {
	local kv
	for kv in "${parity_options[@]}"; do
		case "$1/${kv}" in
		rgw-go/rgw_enable_lc_threads=*) echo "rgw_enable_lc_threads=$2" ;;
		radosgw/rgw_enable_lc_threads=*) ;;
		*) echo "${kv}" ;;
		esac
	done
}

die() {
	echo "${script}: $*" >&2
	exit 1
}

# use_release validates $1 and sets release, out and ROOKET_NAME for it. Every
# rooket call names the cluster through ROOKET_NAME: without it rooket falls
# back to a name derived from the working directory. RGW_GO_CLUSTER, when set,
# ends the cluster's name, so that several clusters of a release run at once,
# one to a checkout, as out/ holds one cluster of a release. The suffix shared
# names the cluster make cluster-shared keeps up for every checkout, whose
# client config has a directory of its own, so that a target meant for the
# checkout's own cluster never reads it.
use_release() {
	release=${1:-}
	[[ "${release}" == squid || "${release}" == tentacle ]] || die "usage: ${script} squid|tentacle"
	out=${here}/out/${release}
	[[ "${RGW_GO_CLUSTER:-}" != shared ]] || out=${here}/out/shared/${release}
	[[ "${RGW_GO_CLUSTER:-}" =~ ^[a-z0-9]{0,16}$ ]] ||
		die "RGW_GO_CLUSTER is up to 16 lower-case letters and digits, not '${RGW_GO_CLUSTER}'"
	export ROOKET_NAME=rgw-go-${release}${RGW_GO_CLUSTER:+-${RGW_GO_CLUSTER}}
}

# record_cluster names in out/ the cluster whose client config it holds.
record_cluster() {
	mkdir -p "${out}"
	echo "${ROOKET_NAME}" >"${out}/cluster"
}

# refuse_other_cluster fails when out/ holds the client config of a cluster
# of another name, as when RGW_GO_CLUSTER is not what the cluster was brought
# up with: the caller would act on one cluster and remove the other's config.
refuse_other_cluster() {
	local held
	[[ -f "${out}/cluster" ]] || return 0
	held=$(<"${out}/cluster")
	[[ "${held}" == "${ROOKET_NAME}" ]] ||
		die "${out} belongs to the cluster ${held}, not ${ROOKET_NAME}: set RGW_GO_CLUSTER to match, or remove ${out} if that cluster is gone"
}

# require_listed ends the script with status 3 when there is no cluster of the
# name in $1, which is what rooket list prints.
require_listed() {
	if ! awk -v name="${ROOKET_NAME}" '$1 == name { found = 1 } END { exit !found }' <<<"$1"; then
		echo "${script}: there is no cluster ${ROOKET_NAME}" >&2
		exit 3
	fi
}

# write_client_config writes out/ for the running cluster, whose Ceph image is
# $1: the host's client config, and the cluster's id, which make check-cluster
# holds the cluster at the config's address to.
write_client_config() {
	rm -rf "${out}"
	record_cluster
	echo "$1" >"${out}/image"
	ceph_cmd fsid >"${out}/fsid"
	"${rooket}" ceph-config --out "${out}"
}

# harness_digest prints a digest of what up.sh builds the release's cluster
# from. up.sh stores it in the cluster, as harness_key, where it tells make
# check-cluster a cluster built from other values.
readonly harness_key=rgw-go/harness
# disk_key is where up.sh stores the directory of the OSD's disk, whose free
# space make check-cluster watches.
readonly disk_key=rgw-go/disk
harness_digest() {
	{ echo "${rook_version}" && cat "${here}/${release}/config.yaml" "${here}/${release}"/values/*.yaml; } | sha256sum | cut -c1-16
}

# osd_image prints the file behind the cluster's OSD disk, as the kernel that
# exports it knows it, or nothing when it exports none.
osd_image() {
	local paths=(/sys/kernel/config/target/core/fileio_*/"${ROOKET_NAME}"-worker0-disk0/udev_path)
	[[ ! -r "${paths[0]}" ]] || cat "${paths[0]}"
}

# memory_dir is where RGW_GO_OSD_DISK=memory puts the cluster's OSD disk.
memory_dir() { echo "/dev/shm/${ROOKET_NAME}"; }

# own_dir and own_image stop the script unless what is at $1 is the user's.
# Anybody on the host can take a name in /dev/shm first, and root's targetcli
# opens the image by its path, so neither may be a link. The sticky bit there
# keeps others from replacing what passed.

# own_dir wants a directory that is the user's and closed to everybody else.
own_dir() {
	local is
	is=$(LC_ALL=C stat -c '%u %a %F' -- "$1") || die "cannot use $1 for the OSD's disk"
	[[ "${is}" == "$(id -u) 700 directory" ]] ||
		die "$1 is not a directory of yours that is closed to everybody else, but (owner, mode, type) ${is}: see whose it is before you remove it"
}

# own_image wants a plain file that is the user's, or root's, as targetcli may
# leave it.
own_image() {
	local is
	is=$(LC_ALL=C stat -c '%u %F' -- "$1") || die "cannot use $1 as the OSD's disk"
	[[ "${is}" =~ ^("$(id -u)"|0)" regular "(empty )?file$ ]] ||
		die "$1 is not a plain file of yours, but (owner, type) ${is}: see whose it is before you remove it"
}

# there tells whether anything is at $1, a link that leads nowhere included.
there() { [[ -e "$1" || -L "$1" ]]; }

# setup_disk makes the cluster's OSD disk where RGW_GO_OSD_DISK says: memory,
# or a directory. Unset, rooket makes it, in its own state directory. rooket
# up has no option for it, and keeps a disk that is there already. The image's
# size, RGW_GO_OSD_DISK_GB, is all it can ever take; Rook takes no disk under
# 5 GB.
setup_disk() {
	local dir=${RGW_GO_OSD_DISK:-} gb=${RGW_GO_OSD_DISK_GB:-6} avail
	[[ -n "${dir}" && -z "$(osd_image)" ]] || return 0
	[[ "${gb}" =~ ^[0-9]+$ ]] || die "RGW_GO_OSD_DISK_GB is a number of GiB, not '${gb}'"
	case "${dir}" in
	memory) dir=$(memory_dir) ;;
	/*) dir=${dir%/}/${ROOKET_NAME} ;;
	*) die "RGW_GO_OSD_DISK is memory or an absolute directory, not '${dir}'" ;;
	esac
	mkdir -m 0700 -- "${dir}" 2>/dev/null || own_dir "${dir}"
	! there "${dir}/worker0-disk0.img" || own_image "${dir}/worker0-disk0.img"
	avail=$(df --output=avail -B1G "${dir}" | tail -n 1)
	((avail >= gb)) || die "${dir} has ${avail} GiB free, and the OSD's disk may grow to ${gb}: free some, or name another directory in RGW_GO_OSD_DISK"
	"${rooket}" block setup --name "${ROOKET_NAME}" --workers 1 --disk-count 1 --disk-size "${gb}" --data-dir "${dir}"
}

# remove_disk removes the image $1 that rooket down left, one setup_disk made,
# or the one a dead start left in memory. The kernel must have let go of it:
# while it exports a file that is gone, no cluster on the host gets a disk.
remove_disk() {
	local image=${1:-$(memory_dir)/worker0-disk0.img}
	there "${image}" || return 0
	own_dir "$(dirname "${image}")"
	own_image "${image}"
	[[ -z "$(osd_image)" ]] || die "the kernel still exports ${image}; it stays"
	rm -f -- "${image}"
	rmdir --ignore-fail-on-non-empty -- "$(dirname "${image}")"
}

# cluster_image prints the Ceph image the running cluster's CephCluster names.
cluster_image() {
	k -n rook-ceph get cephcluster -o jsonpath='{.items[0].spec.cephVersion.image}'
}

# pinned_field prints the field $1 of cephImage in the release's chart values,
# the one place a release's Ceph image is set.
pinned_field() {
	local values=${here}/${release}/values/rook-ceph-cluster.yaml value
	value=$(awk -v field="$1:" '/^cephImage:/ { in_image = 1; next } /^[^ #]/ { in_image = 0 } in_image && $1 == field { print $2 }' \
		"${values}")
	[[ -n "${value}" ]] || die "no cephImage.$1 in ${values}"
	echo "${value}"
}

# pinned_tag prints the Ceph image tag the release's chart values pin.
pinned_tag() {
	pinned_field tag
}

# pinned_image prints the Ceph image the release's chart values pin, the one
# the cluster runs and the one an image deriving from it must be built from.
pinned_image() {
	local repository tag
	# Callers run this in a command substitution, where errexit is off, so a
	# failed read must end it explicitly.
	repository=$(pinned_field repository) || exit
	tag=$(pinned_tag) || exit
	echo "${repository}:${tag}"
}

# pinned_version prints the Ceph version the pinned tag names, as the daemons
# report it: v19.2.6 is 19.2.6. A tag that is not a plain version is refused,
# so a dated build tag cannot pass for its release.
pinned_version() {
	local tag
	tag=$(pinned_tag)
	[[ "${tag}" =~ ^v([0-9]+\.[0-9]+\.[0-9]+)$ ]] || die "cephImage.tag ${tag} is not a vX.Y.Z version"
	echo "${BASH_REMATCH[1]}"
}

# rgw-go's log holds its JSON log's records and main's closing error, each
# written whole with its newline, and under GODEBUG=gctrace=1 the Go
# runtime's GC lines, written a piece at a time and unordered with the rest:
# a record, or main's error, can land after a GC line's first pieces, on its
# line. No GC line holds a "{", so what stands before a line's first one is GC
# output.

# serving_records prints, one per line, the records of what rgw-go serves in
# its log $1, each read from its line's first "{".
serving_records() {
	jq -R -c 'sub("^[^{]*"; "") | fromjson? | select(.msg == "serving")' "$1"
}

# exit_error prints the error main ended the run with, as the log $1 holds
# it: "rgw-go: " and the rest of its line, after nothing but GC output. GC
# lines, whole or torn, may follow it. It prints nothing for a run that ended
# without one.
exit_error() {
	jq -R -r 'capture("^[^{]*?(?<error>rgw-go: .*)$").error' "$1" | tail -n 1
}

k() {
	"${rooket}" kubectl "$@"
}

# toolbox runs a command in the Rook toolbox, which runs the cluster's Ceph
# image with the admin keyring.
toolbox() {
	k -n rook-ceph exec deploy/rook-ceph-tools -- "$@"
}

# lc_workers prints the command-line files of the lifecycle workers the
# integration specs started for the cluster named $1, and of their keepers, on
# the machine where the rest of "$@" runs a shell: by their cephx entity,
# client.rgw.lc-worker.<cluster>.<gateway>. The brackets keep the scan's own
# command line, which holds the pattern, from matching it. grep exits 1 for no
# match, and 2 when a process exits under it.
lc_workers() {
	local cluster=$1
	shift
	# shellcheck disable=SC2016 # the scanning shell expands them
	"$@" -c 'grep -laEs -e "$0" /proc/[0-9]*/cmdline || [ "$?" -le 2 ]' \
		"--name=[c]lient[.]rgw[.]lc-worker[.]${cluster}[.]"
}

# ceph_cmd bounds both the connect and each mon operation, so a wedged mon
# fails the command rather than hanging it.
ceph_cmd() {
	toolbox ceph --connect-timeout=20 --rados-mon-op-timeout=20 "$@"
}

# radosgw_entries prints the array of the radosgw entries of the service map on
# its standard input. They are the rgw entries whose metadata carries pod_name,
# as hack/internal/harness's RadosgwEntries keeps them: Rook sets POD_NAME on
# every daemon it runs and librados reports it, while every rgw-go the harness
# starts runs on the host, so no rgw-go's entry is one, whatever its id.
radosgw_entries() {
	jq -c '[.services.rgw.daemons // {} | to_entries[] | select(.key != "summary") | .value
		| select(.metadata | has("pod_name"))]'
}

# wait_rgw polls Ceph's service map until the jq filter $3, given the
# arguments after it, holds for the array of its radosgw entries, and prints
# that array. A radosgw registers under a new gid, its librados instance id,
# each time it starts or reloads its realm. The manager drops the old gid as
# soon as that instance closes its session, but one that ends without closing
# it stays until it has sent no beacon for mgr_service_beacon_grace (60 s), so
# after a restart or a reload the map can list both for about a minute. After
# 180 s it stops, reporting that $1 and, with the entries it last read, the
# caller's diagnosis $2; it never restarts a radosgw itself.
wait_rgw() {
	local what=$1 diagnosis=$2 filter=$3 deadline=$((SECONDS + 180)) daemons
	shift 3
	until daemons=$(ceph_cmd service dump -f json | radosgw_entries) &&
		jq -e "$@" "${filter}" <<<"${daemons}" >/dev/null; do
		if ((SECONDS >= deadline)); then
			[[ -n "${daemons}" ]] || die "${what} in 180s: ceph service dump failed, so the service map could not be read"
			die "${what} in 180s (radosgw entries: ${daemons}); ${diagnosis}"
		fi
		sleep 5
	done
	echo "${daemons}"
}

# rgw_daemon prints the service map entry of the cluster's one radosgw: the
# realm, zonegroup and zone it serves are in its metadata.
rgw_daemon() {
	wait_rgw "the service map did not settle to one radosgw" \
		"the manager drops a stopped radosgw within about a minute, so none is running or more than one is" \
		'length == 1' | jq -c '.[0]'
}

# use_site sets rgw to the service map entry of the cluster's one radosgw, and
# realm, zonegroup and zone to the site it serves, which admin names.
use_site() {
	rgw=$(rgw_daemon)
	realm=$(jq -r '.metadata.realm_name // empty' <<<"${rgw}")
	zonegroup=$(jq -r '.metadata.zonegroup_name // empty' <<<"${rgw}")
	zone=$(jq -r '.metadata.zone_name // empty' <<<"${rgw}")
	[[ -n "${realm}" && -n "${zonegroup}" && -n "${zone}" ]] ||
		die "the radosgw reports no realm, zonegroup or zone: ${rgw}"
}

# use_manifest_site sets realm, zonegroup and zone to the site manifest.json
# records, which admin names. Unlike use_site it reads no service map, so it
# answers at once while a restarted radosgw's old entry lingers there.
use_manifest_site() {
	local manifest=${out}/manifest.json
	[[ -f "${manifest}" ]] || die "no ${manifest}; run make populate RELEASE=${release} first"
	realm=$(jq -r '.realm // empty' "${manifest}")
	zonegroup=$(jq -r '.zonegroup // empty' "${manifest}")
	zone=$(jq -r '.zone // empty' "${manifest}")
	[[ -n "${realm}" && -n "${zonegroup}" && -n "${zone}" ]] ||
		die "${manifest} names no realm, zonegroup or zone"
}

# Without the site options radosgw-admin works in a zone named default, which
# it creates on first use and the radosgw never serves.
# admin lifts the core limit before exec'ing the tool. A container's soft
# core limit is 0, so without this a SIGSEGV in a Ceph client leaves nothing
# behind; the kernel-wide core pattern and the directory it names are set by
# the integration workflow and hack/rooket/core.sh. The limit is lifted in a
# subshell that exec's the tool, so the tool keeps the exit status and signal
# the caller reads.
admin() {
	toolbox sh -c 'ulimit -c unlimited 2>/dev/null; exec radosgw-admin "$@"' radosgw-admin \
		"$@" --rgw-realm="${realm}" --rgw-zonegroup="${zonegroup}" --rgw-zone="${zone}"
}

# rgw_entity prints the config entity of the radosgw whose service map entry
# is $1. Rook runs the radosgw as client.rgw. and its deployment's name past
# rook-ceph-rgw, dashes mapped to dots (generateCephXUser in rook
# pkg/operator/ceph/object/config.go), and the service map's id is that name
# past client.rgw. config show answers only for a section a running daemon
# reads, with the frontends that daemon reports, so a wrong name stops here
# rather than setting options nothing reads.
rgw_entity() {
	local rgw=$1 id entity frontends want
	id=$(jq -r '.metadata.id // empty' <<<"${rgw}")
	[[ -n "${id}" ]] || die "the radosgw reports no id: ${rgw}"
	entity=client.rgw.${id}
	frontends=$(ceph_cmd config show "${entity}" rgw_frontends) ||
		die "no running daemon reads the config section ${entity}"
	want=$(jq -r '.metadata["frontend_config#0"] // empty' <<<"${rgw}")
	[[ -n "${frontends}" && "${frontends}" == "${want}" ]] ||
		die "${entity} reports the frontends '${frontends}', the radosgw '${want}'"
	echo "${entity}"
}

# rgw_endpoint prints the URL the host reaches the radosgw rgw_daemon printed
# at: it is host-networked, so its pod's IP is its node's.
rgw_endpoint() {
	local ip port
	ip=$(k -n rook-ceph get pods -l app=rook-ceph-rgw -o jsonpath='{.items[*].status.podIP}')
	[[ "${ip}" =~ ^[0-9.]+$ ]] || die "want one radosgw pod IP, have '${ip}'"
	port=$(jq -r '.metadata["frontend_config#0"] | capture("port=(?<p>[0-9]+)").p' <<<"$1")
	[[ "${port}" =~ ^[0-9]+$ ]] || die "no port in the radosgw's frontend config: $1"
	echo "http://${ip}:${port}"
}
