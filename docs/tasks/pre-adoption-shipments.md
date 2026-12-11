# Pre-adoption shipments: task to pull request

Input to pitmaster's migration, read once. **This table is the whole of the
history `sync` cannot derive**, because no pull request body in this
repository has ever carried a `Task:` trailer — so without it, `sync` recovers
0 of these 18 and every one of them reads as never shipped.

Each row carries the **merge commit and the branch** so a reviewer has
something independent to check. A row asserting only "task X shipped in pull
request N" is unreviewable, and **a wrong row cannot be undone**: the log is
append-only, so a correction is another event rather than an edit.

## How this was derived, so it can be checked

Every pull request merged into `main` between 2026-11-28 and 2026-12-01, with
its task ids read from the branch name. A token counts as an id only when a
real unit prefix consumes it **whole** — an earlier attempt matched `s3tests`
partially and invented a task called `S3T`, which is the kind of error this
table cannot afford.

**18 distinct tasks across 18 pull requests, in 21 rows.** The 18 is arrived
at independently here, by a different route from the design's own count, and
agrees with it. The row count exceeds the task count in both directions, as
the design predicted: `F27`/`F29`, `F34`/`F35` and `WP-37`/`WP-38` each share
one pull request, while `F30`, `F41` and `WP-31` each took two.

| task | pull request | merge commit | branch | merged |
|---|---|---|---|---|
| C13 | #697 | `6b866bfc11b` | `c13-cross-gateway-lock` | 2026-11-28 |
| F27 | #716 | `100ac3538ca` | `f27-f29-admin-rendering` | 2026-11-30 |
| F28 | #714 | `0c8c49070d1` | `f28-instance-shard-bound` | 2026-11-30 |
| F29 | #716 | `100ac3538ca` | `f27-f29-admin-rendering` | 2026-11-30 |
| F30 | #712 | `b3f688f1964` | `f30-frontend-deadlines` | 2026-11-30 |
| F30 | #718 | `4a052cc0223` | `f30-s3tests-pin` | 2026-11-30 |
| F34 | #709 | `9405f2a1d22` | `f34-f35-meta-decoders` | 2026-11-30 |
| F35 | #709 | `9405f2a1d22` | `f34-f35-meta-decoders` | 2026-11-30 |
| F41 | #726 | `1cc4fc6c222` | `f41-metrics-read-bound` | 2026-11-30 |
| F41 | #731 | `3b4563d2f95` | `f41-flake-margin` | 2026-12-01 |
| F43 | #723 | `e3837088185` | `f43-frontend-timeouts` | 2026-11-30 |
| S15 | #698 | `672c6746104` | `s15-complete-under-acl-deny` | 2026-11-28 |
| S16 | #705 | `4945ec449f2` | `s16-repeated-tag-key` | 2026-11-30 |
| V25 | #717 | `90b83f45ed7` | `v25-link-refuses-removal` | 2026-11-30 |
| V27 | #704 | `e243ffbc703` | `v27-null-delete-lock` | 2026-11-29 |
| V32 | #729 | `7fe714345ea` | `v32` | 2026-11-30 |
| WP-31 | #715 | `fa518591cff` | `wp31-copy-tagging-directive` | 2026-11-30 |
| WP-31 | #722 | `2cf0b8fd988` | `baseline-fold-wp31` | 2026-11-30 |
| WP-36 | #724 | `711edbb22ca` | `wp36` | 2026-11-30 |
| WP-37 | #713 | `7b65ffb1c8e` | `wp37-wp38-listparts-zlib` | 2026-11-30 |
| WP-38 | #713 | `7b65ffb1c8e` | `wp37-wp38-listparts-zlib` | 2026-11-30 |

## Pull requests in the window this table deliberately omits

Plan, process and registry work is not task work and gets no row. Six others
are genuinely ambiguous and are **left out pending review** rather than
guessed at — each is test or build work whose branch names no task, so
assigning one would be invention:

- `#690 NO ID IN BRANCH: make-test-timeout  (build(make): give the race-detector suites ci's 25)`
- `#691 NO ID IN BRANCH: spec-coverage-b  (test: pin differences entries no spec pinned (part)`
- `#694 NO ID IN BRANCH: fuzz-xml-policy  (test(fuzz): add fuzz targets for the XML, JSON and)`
- `#695 NO ID IN BRANCH: fuzz-auth-wire  (test(fuzz): add fuzz targets for authentication an)`
- `#696 id present but docs/chore: plan-v34-fuzz  (docs(plan): number the transition's link over a re)`
- `#699 NO ID IN BRANCH: fuzz-rados-formats  (test(fuzz): add fuzz targets for the stored RADOS )`
- `#700 id present but docs/chore: plan-v35-relist-generation  (docs(plan): number the relist's placement by olh g)`
- `#706 id present but docs/chore: plan-f36-f38  (docs(plan): number the rados-formats run's remaini)`
- `#708 id present but docs/chore: plan-f39-f40  (docs(plan): number what F27 and F29's reviews put )`
- `#710 id present but docs/chore: plan-f41  (docs(plan): number what this wave's reviews put ou)`
- `#719 id present but docs/chore: plan-f47-f48-v36-wp39-wp40  (docs(plan): number five findings deferred from the)`
- `#721 id present but docs/chore: plan-f49-f50  (docs(plan): number the metrics listener's two unbo)`
- `#727 NO ID IN BRANCH: olhsched-harness  (test(olhsched): commit the OLH schedule harness)`
- `#728 id present but docs/chore: plan-followups-v37-t9  (docs(plan): number the V32, V33, WP-36 and harness)`

If any of those six did complete a task, it needs a row, and adding it is
cheaper than removing a wrong one.
