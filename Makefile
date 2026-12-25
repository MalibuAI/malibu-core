# Root Makefile — Go core, protocol, verifier, integration, and golden-path gates.

.PHONY: test test-coordinator test-coordinator-race test-coordinator-billing-race test-coordinator-integration \
        test-gateway test-verify test-relayblind test-ss58 test-integration test-dist test-dist-nginx test-catalog-lane test-catalog-lane-e2e \
        vet vet-coordinator vet-gateway vet-verify vet-relayblind vet-ss58 vet-integration vet-network-harness \
        lint-coordinator \
        golden-lint golden-specs golden-drift golden-affected golden-check \
        build-linux check check-exceptions fmt fmt-check \
        model-registry-check model-registry-generate model-registry-probe

test: test-coordinator test-gateway test-verify test-relayblind test-ss58 test-integration

test-coordinator:
	cd coordinator && go test -timeout 30m ./...

test-coordinator-race:
	cd coordinator && go test -race -timeout 30m $$(go list ./... | grep -v '/internal/billing$$')

test-coordinator-billing-race:
	cd coordinator && go test -race -gcflags='modernc.org/...=-d=checkptr=0' -timeout 24m ./internal/billing

test-coordinator-integration:
	cd coordinator && go test -tags=integration -timeout 10m ./internal/stats/... ./internal/onboarding/... ./internal/rewards/... ./cmd/coordinator/...

lint-coordinator:
	@command -v golangci-lint >/dev/null 2>&1 || { \
		echo "golangci-lint not found; install: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.12.2"; \
		exit 1; \
	}
	cd coordinator && golangci-lint run --config=.golangci.yml ./...

test-gateway:
	cd ehbp && go test -race -count=1 ./...
	cd gateway && go test ./...
	cd gateway && go test -race -count=1 -run 'OfflineReplay|RoutedOfflineReplay|AmbiguousAdmit|OfflineSealed' ./internal/router

test-verify:
	cd verify && go test -race -count=1 ./...
	cd verify && go test -race -count=1 -tags=integration -timeout 60s .

test-relayblind:
	cd relayblind && go test -race -count=1 ./...

test-ss58:
	cd ss58 && go test -race -count=1 ./...

test-integration:
	cd test/integration && go test -race -count=1 -timeout 10m ./...

vet: vet-coordinator vet-gateway vet-verify vet-relayblind vet-ss58 vet-integration vet-network-harness

vet-coordinator:
	cd coordinator && go vet ./...

vet-gateway:
	cd ehbp && go vet ./...
	cd gateway && go vet ./...

vet-verify:
	cd verify && go vet ./...

vet-relayblind:
	cd relayblind && go vet ./...

vet-ss58:
	cd ss58 && go vet ./...

vet-integration:
	cd test/integration && go vet ./...

vet-network-harness:
	cd test/network-harness && go vet ./...

build-linux:
	coordinator/scripts/build-linux.sh
	gateway/scripts/build-linux.sh

check-exceptions:
	python3 scripts/check-production-exceptions.py validate
	python3 scripts/check-production-exceptions.py report

check: check-exceptions
	bash coordinator/dist/test/check_deploy_config_test.sh

test-dist:
	bash coordinator/dist/test/check_deploy_config_test.sh
	bash coordinator/dist/test/coordinator_release_tag_guard.test.sh
	$(MAKE) test-dist-nginx

# Coordinator nginx layout, deploy and rollback guards. check_nginx_stats_test.sh
# runs its static guards always and its nginx behavior checks when docker is
# available (CI: the coordinator-dist job).
test-dist-nginx:
	bash coordinator/dist/test/check_nginx_stats_test.sh
	bash coordinator/dist/test/check_nginx_referral_routes_test.sh
	bash coordinator/dist/test/check_nginx_admin_access_test.sh
	bash coordinator/dist/test/check_nginx_provider_source_limits_test.sh
	bash coordinator/dist/test/coordinator_deploy_recovery.test.sh
	bash coordinator/dist/test/deploy_retire_confd_snippets.test.sh
	bash coordinator/dist/test/check_deploy_static_feed_access.test.sh

# Catalog-content release lane (scripts/catalog-content-release.sh) and the
# shared activation/lease and one-writer guard libraries it runs on. Hermetic:
# no coordinator host, no root (fake ssh + a Python flock shim).
test-catalog-lane:
	bash -n scripts/catalog-content-release.sh
	bash -n scripts/lib/autotune-activate.sh
	bash -n scripts/lib/catalog-canary-token.sh
	bash -n scripts/lib/catalog-window-override.sh
	bash -n scripts/lib/coordinator-config-guard.sh
	bash -n scripts/renew-autotune-static-feed.sh
	bash -n scripts/resign-autotune-static.sh
	bash -n scripts/publish-native-mtp-revocations.sh
	python3 scripts/catalog-pricing-preflight.py
	PYTHONDONTWRITEBYTECODE=1 python3 -m unittest -v \
		scripts.tests.test_autotune_window \
		scripts.tests.test_pearl_autotune_deploy_lock \
		scripts.tests.test_catalog_canary_feed_cache_hold \
		scripts.tests.test_coordinator_config_guard \
		scripts.tests.test_catalog_pricing_preflight \
		scripts.tests.test_catalog_release_split_repo \
		scripts.tests.test_catalog_content_gate \
		scripts.tests.test_catalog_compare_live \
		scripts.tests.test_catalog_pricing_lane \
		scripts.tests.test_renew_served_feed_check \
		scripts.tests.test_check_bound_release_pins \
		scripts.tests.test_mlx_admission_gate \
		scripts.tests.test_uncensored_weight_separation
	bash scripts/test-autotune-activate.sh
	bash scripts/test-renew-autotune-static-feed.sh

# The lane end to end against a fake Pearl (ssh/systemd/curl stubs) and the
# pricing recovery helper's dist test. Slower; CI runs it as its own job.
test-catalog-lane-e2e:
	bash scripts/test-catalog-content-release.sh
	bash coordinator/dist/test/coordinator_pricing_recover.test.sh

GO_MODULES := ehbp coordinator gateway verify relayblind ss58 test/integration test/network-harness

fmt:
	gofmt -w $(GO_MODULES)

fmt-check:
	@unformatted="$$(gofmt -l $(GO_MODULES))"; \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt would rewrite (run: make fmt):"; echo "$$unformatted"; exit 1; \
	fi

# Golden user-path locks (ADR-001..004): unbypassable lint, formal state-machine
# verification + broken-config proofs, drift lock, and path-mapped E2E/fuzz suite.
golden-lint:
	python3 scripts/golden/lint_guards.py
	PYTHONDONTWRITEBYTECODE=1 python3 -m unittest -v scripts.tests.test_golden_guards

golden-specs:
	python3 scripts/golden/verify_specs.py

golden-drift:
	python3 scripts/golden/check_drift_lock.py

golden-affected:
	python3 scripts/golden/run_affected.py

golden-check: golden-lint golden-specs golden-drift
	python3 scripts/golden/run_affected.py --all

# Canonical model registry (catalog/models/**/*.toml -> catalog/dist).
MODEL_REGISTRY_API_BASE ?= https://api.malibu.tech/v1

model-registry-check:
	cd gateway && go run ./cmd/model-verify -root ..

model-registry-generate:
	cd gateway && go run ./cmd/model-verify -root .. -write

# Live capability probes; reads MALIBU_API_KEY from the environment.
model-registry-probe:
	cd gateway && go run ./cmd/model-verify -root .. -live -api-base $(MODEL_REGISTRY_API_BASE) -models "$(MODELS)"
