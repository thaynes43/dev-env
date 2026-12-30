# dev-env v2: the operator, the keeper, agentd and agent-run.
#
# Every target is safe to run in the shared dev-env pod (CLAUDE.md, "No CPU
# burners"): Go uses at most GO_PARALLELISM CPUs and packages at a time
# (GOMAXPROCS and -p), golangci-lint runs with --concurrency GO_PARALLELISM, and
# each command runs under `nice -n 19`. CI runs these same targets. Raise
# GO_PARALLELISM or clear NICE only on a machine of your own.

SHELL := /usr/bin/env bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := help

GO ?= go
GO_PARALLELISM ?= 2
NICE ?= nice -n 19

# Go's soft memory limit for golangci-lint alone. --concurrency limits its CPU use
# and not its memory: without a limit it peaks at 4.3 to 4.5 GiB here, more than a
# whole size S session (4 GiB) has. With 2GiB it peaks at 2.0 to 2.1 GiB and finds
# the same (OP1553, measured 2026-12-28 at 301e1104). It needs about 2 GiB, so less
# saves nothing. If lint gets slow as the code grows, raise this. Empty lifts it.
LINT_GOMEMLIMIT ?= 2GiB

# Per-package go test timeout (go's default is 10m). ci.yml caps the whole Test
# job at 30 minutes, including checkout, setup and compile, and the whole make
# test takes about 20 minutes there, so a package timeout of 30m could never fire
# before the job is cancelled. 15m is above go's 10m default, leaves about four
# times the 234s measured for internal/agentd (2026-11-10, session pod, 2 CPUs,
# nice -n 19, scratch on /tmp), and lets a hung test end with go's own timeout
# and stack dump while the job is still alive. When the guard below keeps the
# HOME GOTMPDIR, internal/agentd still exceeds any reasonable timeout (over 45m
# measured), which is why both guard notices say so.
GO_TEST_TIMEOUT ?= 15m

# Where go test puts its work directory and t.TempDir files. A session pod sets
# GOTMPDIR under HOME, a network volume where fsync-heavy tests ran 70 to 100
# times slower (TestHistoryArchiveVerifyDetectsTamper: 110s on HOME, 1.5s on
# /tmp) and internal/agentd did not finish in 45 minutes. Test scratch goes to a
# fresh directory under GO_TEST_TMP_ROOT, removed when the target exits. Set
# GO_TEST_TMP_ROOT= (empty) to keep the caller's GOTMPDIR. TMPDIR is untouched.
#
# A pod's /tmp is an 8Gi emptyDir whose overflow evicts the pod, and Go enforces
# no quota, so the redirect has a budget guard: if GO_TEST_TMP_ROOT already holds
# more than GO_TEST_TMP_MAX_KB (default 4 GiB, half the cap, the rest is
# reserve), or du cannot measure it, the caller's GOTMPDIR is kept and one line
# says so. A du that exits non-zero is "cannot measure": its total leaves out what
# it could not read, so it proves nothing. du runs at most twice (the second run
# absorbs a file vanishing mid-walk); only an exit 0 with an all-digit total
# counts. The guard is a check at start, not a quota.
# Observed peaks: internal/agentd alone about 55 MB (OP690); one full make test
# stayed under 300 MiB (one observation, PR 1054).
GO_TEST_TMP_ROOT ?= /tmp
GO_TEST_TMP_MAX_KB ?= 4194304
GO_TEST_TMP_SETUP = tmp=; if [ -n '$(GO_TEST_TMP_ROOT)' ]; then \
	out="$$(du -sxk '$(GO_TEST_TMP_ROOT)' 2>/dev/null)" || out="$$(du -sxk '$(GO_TEST_TMP_ROOT)' 2>/dev/null)" || out=; \
	used="$$(printf %s "$$out" | cut -f1)"; \
	case "$$used" in ""|*[!0-9]*) used=;; esac; \
	if [ -z "$$used" ]; then \
		echo "make: cannot measure $(GO_TEST_TMP_ROOT); keeping GOTMPDIR; internal/agentd may not finish under GO_TEST_TIMEOUT on a network volume" >&2; \
	elif [ "$$used" -gt '$(GO_TEST_TMP_MAX_KB)' ]; then \
		echo "make: $(GO_TEST_TMP_ROOT) holds $$used KiB, above GO_TEST_TMP_MAX_KB=$(GO_TEST_TMP_MAX_KB); keeping GOTMPDIR; internal/agentd may not finish under GO_TEST_TIMEOUT on a network volume" >&2; \
	else \
		tmp="$$(mktemp -d '$(GO_TEST_TMP_ROOT)/dev-env-go-test.XXXXXX')"; trap 'rm -rf "$$tmp"' EXIT; \
	fi; \
fi
GO_TEST_ENV = $${tmp:+GOTMPDIR="$$tmp"}

# Child processes inherit these too: `go list` under controller-gen and
# golangci-lint, and the test binaries.
export GOMAXPROCS := $(GO_PARALLELISM)
export GOFLAGS := $(strip $(GOFLAGS) -p=$(GO_PARALLELISM))
# Static binaries everywhere. agent-run must be static (D-06); the operator
# image and the agent image then need no libc of a matching version.
export CGO_ENABLED := 0

BIN_DIR := $(CURDIR)/bin
TOOLS_DIR := $(BIN_DIR)/tools
# The portal binary is build-portal, and the front door is build-frontdoor, not
# this list. The agent image runs make build after copying only api, cmd, and
# internal, so a portal entry here breaks that image. The front door is its own
# image; the agent and operator images do not copy it out.
BINARIES := agent-run agentd dev-env-keeper dev-env-operator

# Stamped into every binary (internal/version). VERSION is the release tag; there
# is none before release-please's first release (B4). COMMIT stays empty here
# because the Go toolchain stamps the revision and a "-dirty" mark itself from
# the checkout. An empty value falls back to the toolchain's stamp. Where there is
# no .git, as in an image build, neither source exists: pass COMMIT=<sha>, and
# VERSION=<release tag> on a release build, or the binaries report "dev".
VERSION ?= $(shell git describe --tags --match 'v[0-9]*' --dirty 2>/dev/null)
COMMIT ?=
VERSION_PKG := github.com/thaynes43/dev-env/internal/version
LDFLAGS := -X $(VERSION_PKG).version=$(VERSION) -X $(VERSION_PKG).commit=$(COMMIT)

# Pinned tools, installed into bin/tools/ on first use. The file name carries
# the version, so a bump installs the new one.
# renovate: datasource=go depName=sigs.k8s.io/controller-tools
CONTROLLER_TOOLS_VERSION ?= v0.22.0
# renovate: datasource=go depName=github.com/golangci/golangci-lint/v2
GOLANGCI_LINT_VERSION ?= v2.16.0
# setup-envtest downloads kube-apiserver, etcd and kubectl for the envtest suites
# (from the controller-tools GitHub releases) into bin/tools/envtest/.
# renovate: datasource=go depName=sigs.k8s.io/controller-runtime/tools/setup-envtest
SETUP_ENVTEST_VERSION ?= v0.25.3
# The API server the envtest suites run against. It follows the main cluster's
# Kubernetes minor (v1.35.5 on 2026-10-06), not the client libraries in go.mod,
# so the suites prove the CRDs on the server haynes-ops applies them to. Bump it
# by hand when the cluster moves to a new minor; Renovate does not track it.
ENVTEST_K8S_VERSION ?= 1.35.0
CONTROLLER_GEN := $(TOOLS_DIR)/controller-gen-$(CONTROLLER_TOOLS_VERSION)
GOLANGCI_LINT := $(TOOLS_DIR)/golangci-lint-$(GOLANGCI_LINT_VERSION)
SETUP_ENVTEST := $(TOOLS_DIR)/setup-envtest-$(SETUP_ENVTEST_VERSION)
ENVTEST_DIR := $(TOOLS_DIR)/envtest

.PHONY: help
help: ## List the targets.
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z_-]+:.*## / {printf "  %-16s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: generate
generate: $(CONTROLLER_GEN) ## Regenerate the deep-copy code and the CRDs in config/crd/.
	$(NICE) $(CONTROLLER_GEN) object paths=./api/...
	$(NICE) $(CONTROLLER_GEN) crd paths=./api/... output:crd:artifacts:config=config/crd

.PHONY: check-generated
check-generated: generate ## Fail if the generated files differ from what is committed.
	@if [ -n "$$(git status --porcelain -- api config/crd)" ]; then \
		echo "Generated files are out of date. Run 'make generate' and commit the result:"; \
		git status --porcelain -- api config/crd; \
		git --no-pager diff -- api config/crd; \
		exit 1; \
	fi

.PHONY: check-maintenance-policy
check-maintenance-policy: ## Compile/evaluate the UNAPPLIED executor packet with checksum-pinned offline Kyverno.
	$(NICE) python3 scripts/check_maintenance_policy.py

.PHONY: check-layout
check-layout: ## Fail if a Go package under api/, cmd/, internal/ or scripts/ has no line in docs/repo-layout.md.
	@layout="$$(awk '/^## Layout/ {in_section = 1} in_section && /^```/ {fence++; if (fence == 2) exit; next} fence == 1' docs/repo-layout.md)"; \
	missing=0; \
	for dir in $$(find api cmd internal scripts -name '*.go' -not -path '*/testdata/*' -exec dirname {} \; | sort -u); do \
		if ! grep -q "^$$dir/ " <<<"$$layout"; then \
			echo "docs/repo-layout.md has no line for $$dir/"; missing=1; \
		fi; \
	done; \
	exit $$missing

.PHONY: lint
lint: $(GOLANGCI_LINT) ## Run golangci-lint.
	GOMEMLIMIT=$(LINT_GOMEMLIMIT) $(NICE) $(GOLANGCI_LINT) run --concurrency $(GO_PARALLELISM) ./...

# The envtest suites (internal/testenv) start a real kube-apiserver and etcd per
# package. Both inherit GOMAXPROCS and the nice level from go test, and -p caps
# how many packages, and so how many API servers, run at once.
.PHONY: test
test: $(SETUP_ENVTEST) ## Run the unit tests and the envtest suites, GO_PARALLELISM packages at a time.
	assets="$$($(ENVTEST_USE))"; $(ENVTEST_WRITABLE); $(GO_TEST_TMP_SETUP); \
		env $(GO_TEST_ENV) KUBEBUILDER_ASSETS="$$assets" $(NICE) $(GO) test -p $(GO_PARALLELISM) -timeout $(GO_TEST_TIMEOUT) ./...
	$(MAKE) --no-print-directory test-portal-localtest

# The portal local test instance (DESIGN-055) compiles only with this tag, so
# ./... above skips it. build-portal and the portal image never set it.
PORTAL_LOCALTEST_TAG := portallocaltest

.PHONY: test-portal-localtest
test-portal-localtest: ## Run the portal local test instance's tagged tests (DESIGN-055).
	$(GO_TEST_TMP_SETUP); env $(GO_TEST_ENV) $(NICE) $(GO) test -p $(GO_PARALLELISM) -timeout $(GO_TEST_TIMEOUT) -tags $(PORTAL_LOCALTEST_TAG) -run LocalTest ./web/portal/session/ ./web/portal/localtest/

.PHONY: portal-localtest
portal-localtest: ## Serve the portal on loopback with fixture data and a fixed test principal (DESIGN-055). LOCALTEST_ARGS="-listen 127.0.0.1:8099".
	$(NICE) $(GO) run -p $(GO_PARALLELISM) -tags $(PORTAL_LOCALTEST_TAG) ./web/portal/localtest $(LOCALTEST_ARGS)

.PHONY: envtest
envtest: $(SETUP_ENVTEST) ## Download the envtest binaries into bin/tools/envtest/, for a plain `go test`.
	@assets="$$($(ENVTEST_USE))"; $(ENVTEST_WRITABLE); echo "KUBEBUILDER_ASSETS=$$assets"

# setup-envtest prints the binaries' directory, downloading them on first use.
ENVTEST_USE = $(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(ENVTEST_DIR) -p path
# setup-envtest leaves its version directory read-only, which makes
# `git worktree remove --force` (and v1's worktree sweeper) fail. Undo that.
ENVTEST_WRITABLE = chmod -R u+w $(ENVTEST_DIR)

.PHONY: build
build: $(addprefix $(BIN_DIR)/,$(BINARIES)) ## Build every shared binary into bin/ and check that agent-run is static and small.
	@grep -q 'CGO_ENABLED=0' <<<"$$($(GO) version -m $(BIN_DIR)/agent-run)" \
		|| { echo "bin/agent-run was not built with CGO_ENABLED=0 (D-06)"; exit 1; }
	@if $(GO) version -m $(BIN_DIR)/agent-run | grep -E '^\s+dep\s+(k8s\.io|sigs\.k8s\.io)/'; then \
		echo "bin/agent-run links the Kubernetes libraries above; it imports only the standard library, apiv1 and agentd's protocol (D-06, D-50)"; exit 1; fi

.PHONY: build-portal
build-portal: ## Build only the portal BFF. The agent and operator images do not run this target.
	@mkdir -p $(BIN_DIR)
	$(NICE) $(GO) build -p $(GO_PARALLELISM) -tags= -trimpath -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/dev-env-portal ./cmd/dev-env-portal

.PHONY: build-frontdoor
build-frontdoor: ## Build the front-door server and model gate.
	@mkdir -p $(BIN_DIR)
	$(NICE) $(GO) build -p $(GO_PARALLELISM) -trimpath -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/dev-env-frontdoor ./cmd/dev-env-frontdoor
	$(NICE) $(GO) build -p $(GO_PARALLELISM) -trimpath -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/dev-env-model-gate ./cmd/dev-env-model-gate

# The CLI also ships as release assets (publish-agent.yml, the cli-assets job): a
# named linux/amd64 binary beside the macOS one. Static like the bin/agent-run
# that `make build` makes, with the same version stamp.
.PHONY: build-agent-run-linux
build-agent-run-linux: ## Cross-build agent-run for linux/amd64 into bin/ (release asset name).
	GOOS=linux GOARCH=amd64 $(NICE) $(GO) build -p $(GO_PARALLELISM) -trimpath -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/agent-run-linux-amd64 ./cmd/agent-run

# The CLI also ships as a macOS binary (laptops). Static like the Linux one.
.PHONY: build-agent-run-darwin
build-agent-run-darwin: ## Cross-build agent-run for darwin/arm64 into bin/.
	GOOS=darwin GOARCH=arm64 $(NICE) $(GO) build -p $(GO_PARALLELISM) -trimpath -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/agent-run-darwin-arm64 ./cmd/agent-run

# One rule per binary. FORCE leaves the up-to-date check to Go's build cache.
$(BIN_DIR)/%: FORCE
	$(NICE) $(GO) build -p $(GO_PARALLELISM) -trimpath -ldflags '$(LDFLAGS)' -o $@ ./cmd/$*

.PHONY: FORCE
FORCE:

.PHONY: tools
tools: $(CONTROLLER_GEN) $(GOLANGCI_LINT) $(SETUP_ENVTEST) ## Install the pinned tools into bin/tools/.

$(CONTROLLER_GEN):
	@mkdir -p $(TOOLS_DIR)
	GOBIN=$(TOOLS_DIR) $(NICE) $(GO) install -p $(GO_PARALLELISM) sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)
	mv $(TOOLS_DIR)/controller-gen $@

$(GOLANGCI_LINT):
	@mkdir -p $(TOOLS_DIR)
	GOBIN=$(TOOLS_DIR) $(NICE) $(GO) install -p $(GO_PARALLELISM) github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	mv $(TOOLS_DIR)/golangci-lint $@

$(SETUP_ENVTEST):
	@mkdir -p $(TOOLS_DIR)
	GOBIN=$(TOOLS_DIR) $(NICE) $(GO) install -p $(GO_PARALLELISM) sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION)
	mv $(TOOLS_DIR)/setup-envtest $@

.PHONY: clean
clean: ## Remove the built binaries. The tools in bin/tools/ stay.
	rm -f $(addprefix $(BIN_DIR)/,$(BINARIES)) $(BIN_DIR)/dev-env-portal $(BIN_DIR)/dev-env-frontdoor $(BIN_DIR)/agent-run-darwin-arm64 $(BIN_DIR)/agent-run-linux-amd64
