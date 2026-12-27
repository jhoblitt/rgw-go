# What a cluster answered

Each file is what a command in the toolbox of a `hack/rooket` cluster wrote to
its standard output on 2026-12-27, on Ceph v19.2.7 (`squid-`) and on v20.2.4
(`tentacle-`). None is written by hand: record one again to change it, with the
command the table gives, run as `ROOKET_NAME=<cluster> rooket kubectl -n
rook-ceph exec deploy/rook-ceph-tools -- <command>`.

| File | Command |
|---|---|
| `*-versions.json` | `ceph versions -f json` |
| `*-osd-dump.json` | `ceph osd dump -f json`, of which `jq -c '{osds}'` kept the OSDs: the pools were other runs' |
