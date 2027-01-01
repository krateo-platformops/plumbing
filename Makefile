# Test targets. `test` runs the fast unit suite; `test-envtest` runs the build-tagged
# functional cache-staleness tests against a real kube-apiserver via controller-runtime/envtest.

SHELL := /usr/bin/env bash

LOCALBIN ?= $(CURDIR)/bin

# The integration suites run `kind create cluster`, which WRITES TO THE DEFAULT KUBECONFIG and
# switches its current-context. On a shared machine that silently repoints every bare kubectl and
# helm command — including other people's, and including ones aimed at a production cluster.
#
# Pointing KUBECONFIG at a scratch file for these targets keeps them out of ~/.kube/config
# entirely: nothing to restore afterwards and no window in which the default means something
# unexpected. The suites themselves are unaffected, because e2e-framework builds each test client
# from `kind get kubeconfig` written to its own temp file rather than from the default.
INTEGRATION_KUBECONFIG ?= $(LOCALBIN)/integration.kubeconfig
SETUP_ENVTEST ?= $(LOCALBIN)/setup-envtest
# Kubebuilder envtest control-plane (kube-apiserver + etcd) version used by the `-tags envtest` tests.
ENVTEST_K8S_VERSION ?= 1.36.0

.PHONY: test
test: ## Run the unit tests (fast; excludes the envtest-tagged functional tests).
	go test ./... -count=1

.PHONY: test-race
test-race: ## Run the unit tests with the race detector.
	go test ./... -race -count=1

$(LOCALBIN):
	mkdir -p $(LOCALBIN)

.PHONY: setup-envtest
setup-envtest: $(SETUP_ENVTEST) ## Install setup-envtest into ./bin.
$(SETUP_ENVTEST): | $(LOCALBIN)
	# Pinned to an exact pseudo-version of the controller-runtime 0.22 line (matches
	# sigs.k8s.io/controller-runtime v0.22.3 in go.mod): commit a19ec76a, which is the release-0.22
	# branch head as of 2026-01-25. Do NOT use @latest: newer setup-envtest (v0.24+) requires go >=
	# 1.26 and fails under this module's go 1.25 toolchain (GOTOOLCHAIN=local). Do NOT use the branch
	# name either: a branch query has to be resolved through the module proxy, and on 2026-11-16 CI
	# resolved @release-0.22 to the ROOT controller-runtime module ("does not contain package
	# .../tools/setup-envtest") for the same commit that resolves correctly here. An exact version
	# needs no branch lookup.
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.0.0-20260125163108-a19ec76a3c5d

# helm4/ is a NESTED MODULE (its own go.mod: helm v4, k8s 0.37, controller-runtime 0.25). The root's
# `./...` does not descend into it, so every root target above silently skips it; these two run it
# explicitly. CI runs exactly these (the `helm4` job in .github/workflows/test.yaml).
.PHONY: helm4-check
helm4-check: ## Build, vet and test the nested module helm4/ (unit tests, race detector).
	cd helm4 && go build ./... && go vet ./... && go test ./... -race -count=1

# The number of TestEnvtest* tests in helm4/. hack/run-envtest.sh requires exactly this many to PASS and
# none to skip, so the step cannot report `ok` for a run in which they did not execute. Change it with
# the tests. (The previous recipe wrote `KUBEBUILDER_ASSETS=... go vet && go test`: the variable
# prefix applied to go vet ONLY, so go test ran without it and every test skipped.)
HELM4_ENVTEST_COUNT ?= 95

.PHONY: helm4-envtest
helm4-envtest: setup-envtest ## Run helm4/'s real-apiserver (envtest) tests, fail-closed.
	@set -euo pipefail; \
	assets="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)"; \
	if [ -z "$$assets" ] || [ ! -d "$$assets" ]; then \
		echo "setup-envtest returned no usable assets directory ('$$assets'): refusing to run tests that would skip" >&2; exit 1; \
	fi; \
	(cd helm4 && go run ../hack/check-envtest-gating.go && go vet -tags envtest ./...); \
	KUBEBUILDER_ASSETS="$$assets" EXPECTED_ENVTEST=$(HELM4_ENVTEST_COUNT) helm4/hack/run-envtest.sh

# helm4/takeover is a module of its own (Helm 3 and Helm 4 in one test, never tagged), so the target above doesn't
# reach it. The same rules: exactly this many tests have to pass, and none may skip.
HELM4_TAKEOVER_ENVTEST_COUNT ?= 4

.PHONY: helm4-takeover-envtest
helm4-takeover-envtest: setup-envtest ## Run helm4/takeover's real-apiserver (envtest) tests, fail-closed.
	@set -euo pipefail; \
	assets="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)"; \
	if [ -z "$$assets" ] || [ ! -d "$$assets" ]; then \
		echo "setup-envtest returned no usable assets directory ('$$assets'): refusing to run tests that would skip" >&2; exit 1; \
	fi; \
	(cd helm4/takeover && go vet -tags envtest ./...); \
	KUBEBUILDER_ASSETS="$$assets" EXPECTED_ENVTEST=$(HELM4_TAKEOVER_ENVTEST_COUNT) helm4/hack/run-envtest.sh takeover

.PHONY: helm4-integration
helm4-integration: ## Run helm4/'s integration tests (real kind cluster, needs Docker).
	@mkdir -p $(LOCALBIN)
	cd helm4 && KUBECONFIG=$(INTEGRATION_KUBECONFIG) go test -tags integration ./engine/ -count=1 -p 1 -timeout 45m

.PHONY: test-envtest
test-envtest: setup-envtest ## Run the envtest (real-apiserver) functional cache-staleness tests.
	# FAIL-CLOSED, in two places. Here: an empty or missing assets directory from setup-envtest (a failed
	# download, a changed output format) stops the target before any test runs. In the tests: every
	# envtest test calls internal/envtestutil.RequireAssets, which t.Fatals instead of skipping, so a
	# skipped package can no longer report `ok` for a run that executed no apiserver test.
	@set -euo pipefail; \
	assets="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)"; \
	if [ -z "$$assets" ] || [ ! -d "$$assets" ]; then \
		echo "setup-envtest returned no usable assets directory ('$$assets'): refusing to run tests that would skip" >&2; exit 1; \
	fi; \
	go run ./hack/check-envtest-gating.go; \
	KUBEBUILDER_ASSETS="$$assets" go test -tags envtest ./... -count=1

.PHONY: test-integration
test-integration: ## Run the integration tests (real kind cluster) — helm reconcile no-churn + self-heal.
	# The ONLY tests that exercise Reconcile end to end against a real apiserver, and therefore the
	# only place the apply-if-changed no-churn guarantees are actually proven: the
	# traceparent/tracestate neutralizations (step 4.5), the Secret stringData fold (4.6), adoption
	# of live children missing from the stored manifest (4.7), and the before/after semantic diff
	# that decides whether a revision is written at all (step 6).
	#
	# They sat behind `-tags integration` with no make target and no CI job, so none of it was
	# protected: an edit deleting step 4.5 as redundant would leave CI green and resume per-minute
	# revision churn in production (plumbing#51, finding 1). Step 4.5 is exactly the kind of code
	# that looks redundant to a reader who has not traced why it exists.
	#
	# The suite provisions its own kind cluster through e2e-framework — findOrInstallKind installs
	# the kind binary if absent — so this needs Docker and nothing else. It does NOT tear the
	# cluster down (see TestMain), which is deliberate for local debugging and harmless on an
	# ephemeral CI runner, but a local run leaves a `helm-test` cluster behind.
	#
	# -p 1 is REQUIRED, not tuning. The two integration packages each create their OWN kind cluster
	# — helm/v3 makes "helm-test", endpoints makes "plumbing-endpoints-test" — and `go test` runs package binaries in
	# PARALLEL by default, so both clusters get built at once. On an 8-CPU/16GB machine that is
	# enough to fail cluster creation outright: measured, a full `./...` run failed in endpoints
	# while endpoints run alone passed in 229s.
	#
	# (An earlier version of this comment said the two packages SHARE one cluster and interfere.
	# They do not — separate clusters, separate names. The fix is the same; the reason is not, and
	# the wrong reason would send the next reader looking for cross-test contamination that cannot
	# happen.)
	#
	# helm/v3 leaves its cluster running at teardown; endpoints destroys its own, which is why its
	# name must be one no developer uses (it was "krateo", and its teardown deleted any local
	# cluster of that name). Both suites pin KUBECONFIG to a scratch file (e2e/kubepin) before
	# creating anything. While both run, that is two clusters' worth of CPU and memory, the real
	# resource floor for this target — see test-integration-clean when a machine is already
	# carrying clusters from other work.
	#
	@mkdir -p $(LOCALBIN)
	KUBECONFIG=$(INTEGRATION_KUBECONFIG) go test -tags integration ./... -count=1 -p 1 -timeout 45m

.PHONY: test-integration-clean
test-integration-clean: ## test-integration, but delete the suites' kind clusters first (slower, resource-safe).
	# The suites deliberately leave their clusters running so a failed run can be inspected and the
	# next run starts faster. On a machine already carrying clusters from other work that becomes
	# the failure mode instead: cluster creation fails and the suite reports a setup error rather
	# than a test result. Measured on a machine holding five clusters on 8 CPUs.
	#
	# This target trades the warm-start saving for a guaranteed-clean slate. Prefer plain
	# test-integration; reach for this one when you see `failed to create cluster`.
	@mkdir -p $(LOCALBIN)
	-KUBECONFIG=$(INTEGRATION_KUBECONFIG) kind delete cluster --name helm-test
	-KUBECONFIG=$(INTEGRATION_KUBECONFIG) kind delete cluster --name plumbing-endpoints-test
	$(MAKE) test-integration

.PHONY: help
help: ## Show this help.
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-16s\033[0m %s\n",$$1,$$2}'
