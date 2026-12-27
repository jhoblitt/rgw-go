# Recorded output

`squid-*` is from `quay.io/ceph/ceph:v19.2.7` and `tentacle-*` from `quay.io/ceph/ceph:v20.2.4`, each run on
2026-12-26 in the Rook toolbox of a cluster of `hack/rooket` and kept as it was printed. Record a file again to change
it, never by hand.

- `<release>-write.txt`: `rados -p rgw-go-test -N <namespace> bench 2 write -t 4 -b 4096 --no-cleanup --no-hints`
- `<release>-rand.txt`: `rados -p rgw-go-test -N <namespace> bench 2 rand -t 4 --no-verify`, of what the write left
- `<release>-version.txt`: `rados --version`

`plan-*.txt` are this command's own plans, not recorded output.
