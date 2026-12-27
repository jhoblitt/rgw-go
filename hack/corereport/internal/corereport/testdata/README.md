# Recorded output

- `squid-owners.txt` and `tentacle-owners.txt`: `rpm -qf --qf '%{NAME} %{EPOCHNUM} %{VERSION} %{RELEASE} %{ARCH}
  %{SOURCERPM}\n'` of files of `quay.io/ceph/ceph:v19.2.7` and `quay.io/ceph/ceph:v20.2.4`, in the Rook toolbox of a
  cluster of `hack/rooket`, 2026-12-26.
- `notes.txt` and `gdb.txt`: `readelf --notes --wide`, and gdb with the arguments `gdbArgs` gives it, of the core of a
  Python process that waited in `rados_aio_wait_for_complete` of v20.2.4's stripped `librados.so.2`, each of a run of its
  own. `gdb.txt`'s had made-up secrets in its arguments, `--secret-key MADEUPARG --seed=MADEUPSEED`, and in its
  environment, `AWS_SECRET_ACCESS_KEY=MADEUPENV`. They were made on a Fedora 44 host, 2026-12-26 and 2026-12-27, with the
  directory the library was in written as the image's, the script's directory cut, and the hex dumps of `readelf` and a
  library that only that host has left out.
- `dnf-offline.txt`, `dnf-404.txt` and `dnf-no-match.txt`: `dnf install -y -q` as root in the builder of v20.2.4, in a
  container without a network, 2026-12-27: of gdb; of `librados2-debuginfo` from a server on the container's own loopback,
  named `download.ceph.com` there, that answers 404; and of the same from an empty repository on it.

Record a file again to change it, never by hand.
