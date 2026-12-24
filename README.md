# rgw-go

[![ci](https://github.com/jhoblitt/rgw-go/actions/workflows/ci.yml/badge.svg)](https://github.com/jhoblitt/rgw-go/actions/workflows/ci.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/jhoblitt/rgw-go/badge)](https://scorecard.dev/viewer/?uri=github.com/jhoblitt/rgw-go)

rgw-go is an experimental reimplementation of Ceph's RADOS Gateway in Go,
built on [ceph/go-ceph](https://github.com/ceph/go-ceph). Its goal is to be a
drop-in replacement for C++ RGW in a Rook cluster running Squid or Tentacle:
bit-compatible with RGW's RADOS layout, able to coexist with radosgw on the
same zone, administered by the unmodified radosgw-admin, and benchmarked
against C++ RGW and [rgw-rs](https://github.com/jhoblitt/rgw-rs). The design
is in [docs/superpowers/specs/2026-09-25-rgw-go-design.md](docs/superpowers/specs/2026-09-25-rgw-go-design.md);
what is out of scope, and why, is in [docs/exclusions.md](docs/exclusions.md).

## Install

There is no release yet. rgw-go runs as `/usr/bin/radosgw` in a container
image derived from a Ceph release's image (`hack/image/build.sh`), which is
how its gates and Rook's object-store suite run it.

## Usage

rgw-go is not ready for production use. Try it on a disposable cluster, not on one whose data matters.

### On a disposable cluster

This needs the tools listed in [hack/rooket/README.md](hack/rooket/README.md), "Prerequisites".
It starts a one-worker Rook cluster on kind, writes some test data and a test user through its radosgw,
and runs rgw-go on the host beside that radosgw, on the same zone:

```sh
make cluster-up RELEASE=squid     # or tentacle
make populate RELEASE=squid
make rgw-go-up RELEASE=squid      # S3 at http://127.0.0.1:7481, metrics at http://127.0.0.1:9481/metrics
make rgw-go-down RELEASE=squid
make cluster-down RELEASE=squid
```

### As a Rook cluster's gateway

```sh
make image RELEASE=squid          # prints the image's name
```

The image is the release's own Ceph image with rgw-go as `/usr/bin/radosgw`; Ceph's radosgw stays in it
as `/usr/bin/radosgw.ceph`. Load it into the cluster's nodes or push it to a registry they can reach, and
name it in the CephCluster's `spec.cephVersion.image`. Every Ceph daemon then runs from that image, and
Rook starts rgw-go for each CephObjectStore as it would start radosgw.

### From the command line

rgw-go takes radosgw's own command line after `--`:

```sh
rgw-go serve --metrics-addr=127.0.0.1:9481 -- <radosgw options>
```

Started under the name `radosgw`, it takes that command line whole, and its own settings come from the
environment: each flag of `rgw-go serve --help` has a variable, such as `RGW_GO_METRICS_ADDR` and
`RGW_GO_LOG_LEVEL`. Buckets, objects and users stay in radosgw's formats, so `radosgw-admin` works
unchanged. [docs/memory.md](docs/memory.md) covers how rgw-go sizes its memory and the settings that tune it.

### What works

| Area | Served today | Not yet |
|---|---|---|
| Objects | upload, download, copy, delete, multipart uploads, tags, checksums, compression, storage classes | uploads from a browser form (POST), encryption with the client's own keys (SSE-C) |
| Buckets | listing, ACLs, policies, quotas, public access block, CORS, static websites, lifecycle | the ownership controls API, event notifications, access logging, request payment settings |
| Versions | versioning, MFA delete, object lock, retention, legal hold | |
| Access | signatures v4 and v2, presigned URLs, anonymous access, accounts and subusers | IAM and STS requests, rate limits (stored, not enforced) |
| Admin API | users, keys, caps, quotas, buckets, usage, metadata | roles, groups, user policies and topics |

What is missing is planned, in the order the
[design](docs/superpowers/specs/2026-09-25-rgw-go-design.md) gives under "Phases and gates".
[docs/exclusions.md](docs/exclusions.md) lists what will not be built, such as multisite, Swift and
server-side encryption with managed keys, and [docs/differences.md](docs/differences.md) where rgw-go
answers differently from radosgw. Rook's own object-store tests, less those for notifications, run every
night against the image ([hack/rook/README.md](hack/rook/README.md)).

## Development

Commit messages follow [Conventional Commits](https://www.conventionalcommits.org/);
commitlint enforces this on every pull request. Every GitHub Action is pinned
to a commit SHA: run `pinact run` after editing a workflow and `actionlint`
before committing it. Where a `Makefile` is present, `make check` is the local gate,
`make tools` installs the pinned linter, and that pin lives in the `Makefile`.

`make check` runs no spec that needs a Ceph cluster, and its last line says how many
that is. `make check-cluster RELEASE=squid|tentacle` runs those that can share one
([hack/rooket/README.md](hack/rooket/README.md), "Specs that share a cluster"); the
`integration` workflow runs them all on both releases, and its last job fails unless
the reports show that each ran and passed.

The integration suite and the phase 0 gate run against disposable one-worker Rook
clusters, one each for Squid and Tentacle, which [rooket](https://github.com/jhoblitt/rooket)
stands up on kind. The `integration` workflow runs them on every pull request and on
demand with `gh workflow run integration.yml`; locally, the same steps are in
[hack/rooket/README.md](hack/rooket/README.md). Unless the pull request changes only
files no step reads, markdown, `docs/`, `LICENSE`, `test/s3tests/`, the other
workflows and their files under `.github/`, `.commitlintrc.yml`, `.golangci.yml` and
`.goreleaser.yaml`, it brings up both releases' clusters, and after the gate it
checks radosgw's go-ceph rgw/admin outcomes against `test/admin/baseline/`, then
runs `make admin-parity` and `make admin-gate` against rgw-go; otherwise it passes
without a cluster. No cluster starts until lint, the static checks, govulncheck and
the build against Squid (`static.yml`) have passed. It does not run the seam
microbenchmark. Its `integration` job is the check to require.

The `s3tests` workflow runs on every pull request. When the pull request changes the
S3 path, anything under `internal/`, `cmd/`, `hack/s3tests/`, `hack/rooket/`,
`hack/parity/` or `test/s3tests/`, `go.mod`, `go.sum`, or the workflow and its
cluster action, it brings up a Squid cluster, runs the pull-request s3-tests set against
rgw-go and compares the outcomes with radosgw's recorded baseline,
`make s3tests-parity` as it runs locally; otherwise it passes without a cluster. Its
`s3-tests` job is the check to require. `gh workflow run s3tests.yml -f release=tentacle`
runs Tentacle's comparison on demand.

radosgw's baselines, `test/s3tests/baseline/` and `test/admin/baseline/`, are
append-only ledgers: each outcome carries the s3-tests commit or go-ceph tag and the
Ceph version it was recorded at, and an entry that changes an outcome carries the
reason for it. `make check` validates them, and the `ledgers` workflow, which
runs on every pull request as the default branch holds it and runs nothing from
the pull request, fails a pull request that edits or removes what a ledger holds, leaves an appended
change without its reason, or appends an s3-tests pin it cannot prove; its summary
lists every appended entry that changes an outcome, with its reason, for review.
A Ceph pin bump, or an s3-tests pin bump that does more than add tests, records both
releases again in the same pull request, as new entries; a pin bump that only adds
tests records just those. [hack/rooket/README.md](hack/rooket/README.md), "Parity
baselines", has the procedures.

`gh workflow run s3tests.yml --ref <branch> -f record-baseline=true` and the same
with `-f release=tentacle` record radosgw on the runner as a draft appended to a
copy of the committed ledger, compare rgw-go with it, list each changed outcome in
the job summary, and upload the copy as the artifact `s3tests-baseline-<release>`.
A draft's changed outcomes carry the reason `unreviewed: recorded by <run>`, which
`make check` and the `ledgers` job refuse: replace each with the change's own reason
before committing the copy as `test/s3tests/baseline/<release>.json`. Locally,
`make s3tests-record RELEASE=<release> REASONS=<file>` appends to the same file.

The `rook` workflow runs Rook's own object-store suite, reduced to the phase 1
subset, on kind against the derived image with rgw-go as radosgw, for both releases
with and without TLS. It runs nightly and on demand with `gh workflow run rook.yml`,
and does not gate pull requests; the subset, the Rook pin and how to move it are in
[hack/rook/README.md](hack/rook/README.md).

A `v*` tag runs the `release` workflow. goreleaser builds rgw-go with cgo once per Ceph
release, in a builder made from that release's Ceph image (`hack/image/cgo-build.sh`).
For each release it publishes a `linux/amd64` archive and the derived Ceph image
`ghcr.io/jhoblitt/rgw-go`, tagged `<version>-ceph-<Ceph tag>` and `<version>-<release>`.
The floating `<release>` tag follows final releases only, and a tag such as
`v0.1.0-rc.1` publishes a GitHub prerelease. Each release carries checksums, the
archives' SBOMs and keyless cosign signatures over the checksums and the images.

`.goreleaser.yaml` repeats each release's Ceph image and the build tags, and
`make release-pins-check`, part of `make check` and of CI, fails until they match the
chart values in `hack/rooket/<release>/values/` and `GO_TAGS` in the `Makefile`.
`goreleaser release --snapshot --clean --skip=publish,sign,sbom` builds everything
locally without publishing; its image tags end in `-amd64`, such as
`ghcr.io/jhoblitt/rgw-go:squid-amd64`. The workflow sets `RGW_GO_ENGINE=docker`, so
the binaries build with the engine goreleaser builds the images with.

## License

[LGPL-2.1-or-later](LICENSE)
