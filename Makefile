# Managed by go-conventions (references/ci.md owns the target contract);
# converge rewrites it. `check` is the local gate; CI runs it and adds
# govulncheck (references/ci.md, "The gates").
GOLANGCI_LINT_VERSION ?= v2.14.0
# Module directories, relative to this file; a single-module repo uses ".".
MODULES ?= .
# go-ceph's async completions and op steps rgw-go uses sit behind ceph_preview.
# A comma-separated list, as go build -tags takes it.
GO_TAGS ?= ceph_preview
# The tags that build every spec: integration for those that need a cluster,
# and measure for the free list's measurement, are what make test leaves out.
SPEC_TAGS = $(GO_TAGS),integration,measure
# go1.27.4 refuses the -l: form in a #cgo directive unless it is allowed;
# internal/radosclient/goceph/tcmalloc.go names libtcmalloc.so.4 that way.
CGO_LDFLAGS_ALLOW ?= -l:libtcmalloc\.so\.4
export CGO_LDFLAGS_ALLOW
GOBIN ?= $(shell go env GOPATH)/bin

.DEFAULT_GOAL := help

.PHONY: help
help: ## Print this help message
	@awk 'BEGIN {FS = ":.*##"; printf "Usage:\n  make <target>\n\nTargets:\n"} \
	     /^[a-zA-Z0-9_-]+:.*?##/ { printf "  %-20s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

.PHONY: print-golangci-version
print-golangci-version: ## Print the pinned golangci-lint version (CI reads this)
	@echo $(GOLANGCI_LINT_VERSION)

.PHONY: print-go-tags
print-go-tags: ## Print the build tags every go command takes (CI reads this)
	@echo $(GO_TAGS)

.PHONY: print-spec-tags
print-spec-tags: ## Print the build tags that build every spec, those make test leaves out too (CI reads this)
	@echo $(SPEC_TAGS)

.PHONY: tools
tools: ## Install the pinned golangci-lint into GOBIN
	curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/HEAD/install.sh \
	  | sh -s -- -b "$(GOBIN)" $(GOLANGCI_LINT_VERSION)

.PHONY: build
build: ## Compile every package
	@for m in $(MODULES); do (cd "$$m" && go build "-tags=$(GO_TAGS)" ./...) || exit 1; done

.PHONY: generate
generate: ## Run go generate (counterfeiter fakes and the like)
	@for m in $(MODULES); do (cd "$$m" && go generate "-tags=$(GO_TAGS)" ./...) || exit 1; done

.PHONY: generate-check
generate-check: generate ## Fail when go generate changes a tracked file
	@git diff --quiet -- $(MODULES) || { git --no-pager diff --stat -- $(MODULES); echo "go generate output is stale"; exit 1; }

.PHONY: fmt
fmt: ## Apply gofmt, gofumpt, and goimports through golangci-lint
	@for m in $(MODULES); do (cd "$$m" && golangci-lint fmt ./...) || exit 1; done

# golangci-lint fmt --diff exits 1 when it has a diff, so its output is read
# before its exit code, as in fix-check.
.PHONY: fmt-check
fmt-check: ## Fail when formatting would change a file
	@for m in $(MODULES); do \
	  out=$$(cd "$$m" && golangci-lint fmt --diff ./...); rc=$$?; \
	  if [ -n "$$out" ]; then printf '%s\n' "$$out"; echo "formatting needed in $$m"; exit 1; fi; \
	  [ "$$rc" -eq 0 ] || exit "$$rc"; \
	done

.PHONY: vet
vet: ## go vet
	@for m in $(MODULES); do (cd "$$m" && go vet "-tags=$(SPEC_TAGS)" ./...) || exit 1; done

.PHONY: lint
lint: ## golangci-lint run
	@for m in $(MODULES); do (cd "$$m" && golangci-lint run ./...) || exit 1; done

.PHONY: fix
fix: ## Apply the go fix modernizers
	@for m in $(MODULES); do (cd "$$m" && go fix "-tags=$(SPEC_TAGS)" ./...) || exit 1; done

# go fix -diff exits 1 when it has a diff and when it cannot load a package, so
# only its output tells the two apart.
.PHONY: fix-check
fix-check: ## Fail when go fix would change a file
	@for m in $(MODULES); do \
	  out=$$(cd "$$m" && go fix "-tags=$(SPEC_TAGS)" -diff ./...); rc=$$?; \
	  if [ -n "$$out" ]; then printf '%s\n' "$$out"; echo "go fix needed in $$m"; exit 1; fi; \
	  [ "$$rc" -eq 0 ] || exit "$$rc"; \
	done

.PHONY: tidy
tidy: ## go mod tidy
	@for m in $(MODULES); do (cd "$$m" && go mod tidy) || exit 1; done

.PHONY: tidy-check
tidy-check: ## Fail when go mod tidy would change go.mod or go.sum
	@for m in $(MODULES); do (cd "$$m" && go mod tidy -diff) || { echo "go mod tidy needed in $$m"; exit 1; }; done

# internal/driver's suite, the longest, runs in parallel processes, which only
# the ginkgo command starts; go.mod pins its version. CI's test job runs the
# two halves on a runner each, and sets COVERPROFILE for a coverage profile.
DRIVER_PKG = github.com/jhoblitt/rgw-go/internal/driver
COVERPROFILE ?=

# Both halves run when the first fails too, as go test ./... runs every
# package, and each writes a coverage profile of its own.
.PHONY: test
test: ## Run every suite with the race detector (COVERPROFILE=x writes x.others and x.driver)
	@status=0; \
	$(MAKE) --no-print-directory test-others $(if $(COVERPROFILE),"COVERPROFILE=$(COVERPROFILE).others") || status=1; \
	$(MAKE) --no-print-directory test-driver $(if $(COVERPROFILE),"COVERPROFILE=$(COVERPROFILE).driver") || status=1; \
	exit $$status

.PHONY: test-others
test-others: ## Run every suite but internal/driver's with the race detector
	@for m in $(MODULES); do (cd "$$m" || exit 1; \
	  all=$$(go list "-tags=$(GO_TAGS)" ./...) || exit 1; \
	  others=$$(printf '%s\n' "$$all" | grep -vxF "$(DRIVER_PKG)"); \
	  [ -n "$$others" ] || { echo "no package to test in $$m" >&2; exit 1; }; \
	  go test "-tags=$(GO_TAGS)" -race -count=1 -timeout=25m \
	    $(if $(COVERPROFILE),-covermode=atomic "-coverprofile=$(COVERPROFILE)") $$others) || exit 1; done

# As go test does, the target prints one line for a suite that passes, and the
# suite's output only when it fails. The output goes to DRIVER_LOG as it comes,
# so a run killed from outside leaves it there. ginkgo starts the processes
# with no time limit and its own --timeout bounds the specs alone, so
# --test.timeout, a little longer, bounds a plain test or a fuzz seed. A suite
# that never says how many specs it ran has not passed, whatever its status.
DRIVER_PROCS ?= 4
DRIVER_LOG ?= test-driver.log

.PHONY: test-driver
test-driver: ## Run internal/driver's suite in DRIVER_PROCS processes with the race detector, its output in DRIVER_LOG
	@start=$$(date +%s); status=0; \
	go run github.com/onsi/ginkgo/v2/ginkgo run \
	  "--tags=$(GO_TAGS)" --race --procs=$(DRIVER_PROCS) --timeout=25m --fail-on-empty --no-color \
	  $(if $(COVERPROFILE),--covermode=atomic "--coverprofile=$(COVERPROFILE)") \
	  ./internal/driver -- --test.timeout=26m >"$(DRIVER_LOG)" 2>&1 || status=1; \
	took=$$(($$(date +%s) - start)); \
	ran=$$(grep -a '^Ran [0-9]* of [0-9]* Specs' "$(DRIVER_LOG)") || status=1; \
	if [ "$$status" -eq 0 ]; then \
	  printf 'ok  \t%s\t%ds\t%s\n' "$(DRIVER_PKG)" "$$took" "$$ran"; \
	else \
	  cat "$(DRIVER_LOG)"; \
	  [ -n "$$ran" ] || echo "the suite did not report the specs it ran"; \
	  printf 'FAIL\t%s\t%ds\n' "$(DRIVER_PKG)" "$$took"; exit 1; \
	fi

# vet type-checks the specs behind the integration tag but builds no tree of
# them, so an error Ginkgo finds only while building it, such as a decorator
# on a node that does not take it, would otherwise first fail on a cluster in
# CI. A dry run builds the trees and runs no node, BeforeSuite included, so it
# needs no cluster. hack/specreport's package doc owns the list it writes.
EXPECTED_SPECS ?= hack/specreport/out/expected.json

.PHONY: integration-dry-run
integration-dry-run: ## Build the tree of every suite that needs a cluster, run none, and list what make check-cluster must run
	go run ./hack/specreport expect --expected $(EXPECTED_SPECS) --tags "$(SPEC_TAGS)"

.PHONY: goldens
goldens: ## Regenerate ceph-dencoder goldens from the object corpus (needs podman)
	hack/goldens/gen.sh

.PHONY: release-pins-check
release-pins-check: ## Fail when .goreleaser.yaml's Ceph images or build tags differ from their homes
	@hack/image/release-pins-check.sh

.PHONY: parity-options-check
parity-options-check: ## Fail when a release's chart values start radosgw under other options than hack/rooket/lib.sh's parity_options
	@hack/rooket/parity-options-check.sh

# The least the data pool could take on an idle cluster of either release, in
# bytes: Tentacle's in a seam sweep of 2026-10-02.
BENCH_PLAN_IDLE ?= 8220119040

# Every setting the gateway command sizes a profile from is unset, and the
# config file that could set them, so the check judges the defaults whatever
# the caller's shell exports.
.PHONY: bench-plan-check
bench-plan-check: ## Fail when a gateway comparison profile's default dataset is more than half of BENCH_PLAN_IDLE bytes
	@out=$$(env -u BENCH_SMOKE -u BENCH_SECONDS -u BENCH_CONC -u BENCH_PUT_OBJECTS -u BENCH_GET_OBJECTS \
	  -u BENCH_LARGE_THREADS -u BENCH_LARGE_OBJECTS -u BENCH_LIST_THREADS -u BENCH_LIST_OBJECTS -u BENCH_CONFIG \
	  BENCH_PLAN=1 BENCH_IDLE_AVAIL=$(BENCH_PLAN_IDLE) go run ./hack/bench/gateway tentacle radosgw 2>&1) || \
	  { printf '%s\n' "$$out"; exit 1; }

# The parity ledgers, radosgw's baselines; hack/parity's package doc owns
# their schema.
LEDGERS = $(wildcard test/s3tests/baseline/*.json test/admin/baseline/*.json)

.PHONY: ledger-check
ledger-check: ## Fail when a parity ledger breaks its schema or the reason rule
	go run ./hack/parity validate $(LEDGERS)

# hack/citecheck's package doc owns the citation form, what is checked and
# what --fix rewrites; CITECHECK_CEPH names a clone other than its default.
# FILES may hold newlines, as FILES="$(git ls-files '*.md')" does; make would
# run each line of a recipe that held one as a command of its own.
CITECHECK_FILES = $(strip $(FILES))

.PHONY: citecheck
citecheck: ## Check the Ceph source citations in markdown FILES at the revisions they name: make citecheck FILES="docs/superpowers/plans/x.md ..."
	@test -n "$(CITECHECK_FILES)" || { echo "set FILES to the markdown files whose citations to check" >&2; exit 1; }
	go run ./hack/citecheck $(CITECHECK_FILES)

.PHONY: citecheck-fix
citecheck-fix: ## Rewrite the code span citations in markdown FILES that hold into links, in place: make citecheck-fix FILES="docs/x.md ..."
	@test -n "$(CITECHECK_FILES)" || { echo "set FILES to the markdown files whose citations to rewrite" >&2; exit 1; }
	go run ./hack/citecheck --fix $(CITECHECK_FILES)

.PHONY: citecheck-links
citecheck-links: ## Check, without a ceph clone, that every citation in markdown FILES is a well-formed link: make citecheck-links FILES="docs/x.md ..."
	@test -n "$(CITECHECK_FILES)" || { echo "set FILES to the markdown files whose citations to check" >&2; exit 1; }
	go run ./hack/citecheck --form-only $(CITECHECK_FILES)

# The content check reads every link's lines in the clone and lists the links
# it cannot judge for a person to read, so it is opt-in: neither check nor CI
# runs it. Without FILES it reads every tracked markdown and Go file outside
# testdata.
CITECHECK_CONTENT_FILES = $(or $(CITECHECK_FILES),$(shell git ls-files '*.md' '*.go' | grep -v '/testdata/'))

.PHONY: citecheck-content
citecheck-content: ## Check that each Ceph link's lines hold what its text names, in FILES or every tracked markdown and Go file: make citecheck-content [FILES="docs/x.md ..."]
	go run ./hack/citecheck --content $(CITECHECK_CONTENT_FILES)

# The form check needs no ceph clone, so the gate and CI can run it.
MARKDOWN = $(shell git ls-files '*.md')

.PHONY: citation-form-check
citation-form-check: ## Fail when a tracked markdown file holds a path:lines@ref code span citation, or a ceph link that is malformed, at a branch or in a code span, or a registry's ceph main claim names no main commit
	@go run ./hack/citecheck --form-only $(MARKDOWN)

# Every tracked Go file outside testdata but hack/citecheck's, whose package
# doc and specs write the plain citation forms as examples. --form-only tells
# a plain citation of ceph's code by the list of ceph's files below.
CITATION_GO_FILES = $(shell git ls-files '*.go' | grep -v -e '/testdata/' -e '^hack/citecheck/')

.PHONY: citation-go-check
citation-go-check: ## Fail when a tracked Go file's comment holds a plain Ceph citation, or a ceph link that is malformed, at a branch or in a code block
	@go run ./hack/citecheck --form-only $(CITATION_GO_FILES)

# The list of ceph's citable files, which tells a plain citation of ceph, in
# markdown or in a Go comment, from one of rgw-go's without a clone, is made at
# the releases the docs cite: those citecheck's [S] and [T] markers name, every
# tag .goreleaser.yaml has pinned, and v19.2.7. A pin bump adds its tag here and
# runs make citecheck-files; a spec fails while .goreleaser.yaml pins a tag the
# list was not made at.
CITECHECK_FILES_REFS = v19.2.6 v19.2.7 v20.2.4
CITECHECK_FILES_LIST = hack/citecheck/internal/citecheck/cephfiles.txt

.PHONY: citecheck-files
citecheck-files: ## Write the list of ceph's citable files at CITECHECK_FILES_REFS from the clone (CITECHECK_CEPH)
	go run ./hack/citecheck files --out $(CITECHECK_FILES_LIST) $(CITECHECK_FILES_REFS)

.PHONY: citecheck-files-check
citecheck-files-check: ## Fail when the list of ceph's citable files is not the clone's at CITECHECK_FILES_REFS
	@go run ./hack/citecheck files --check $(CITECHECK_FILES_LIST) $(CITECHECK_FILES_REFS)

# The Go files under the PKGS directories, at any depth, outside testdata.
CITECHECK_GO_FILES = $(if $(PKGS),$(shell find $(PKGS) -name '*.go' -not -path '*/testdata/*' | sort))

.PHONY: citecheck-go
citecheck-go: ## Check the Ceph source citations in the Go comments under the PKGS directories: make citecheck-go PKGS="internal/driver ..."
	@test -n "$(PKGS)" || { echo "set PKGS to the directories whose Go comments to check" >&2; exit 1; }
	go run ./hack/citecheck $(CITECHECK_GO_FILES)

.PHONY: citecheck-go-fix
citecheck-go-fix: ## Rewrite the plain Ceph citations in the Go comments under the PKGS directories into links, in place: make citecheck-go-fix PKGS="internal/driver ..."
	@test -n "$(PKGS)" || { echo "set PKGS to the directories whose Go comments to rewrite" >&2; exit 1; }
	go run ./hack/citecheck --fix $(CITECHECK_GO_FILES)

.PHONY: standins-check
standins-check: ## Fail when a deleted stand-in for Ceph is back or imported, or a generated fake is not listed, or a listed one is gone (hack/standins)
	@go run ./hack/standins

.PHONY: check
check: generate-check fmt-check vet integration-dry-run lint fix-check tidy-check release-pins-check parity-options-check bench-plan-check ledger-check citation-form-check citation-go-check citecheck-files-check standins-check test ## The local gate
	@go run ./hack/specreport remind --expected $(EXPECTED_SPECS)

# Disposable one-worker Rook clusters on kind, one per release, driven by
# rooket (hack/rooket/README.md). RELEASE is squid or tentacle; each release is
# its own cluster, rgw-go-RELEASE, with its output in hack/rooket/out/RELEASE/.
RELEASE ?=
# The rooket binary the harness scripts and the gate run. go test runs the gate
# in its package directory, so a path is made absolute; a bare name is left for
# PATH to resolve.
ROOKET ?= rooket
ROOKET_BIN = $(if $(findstring /,$(ROOKET)),$(abspath $(ROOKET)),$(ROOKET))
CLUSTER_OUT = $(CURDIR)/hack/rooket/out/$(RELEASE)
# What runs the commands of these targets that link librados, given the
# release first: empty runs them on this host, and CI names
# hack/rooket/in-builder.sh, which runs them in the RELEASE's builder beside
# its cluster. Their variables go through env, so that a builder gets them too.
CGO_RUN ?=
CGO_RUN_RELEASE = $(if $(CGO_RUN),$(CGO_RUN) $(RELEASE))

# The targets that run an rgw-go on the host against a cluster, themselves,
# through a script or through a recursive make, which inherits the export.
# rgw-go registers in the manager's service map unless told not to, and
# librados reports the Ceph build the process links there, so a host rgw-go
# linking another build than the cluster's would add a second one to `ceph
# versions`. A target added later that runs one joins the list.
SERVICE_MAP_OFF_TARGETS = integration admin-gate lc-gate gate read-gate rgw-go-up lc-mode s3tests admin-suite \
  s3tests-parity admin-parity admin-record s3tests-record s3tests-record-tests bench-gateway
$(SERVICE_MAP_OFF_TARGETS): export RGW_GO_SERVICE_MAP = false

.PHONY: need-release
need-release: export RELEASE_GIVEN = $(value RELEASE)
need-release:
	@case "$$RELEASE_GIVEN" in squid | tentacle) ;; *) echo "set RELEASE=squid or RELEASE=tentacle" >&2; exit 1 ;; esac

# Where the OSD's disk is: memory, or a directory on disk. Unset, the shared
# cluster's is in memory and any other's in rooket's state directory. It never
# grows past CLUSTER_DISK_GB.
CLUSTER_DISK ?=
CLUSTER_DISK_GB ?= 6

.PHONY: cluster-up
cluster-up: need-release ## Start the RELEASE cluster and write its client config
	ROOKET=$(ROOKET_BIN) RGW_GO_OSD_DISK=$(CLUSTER_DISK) RGW_GO_OSD_DISK_GB=$(CLUSTER_DISK_GB) hack/rooket/up.sh $(RELEASE)

# After the data set, populate adds the storage classes the s3-tests conf
# names, before any rgw-go starts: rgw-go reads the zone only when it starts.
# The command is given every flag, so that no S3TESTS_ variable or config
# file changes what it adds.
.PHONY: populate
populate: need-release ## Write the fixed data set through the RELEASE cluster's radosgw and add the storage classes s3-tests names
	ROOKET=$(ROOKET_BIN) hack/rooket/populate.sh $(RELEASE)
	go run ./hack/s3tests classes --config "" --log-level info --log-format json --release $(RELEASE) \
	  --rooket $(ROOKET_BIN) --root $(CURDIR)

# hack/checkcluster's package doc owns how a run shares its cluster and how it
# picks one.
PKGS ?=
FOCUS ?=
PROCS ?= 4
REPLACE ?= false
# A command that starts a cluster in its own time, for a host that spaces its
# starts: it takes the cluster's suffix, the release and the start's command.
CLUSTER_START_WITH ?=

# hack/checkcluster reads what these targets take from its environment, as it
# is: a spec's name, which FOCUS matches, may hold any character that a shell,
# or make without $(value), would act on. make gives its commands a variable of
# its command line too, and expands it for them unless it is unexported.
unexport PKGS FOCUS FUZZ PART PROCS REPLACE CLUSTER_START_WITH CLUSTER_DISK CLUSTER_DISK_GB
CHECKCLUSTER_TARGETS = check-cluster check-cluster-build check-cluster-run check-schedules fuzz-usage-trim fuzz-auth cluster-shared
$(CHECKCLUSTER_TARGETS): export CHECKCLUSTER_RELEASE = $(value RELEASE)
$(CHECKCLUSTER_TARGETS): export CHECKCLUSTER_TAGS = $(SPEC_TAGS)
$(CHECKCLUSTER_TARGETS): export CHECKCLUSTER_PACKAGES = $(value PKGS)
$(CHECKCLUSTER_TARGETS): export CHECKCLUSTER_FOCUS = $(value FOCUS)
$(CHECKCLUSTER_TARGETS): export CHECKCLUSTER_PART = $(value PART)
$(CHECKCLUSTER_TARGETS): export CHECKCLUSTER_PROCS = $(value PROCS)
$(CHECKCLUSTER_TARGETS): export CHECKCLUSTER_REPLACE = $(value REPLACE)
$(CHECKCLUSTER_TARGETS): export CHECKCLUSTER_START_WITH = $(value CLUSTER_START_WITH)

.PHONY: check-cluster
check-cluster: need-release ## Run the RELEASE's cluster specs, or those of PKGS that match FOCUS, or a PART of them (1/3), on the shared cluster or this checkout's own
	ROOKET=$(ROOKET_BIN) $(CGO_RUN_RELEASE) go run "-tags=$(GO_TAGS)" ./hack/checkcluster run

# check-cluster in two, for a host where builds take a lock: the first
# compiles, for both releases, and the second waits for the cluster and runs
# the specs.
.PHONY: check-cluster-build
check-cluster-build: ## Compile the cluster specs of PKGS for check-cluster-run, on either release
	go run "-tags=$(GO_TAGS)" ./hack/checkcluster build

.PHONY: check-cluster-run
check-cluster-run: need-release ## Run what check-cluster-build compiled, as check-cluster does, and compile nothing
	@test -x hack/checkcluster/out/bin/checkcluster || { echo "make check-cluster-build first" >&2; exit 1; }
	ROOKET=$(ROOKET_BIN) hack/checkcluster/out/bin/checkcluster run --built

# The families of schedules that check-cluster draws a hundred or more of, for
# longer: SCHEDULES of each from the seed SEED, those of the specs FOCUS
# matches. SCHEDULES=1 SEED=n runs one again and prints its steps. It fails on
# any fault but those of a defect that the plan has a task for, and prints how
# often it met each of these.
SCHEDULES ?= 5000
SEED ?= 0

.PHONY: check-schedules
check-schedules: export CHECKCLUSTER_PACKAGES = ./internal/driver
check-schedules: export CHECKCLUSTER_FOCUS = $(or $(value FOCUS),a schedule of the requests)
check-schedules: need-release ## Run SCHEDULES schedules of concurrent requests a family, from SEED, as check-cluster runs its specs
	$(CGO_RUN_RELEASE) env "RGW_GO_SCHEDULES=$(SCHEDULES)" "RGW_GO_SCHEDULES_FIRST=$(SEED)" \
	  go run "-tags=$(GO_TAGS)" ./hack/checkcluster run

# How long to fuzz, as go test's -fuzztime takes it. PROCS is how many workers.
# A target with several fuzz tests runs each for that long, one after another, or
# those alone whose name FUZZ matches.
FUZZTIME ?= 1m
FUZZ ?=

.PHONY: fuzz-usage-trim
fuzz-usage-trim: export CHECKCLUSTER_PACKAGES = ./internal/admin
fuzz-usage-trim: export CHECKCLUSTER_FOCUS = FuzzUsageTrimQuery
fuzz-usage-trim: need-release ## Fuzz the query of DELETE /admin/usage for FUZZTIME on the RELEASE cluster, as check-cluster runs its specs
	$(CGO_RUN_RELEASE) env "RGW_GO_FUZZTIME=$(FUZZTIME)" go run "-tags=$(GO_TAGS)" ./hack/checkcluster run

.PHONY: fuzz-auth
fuzz-auth: export CHECKCLUSTER_PACKAGES = ./internal/auth
fuzz-auth: export CHECKCLUSTER_FOCUS = $(or $(value FUZZ),Fuzz)
fuzz-auth: need-release ## Fuzz the requests that internal/auth authenticates, each test (or FUZZ) for FUZZTIME, as check-cluster runs its specs
	$(CGO_RUN_RELEASE) env "RGW_GO_FUZZTIME=$(FUZZTIME)" go run "-tags=$(GO_TAGS)" ./hack/checkcluster run

.PHONY: cluster-shared
cluster-shared: export RGW_GO_OSD_DISK = $(or $(value CLUSTER_DISK),memory)
cluster-shared: export RGW_GO_OSD_DISK_GB = $(value CLUSTER_DISK_GB)
cluster-shared: need-release ## Attach this checkout to the host's shared RELEASE cluster, starting it when none is sound (REPLACE=true: a new one)
	ROOKET=$(ROOKET_BIN) go run "-tags=$(GO_TAGS)" ./hack/checkcluster shared

# Every package outside test/ whose specs carry the integration label; the
# gate is make gate's. -ginkgo.fail-on-empty fails a package whose filter
# selects no spec, so a lost label or build tag cannot pass as a run.
# ./test/integration runs in a go test of its own after the others, never
# beside them: its specs link extra buckets to the populated user alice and
# sync her stats, while internal/cls/user's specs pin alice's bucket list and
# header to the population. It runs when the first go test fails too, so a
# failure there hides none of its results, and the target fails if either
# does. make integration leaves out the specs labelled rgw-go, which make
# admin-gate runs: the admin, CORS and ?layout and otp gates' need the rgw-go
# make rgw-go-up starts, and the website gate builds an rgw-go of its own and
# restarts the radosgw twice.
.PHONY: integration
integration: need-release ## Run the integration specs against the RELEASE cluster
	@tags="$(GO_TAGS),integration"; \
	pkgs=$$(grep -rl --include='*_test.go' 'Label("integration"' cmd hack internal | sed -e 's|/[^/]*$$||' -e 's|^|./|' | sort -u); \
	[ -n "$$pkgs" ] || { echo "no package outside test/ holds an integration spec" >&2; exit 1; }; \
	status=0; \
	ROOKET=$(ROOKET_BIN) $(CGO_RUN_RELEASE) env RGW_GO_TEST_CEPH_CONF=$(CLUSTER_OUT)/ceph.conf \
	  go test "-tags=$$tags" -race -count=1 -timeout=25m $$pkgs -ginkgo.label-filter=integration -ginkgo.fail-on-empty || status=1; \
	$(CGO_RUN_RELEASE) env RGW_GO_TEST_CEPH_CONF=$(CLUSTER_OUT)/ceph.conf \
	  go test "-tags=$$tags" -race -count=1 -timeout=25m ./test/integration '-ginkgo.label-filter=integration && !rgw-go && !lc-gate' -ginkgo.fail-on-empty || status=1; \
	exit $$status

# The admin gate signs as rgwgo-admin, which holds every admin cap with keys
# the spec commits; the specs remove it when they end, and the trap removes
# it, with the garbage its removal leaves, when go test ends some other way.
# Its go test timeout is explicit and below the workflow step's, so that a
# run that hangs ends in go test's goroutine dump rather than a cancelled
# step. The lifecycle workers' specs run workers of their own beside the two
# gateways, whose own must be off (make lc-mode LC=off).

.PHONY: admin-gate
admin-gate: need-release ## Run the admin, website, CORS, ?layout and otp, versioning and lifecycle gates against the RELEASE cluster's radosgw and the rgw-go rgw-go-up started (the website and lifecycle gates build their own)
	ROOKET=$(ROOKET_BIN) hack/rooket/no-lc-worker.sh $(RELEASE)
	trap 'ROOKET=$(ROOKET_BIN) hack/admin/remove-user.sh $(RELEASE) rgwgo-admin || echo "could not remove the user rgwgo-admin" >&2' EXIT; \
	$(CGO_RUN_RELEASE) env RGW_GO_TEST_CEPH_CONF=$(CLUSTER_OUT)/ceph.conf RGW_GO_TEST_ROOKET=$(ROOKET_BIN) \
	  go test "-tags=$(GO_TAGS),integration" -race -count=1 -timeout=33m ./test/integration -ginkgo.label-filter=rgw-go -ginkgo.fail-on-empty

# The lifecycle specs that take several lifecycle days, or a stalled worker's
# session, which CI runs only for a change to lifecycle code.
.PHONY: lc-gate
lc-gate: need-release ## Run both gateways' lifecycle workers together, crashed and stalled, against the RELEASE cluster and the rgw-go rgw-go-up started
	ROOKET=$(ROOKET_BIN) hack/rooket/no-lc-worker.sh $(RELEASE)
	$(CGO_RUN_RELEASE) env RGW_GO_TEST_CEPH_CONF=$(CLUSTER_OUT)/ceph.conf RGW_GO_TEST_ROOKET=$(ROOKET_BIN) \
	  go test "-tags=$(GO_TAGS),integration" -race -count=1 -timeout=22m ./test/integration -ginkgo.label-filter=lc-gate -ginkgo.fail-on-empty

# The gate's read specs need an rgw-go beside the radosgw, which make
# read-gate starts; make gate leaves them out.
.PHONY: gate
gate: need-release ## Run the phase 0 gate against the populated RELEASE cluster
	$(CGO_RUN_RELEASE) env RGW_GO_TEST_CEPH_CONF=$(CLUSTER_OUT)/ceph.conf \
	RGW_GO_TEST_MANIFEST=$(CLUSTER_OUT)/manifest.json \
	RGW_GO_TEST_ROOKET=$(ROOKET_BIN) \
	  go test "-tags=$(GO_TAGS),integration" -race -count=1 -v ./test/gate/... -args -ginkgo.v '-ginkgo.label-filter=!read'

.PHONY: read-gate
read-gate: need-release ## Read the populated corpus through rgw-go and the RELEASE cluster's radosgw and compare
	ROOKET=$(ROOKET_BIN) GO_TAGS=$(GO_TAGS) hack/rooket/read-gate.sh $(RELEASE) $(RGW_GO_FLAGS)

# The gateway s3tests and admin-suite run against, and the run id that names
# their reports. TESTS names a file of pytest node ids, one a line, for
# s3tests to run alone, s3tests-record-tests to record and s3tests-pin to
# write. SET is the s3-tests set s3tests and s3tests-parity run: pr, the gate
# set less the tests hack/s3tests/gate-only.txt names, or gate; the
# recordings choose their own sets whatever it says.
GATEWAY ?= radosgw
RUN ?= local
TESTS ?=
SET ?= pr
# The LC mode, the gateways whose lifecycle workers run: off, the parity
# mode, radosgw, rgw-go, or both. Each s3-tests target sets it first, and
# each record and parity run carries it as the meta lc; the admin suite runs
# in the parity mode, and s3tests-record, which refuses LC, records the pr
# set in off, the mode a pull request's check compares it in, and the
# gate-only tests in radosgw, the radosgw counterpart of the rgw-go mode the
# phase gate compares them in.
LC ?= off

# lc-mode is given every flag, so that no S3TESTS_ variable or config file
# changes what it sets. The make it restarts rgw-go with is named through a
# variable of its own: make -n runs a recipe line that names $(MAKE) itself.
LC_MODE_MAKE = $(MAKE)

.PHONY: lc-mode
lc-mode: need-release ## Run the lifecycle workers LC (off|radosgw|rgw-go|both) names on the RELEASE cluster
	ROOKET=$(ROOKET_BIN) hack/rooket/no-lc-worker.sh $(RELEASE)
	go run ./hack/s3tests lc-mode --config "" --log-level info --log-format json --release $(RELEASE) --mode $(LC) \
	  --rooket $(ROOKET_BIN) --root $(CURDIR) --make $(LC_MODE_MAKE)

.PHONY: s3tests
s3tests: need-release ## Run the s3-tests SET (pr|gate), or the TESTS file's tests of it, against GATEWAY (radosgw|rgw-go) on the RELEASE cluster in the LC mode; junit under hack/s3tests/out/
	$(MAKE) lc-mode RELEASE=$(RELEASE) LC=$(LC)
	ROOKET=$(ROOKET_BIN) S3TESTS_BASELINE=$(BASELINE) hack/s3tests/run.sh $(RELEASE) $(GATEWAY) $(RUN) $(SET) $(TESTS)

.PHONY: admin-suite
admin-suite: need-release ## Run go-ceph's rgw/admin suite at its pinned tag against GATEWAY on the RELEASE cluster in the parity mode; go test -json under hack/admin/_out/
	$(MAKE) lc-mode RELEASE=$(RELEASE) LC=off
	$(CGO_RUN_RELEASE) env ROOKET=$(ROOKET_BIN) hack/admin/run.sh $(RELEASE) $(GATEWAY) $(RUN)

# hack/parity's package doc owns the ledger, the result file and the
# comparison rules. A record that appends to a ledger takes the reasons for
# its changed outcomes from REASONS, a file of test ids each followed by its
# reason. DRAFT, when set, makes the ledger a draft: a change REASONS does not
# cover gets the reason "unreviewed: DRAFT", which diff accepts and make
# ledger-check and the ci workflow refuse. PIN_REASON says why a full record
# at a source the ledger does not pin re-stamps every outcome there, which the
# base pin it appends must carry, or why a full record at the head moves the
# venv, under a pytest_freeze other than the newest entries', which each entry
# it re-stamps must carry.
REASONS ?=
DRAFT ?=
PIN_REASON ?=
RECORD_FLAGS = $(if $(REASONS),--reasons $(REASONS)) $(if $(DRAFT),--draft "$(DRAFT)") \
  $(if $(PIN_REASON),--pin-reason "$(PIN_REASON)")

.PHONY: parity-record
parity-record: ## Append RUN-FILES to a ledger: make parity-record SUITE=s3tests FORMAT=junit LEDGER=test/s3tests/baseline/squid.json META="release=squid ceph_version=19.2.7 s3tests_commit=..." FILES="a.xml b.xml" [SUBSET=1] [REASONS=FILE] [PIN_REASON=TEXT]
	go run ./hack/parity record --format $(FORMAT) --suite $(SUITE) --ledger $(LEDGER) $(if $(SUBSET),--subset) $(RECORD_FLAGS) \
	  $(foreach kv,$(META),--meta $(kv)) $(FILES)

.PHONY: parity-check
parity-check: ## Compare a candidate result with a ledger: make parity-check BASELINE=... CANDIDATE=...
	go run ./hack/parity diff --baseline $(BASELINE) --candidate $(CANDIDATE)

# The ledger s3tests-parity compares rgw-go's run with; a record made on the
# runner passes the copy it has just appended to. hack/parity runs as a
# built binary because go run exits 1 for any failure: make's error line
# then names the diff's own status, 1 for a test that differs or whose entry
# is stale under another Ceph version, and 2 for a run at another s3-tests
# commit than the ledger's head, for another release, or in another venv than
# the one the ledger was last recorded under, which hack/s3tests/constraints.txt
# names and the run's record carries the digest of as pytest_freeze. The record
# is made from the run's .freeze file, which also gives it two keys only a
# candidate's record carries: the digest of the freeze's package lines and its
# Python's minor version. They let the diff, given the constraints, pass with a
# note a venv that differs from the ledger's in the Python's patch release
# alone, as the runner image's python3 moves under its label. A run of the pr
# set is compared over the tests it selected alone, so that the
# ledger's gate-only tests are not missing from it, and the diff lists,
# without failing, each other ledger test the run no longer selects, as
# dropped from the pr set; a run of the gate set is compared over every test
# of the ledger. SUMMARY names a markdown file, such as a CI job's summary,
# that the diff appends that list to when it is not empty. s3tests gives
# run.sh the ledger as S3TESTS_BASELINE, so that a run of rgw-go in another
# venv stops at its start, as the diff would stop it at its end.
BASELINE ?= test/s3tests/baseline/$(RELEASE).json
SUMMARY ?=

.PHONY: s3tests-parity
s3tests-parity: need-release ## Run the s3-tests SET (pr|gate) against rgw-go and compare with radosgw's ledger
	$(MAKE) s3tests RELEASE=$(RELEASE) GATEWAY=rgw-go RUN=parity SET=$(SET) TESTS= LC=$(LC)
	go build -o bin/parity ./hack/parity
	bin/parity record --format junit --suite s3tests --out $(CLUSTER_OUT)/s3tests-rgw-go.json \
	  --meta release=$(RELEASE) --meta ceph_version=$$(jq -r .ceph_version $(CLUSTER_OUT)/manifest.json) --meta gateway=rgw-go \
	  --meta s3tests_commit=$$(hack/s3tests/run.sh --print-commit) --meta deselect=$$(hack/s3tests/run.sh --print-deselect) \
	  --freeze hack/s3tests/out/$(RELEASE)-rgw-go-parity.freeze --meta lc=$(LC) \
	  hack/s3tests/out/$(RELEASE)-rgw-go-parity.xml
	bin/parity diff --baseline $(BASELINE) --candidate $(CLUSTER_OUT)/s3tests-rgw-go.json --known test/s3tests/known-differences-$(RELEASE).txt \
	  --constraints hack/s3tests/constraints.txt $(if $(SUMMARY),--summary "$(SUMMARY)") \
	  $(if $(filter gate,$(SET)),,--selection hack/s3tests/out/$(RELEASE)-rgw-go-parity.ids \
	    --gate-only hack/s3tests/out/$(RELEASE)-rgw-go-parity.gate-only.ids)

# The ledger admin-parity compares rgw-go's run with; a record made elsewhere
# passes the copy it has just appended to.
ADMIN_BASELINE ?= test/admin/baseline/$(RELEASE).json

.PHONY: admin-parity
admin-parity: need-release ## Run go-ceph's rgw/admin suite against rgw-go and compare with radosgw's ledger
	$(MAKE) admin-suite RELEASE=$(RELEASE) GATEWAY=rgw-go RUN=parity
	go build -o bin/parity ./hack/parity
	bin/parity record --format gotest --suite admin --out $(CLUSTER_OUT)/admin-rgw-go.json \
	  --meta release=$(RELEASE) --meta ceph_version=$$(jq -er .ceph_version $(CLUSTER_OUT)/manifest.json) --meta gateway=rgw-go \
	  --meta go_ceph_tag=$$(hack/admin/run.sh --print-tag) --meta deselect=$$(hack/admin/run.sh --print-deselect) \
	  hack/admin/_out/$(RELEASE)-rgw-go-parity.jsonl
	bin/parity diff --baseline $(ADMIN_BASELINE) --candidate $(CLUSTER_OUT)/admin-rgw-go.json

# The ledger admin-record appends radosgw's runs to: OUT, else the committed
# one.
ADMIN_RECORD_OUT = $(or $(OUT),test/admin/baseline/$(RELEASE).json)

.PHONY: admin-record
admin-record: need-release ## Run go-ceph's rgw/admin suite twice against radosgw, after rgw-go-up, and append it to the ledger OUT (default test/admin/baseline/RELEASE.json)
	@test -f $(CLUSTER_OUT)/rgw-go.endpoint || { echo "run make rgw-go-up RELEASE=$(RELEASE) first: radosgw records under the parity options it sets, its LC option the mode make lc-mode sets" >&2; exit 1; }
	$(MAKE) admin-suite RELEASE=$(RELEASE) GATEWAY=radosgw RUN=base1
	$(MAKE) admin-suite RELEASE=$(RELEASE) GATEWAY=radosgw RUN=base2
	go build -o bin/parity ./hack/parity
	mkdir -p $(dir $(ADMIN_RECORD_OUT))
	ceph_version=$$(jq -er .ceph_version $(CLUSTER_OUT)/manifest.json) && \
	tag=$$(hack/admin/run.sh --print-tag) && \
	deselect=$$(hack/admin/run.sh --print-deselect) && \
	bin/parity record --format gotest --suite admin --ledger $(ADMIN_RECORD_OUT) $(RECORD_FLAGS) \
	  --meta release=$(RELEASE) --meta ceph_version=$$ceph_version --meta gateway=radosgw \
	  --meta go_ceph_tag=$$tag --meta deselect=$$deselect \
	  hack/admin/_out/$(RELEASE)-radosgw-base1.jsonl hack/admin/_out/$(RELEASE)-radosgw-base2.jsonl

# The ledger s3tests-record and s3tests-record-tests append radosgw's runs to:
# OUT, else the committed one.
S3TESTS_RECORD_OUT = $(or $(OUT),test/s3tests/baseline/$(RELEASE).json)

# s3tests_record LEDGER,RUN1,RUN2,LC,FLAGS is the command that appends
# radosgw's two s3-tests runs, made in the LC mode LC, to the ledger LEDGER
# with the record flags FLAGS. It is one command, so that one recipe line can
# chain two of them.
s3tests_record = ceph_version=$$(jq -er .ceph_version $(CLUSTER_OUT)/manifest.json) && \
  commit=$$(hack/s3tests/run.sh --print-commit) && \
  deselect=$$(hack/s3tests/run.sh --print-deselect) && \
  freeze=$$(sha256sum hack/s3tests/out/$(RELEASE)-radosgw-$(3).freeze | cut -c1-12) && \
  bin/parity record --format junit --suite s3tests --ledger $(1) --pin-file hack/s3tests/PIN $(5) \
  --meta release=$(RELEASE) --meta ceph_version=$$ceph_version --meta gateway=radosgw \
  --meta s3tests_commit=$$commit --meta deselect=$$deselect --meta pytest_freeze=$$freeze --meta lc=$(4) \
  hack/s3tests/out/$(RELEASE)-radosgw-$(2).xml hack/s3tests/out/$(RELEASE)-radosgw-$(3).xml

# s3tests_append RUN1,RUN2,LC[,FLAGS] appends radosgw's two s3-tests runs,
# made in the LC mode LC, to the ledger S3TESTS_RECORD_OUT.
define s3tests_append
go build -o bin/parity ./hack/parity
mkdir -p $(dir $(S3TESTS_RECORD_OUT))
$(call s3tests_record,$(S3TESTS_RECORD_OUT),$(1),$(2),$(3),$(4) $(RECORD_FLAGS))
endef

# The reasons, as REASONS gives them, for the entries s3tests-record's
# record of the gate-only tests appends. REASONS and PIN_REASON are its full
# record's: a reason for a test a record does not append is refused, and a
# record at the chain's head appends no pin.
GATE_ONLY_REASONS ?=
GATE_ONLY_RECORD_FLAGS = $(if $(GATE_ONLY_REASONS),--reasons $(GATE_ONLY_REASONS)) $(if $(DRAFT),--draft "$(DRAFT)")

# The gate-only tests the selection of s3tests-record's second run of the pr
# set left out, one node id a line, as run.sh writes them: the tests its full
# record leaves and its record of the gate-only tests runs. Its first run's
# must be the same.
S3TESTS_GATE_ONLY_IDS = hack/s3tests/out/$(RELEASE)-radosgw-base2.gate-only.ids

# The copy of OUT that s3tests-record appends both of its records to, which
# replaces OUT once both have: beside OUT, so that the rename that replaces
# it is atomic, and hidden, so that no wildcard of ledgers takes it for one.
S3TESTS_RECORD_SCRATCH = $(dir $(S3TESTS_RECORD_OUT)).$(notdir $(S3TESTS_RECORD_OUT)).recording

# rgw-go-up sets the parity options on radosgw's entity as well as rgw-go's,
# but for rgw_enable_lc_threads, which each run's make lc-mode sets through
# the object store's rgwConfig, so a baseline recorded after it is radosgw
# under the options rgw-go is compared under; its endpoint file is the sign it
# has run. s3tests-record chooses each set's LC mode whatever SET says, and
# refuses LC, which no longer chooses it. It runs the pr set in the parity
# mode, off, the mode a pull request's check compares it in. Then, when the
# pr set's selection left gate-only tests out, it runs those, as
# s3tests-record-tests runs tests, in radosgw's mode, the radosgw counterpart
# of the rgw-go mode the phase gate compares them in, since they wait for a
# lifecycle worker. Only then does it record, into a copy of OUT: first the
# pr set, a full record that retires every ledger test it did not run but the
# gate-only tests, which it leaves; then the gate-only tests, a subset
# record. The full record comes first since it is the one that may append a
# pin or move the venv, and a subset record runs at the chain's head. The copy
# replaces OUT only once both records have succeeded, so a run that stops
# anywhere leaves OUT as it was, and the same make s3tests-record again,
# with what it lacked, records afresh. DRAFT goes to both records.
.PHONY: s3tests-record
s3tests-record: need-release ## Run the s3-tests pr set twice against radosgw in the LC mode off, then the gate-only tests twice in radosgw's, after rgw-go-up, and append both records to the ledger OUT (default test/s3tests/baseline/RELEASE.json)
	$(if $(filter-out file,$(origin LC)),$(error s3tests-record takes no LC: it records the pr set in off, the mode a pull request's check compares it in, and the gate-only tests in radosgw, the radosgw counterpart of the rgw-go mode the phase gate compares them in; make s3tests-record-tests records chosen tests in the mode LC names))
	@test -f $(CLUSTER_OUT)/rgw-go.endpoint || { echo "run make rgw-go-up RELEASE=$(RELEASE) first: radosgw records under the parity options it sets, its LC option the mode make lc-mode sets" >&2; exit 1; }
	$(MAKE) s3tests RELEASE=$(RELEASE) GATEWAY=radosgw RUN=base1 SET=pr TESTS= LC=off
	$(MAKE) s3tests RELEASE=$(RELEASE) GATEWAY=radosgw RUN=base2 SET=pr TESTS= LC=off
	@cmp -s hack/s3tests/out/$(RELEASE)-radosgw-base1.gate-only.ids $(S3TESTS_GATE_ONLY_IDS) || \
	  { echo "the pr set's two runs left different gate-only tests out; nothing is recorded" >&2; exit 1; }
	@if test -s $(S3TESTS_GATE_ONLY_IDS); then \
	  $(MAKE) s3tests RELEASE=$(RELEASE) GATEWAY=radosgw RUN=tests1 SET=gate TESTS=$(S3TESTS_GATE_ONLY_IDS) LC=radosgw && \
	  $(MAKE) s3tests RELEASE=$(RELEASE) GATEWAY=radosgw RUN=tests2 SET=gate TESTS=$(S3TESTS_GATE_ONLY_IDS) LC=radosgw; \
	else echo "the pr set's selection left no gate-only test out, so there is no gate-only record"; fi
	go build -o bin/parity ./hack/parity
	mkdir -p $(dir $(S3TESTS_RECORD_OUT))
	scratch=$(S3TESTS_RECORD_SCRATCH) && trap 'rm -f "$$scratch"' EXIT && rm -f "$$scratch" && \
	  { ! test -f $(S3TESTS_RECORD_OUT) || cp $(S3TESTS_RECORD_OUT) "$$scratch"; } && \
	  { $(call s3tests_record,"$$scratch",base1,base2,off,--leave $(S3TESTS_GATE_ONLY_IDS) $(RECORD_FLAGS)); } && \
	  { ! test -s $(S3TESTS_GATE_ONLY_IDS) || \
	    { $(call s3tests_record,"$$scratch",tests1,tests2,radosgw,--subset $(GATE_ONLY_RECORD_FLAGS)); }; } && \
	  mv -f "$$scratch" $(S3TESTS_RECORD_OUT)

.PHONY: s3tests-record-tests
s3tests-record-tests: need-release ## Run the TESTS file's s3-tests, of the gate set, twice against radosgw, after rgw-go-up, and append them alone to the ledger OUT (default test/s3tests/baseline/RELEASE.json)
	@test -n "$(TESTS)" || { echo "set TESTS to a file of pytest node ids, one a line, such as make s3tests-pin writes" >&2; exit 1; }
	@test -f $(CLUSTER_OUT)/rgw-go.endpoint || { echo "run make rgw-go-up RELEASE=$(RELEASE) first: radosgw records under the parity options it sets, its LC option the mode make lc-mode sets" >&2; exit 1; }
	$(MAKE) s3tests RELEASE=$(RELEASE) GATEWAY=radosgw RUN=tests1 SET=gate TESTS=$(TESTS) LC=$(LC)
	$(MAKE) s3tests RELEASE=$(RELEASE) GATEWAY=radosgw RUN=tests2 SET=gate TESTS=$(TESTS) LC=$(LC)
	$(call s3tests_append,tests1,tests2,$(LC),--subset)

# A clone of Ceph that holds the s3-tests pin and NEW, the commit to pin.
CLONE ?=
NEW ?=

.PHONY: s3tests-pin
s3tests-pin: ## Move the s3-tests pin to NEW, a commit of rgw-go-s3tests proven additive or reworded in CLONE, and append it to both ledgers; an additive move writes its tests to TESTS
	@test -n "$(CLONE)" -a -n "$(NEW)" || { echo "set CLONE to a clone of Ceph and NEW to the commit to pin" >&2; exit 1; }
	go run ./hack/parity pin --clone $(CLONE) --new $(NEW) $(if $(TESTS),--tests $(TESTS))

.PHONY: bench-seam
bench-seam: need-release ## Sweep the seam microbenchmark and the rados bench floor against the RELEASE cluster; BENCH_LIMITER=1 re-runs only its over-budget cell under the in-flight limiter
	ROOKET=$(ROOKET_BIN) RGW_GO_TEST_CEPH_CONF=$(CLUSTER_OUT)/ceph.conf GO_TAGS=$(GO_TAGS) go run ./hack/bench/seam $(RELEASE)

.PHONY: elbencho
elbencho: ## Build the pinned jhoblitt/elbencho fork statically into hack/bench/out/elbencho
	hack/bench/elbencho-build.sh

# Extra rgw-go serve flags for rgw-go-up and bench-gateway, such as
# --rados-completions=pipe.
RGW_GO_FLAGS ?=
# The gateway comparison's profiles; empty runs them all (hack/bench/gateway).
PROFILES ?=

.PHONY: bench-gateway
bench-gateway: need-release ## Run the gateway comparison profiles against GATEWAY (radosgw|rgw-go) on the RELEASE cluster
	ROOKET=$(ROOKET_BIN) GO_TAGS=$(GO_TAGS) RGW_GO_FLAGS="$(RGW_GO_FLAGS)" go run ./hack/bench/gateway $(RELEASE) $(GATEWAY) $(PROFILES)

.PHONY: rgw-go-up
rgw-go-up: need-release ## Build rgw-go and run it on the host against the RELEASE cluster under the parity settings
	ROOKET=$(ROOKET_BIN) GO_TAGS=$(GO_TAGS) hack/rooket/rgw-go-up.sh $(RELEASE) $(RGW_GO_FLAGS)

.PHONY: rgw-go-down
rgw-go-down: need-release ## Stop the rgw-go that rgw-go-up started against the RELEASE cluster
	ROOKET=$(ROOKET_BIN) hack/rooket/rgw-go-down.sh $(RELEASE)

.PHONY: cluster-down
cluster-down: need-release ## Remove the RELEASE cluster, its disks and its output
	ROOKET=$(ROOKET_BIN) hack/rooket/down.sh $(RELEASE)

# The recipe is silent so that stdout carries the image reference alone.
.PHONY: image
image: need-release ## Build the derived Ceph image for RELEASE with rgw-go as radosgw (prints the reference)
	@hack/image/build.sh $(RELEASE)
