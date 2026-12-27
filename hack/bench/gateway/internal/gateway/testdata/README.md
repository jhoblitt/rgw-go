# What a cluster answered

The `squid-*` and `tentacle-*` files are what a command wrote to its standard
output on 2026-12-27, on a cluster of `hack/rooket` that runs Ceph v19.2.7 or
v20.2.4. None is written by hand: record one again to change it.

| File | Command |
|---|---|
| `*-pod-ips.txt`, `*-pod-names.txt` | `rooket kubectl -n rook-ceph get pods -o jsonpath=...`, with the paths `useSite` reads (`site.go`), of every pod rather than the radosgw's |
| `*-lookup-there.txt`, `*-lookup-missing.txt` | `lookupScript` (`site.go`) in the toolbox, in a site a spec made, of a bucket it has and of one it does not |
| `*-lookup-failed.txt` | the same, with an option that `radosgw-admin` does not know |

The `plan-*` and `profiles*` files are the command's own output.
