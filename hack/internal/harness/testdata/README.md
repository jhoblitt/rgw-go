# What a cluster answered

Each file is what a command in the toolbox of a `hack/rooket` cluster wrote to
its standard output on 2026-12-26, on Ceph v19.2.7 (`squid-`) and on v20.2.4
(`tentacle-`). None is written by hand: record one again to change it, with the
command the table gives, run as `ROOKET_NAME=<cluster> rooket kubectl -n
rook-ceph exec deploy/rook-ceph-tools -- <command>`.

| File | Command |
|---|---|
| `*-df.json` | `ceph df -f json` |
| `*-service-dump.json` | `ceph service dump -f json`, while a `make check-cluster` run had rgw-gos open |

In the service maps the name and the processor of the recording host are
replaced by `host` and `CPU`, and of the 78 daemons Squid's map listed only the
radosgw and the first three rgw-gos are kept.
