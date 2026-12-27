# What a cluster answered

Each file is what a command wrote to its standard output on 2026-12-27, on a
cluster of `hack/rooket` that runs Ceph v19.2.7 (`squid-`) or v20.2.4
(`tentacle-`) under Rook v1.21.1. None is written by hand: record one again to
change it. A command of the toolbox runs as `ROOKET_NAME=<cluster> rooket
kubectl -n rook-ceph exec deploy/rook-ceph-tools -- <command>`.

| File | Command |
|---|---|
| `*-config-log.json` | `ceph config log 1000 -f json`, in the toolbox |
| `*-objectstore.json` | `rooket kubectl -n rook-ceph get cephobjectstore ceph-objectstore -o json` |
