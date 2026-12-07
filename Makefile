# Root Makefile — Go core, protocol, verifier, integration, and golden-path gates.

.PHONY: test test-coordinator test-coordinator-race test-coordinator-billing-race test-coordinator-integration \
        test-gateway test-phase7-verify test-relayblind test-integration test-dist \
        vet vet-coordinator vet-gateway vet-phase7-verify vet-relayblind vet-integration vet-network-harness \
        lint-coordinator \
        golden-lint golden-specs golden-drift golden-affected golden-check \
        build-linux check check-exceptions fmt fmt-check

test: test-coordinator test-gateway test-phase7-verify test-relayblind test-integration

test-coordinator:
	cd phase4-coordinator && go test -timeout 30m ./...

test-coordinator-race:
	cd phase4-coordinator && go test -race -timeout 30m $$(go list ./... | grep -v '/internal/billing$$')

test-coordinator-billing-race:
	cd phase4-coordinator && go test -race -gcflags='modernc.org/...=-d=checkptr=0' -timeout 24m ./internal/billing

test-coordinator-integration:
	cd phase4-coordinator && go test -tags=integration -timeout 10m ./internal/stats/... ./internal/onboarding/... ./internal/rewards/... ./cmd/coordinator/...

lint-coordinator:
	@command -v golangci-lint >/dev/null 2>&1 || { \
		echo "golangci-lint not found; install: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.12.2"; \
		exit 1; \
	}
	cd phase4-coordinator && golangci-lint run --config=.golangci.yml ./...

test-gateway:
	cd phase5-gateway && go test ./...

test-phase7-verify:
	cd phase7-verify && go test -race -count=1 ./...
	cd phase7-verify && go test -race -count=1 -tags=integration -timeout 60s .

test-relayblind:
	cd relayblind && go test -race -count=1 ./...

test-integration:
	cd test/integration && go test -race -count=1 -timeout 10m ./...

vet: vet-coordinator vet-gateway vet-phase7-verify vet-relayblind vet-integration vet-network-harness

vet-coordinator:
	cd phase4-coordinator && go vet ./...

vet-gateway:
	cd phase5-gateway && go vet ./...

vet-phase7-verify:
	cd phase7-verify && go vet ./...

vet-relayblind:
	cd relayblind && go vet ./...

vet-integration:
	cd test/integration && go vet ./...

vet-network-harness:
	cd test/network-harness && go vet ./...

build-linux:
	phase4-coordinator/scripts/build-linux.sh
	phase5-gateway/scripts/build-linux.sh

check-exceptions:
	python3 scripts/check-production-exceptions.py validate
	python3 scripts/check-production-exceptions.py report

check: check-exceptions
	bash phase4-coordinator/dist/test/check_deploy_config_test.sh

test-dist:
	bash phase4-coordinator/dist/test/check_deploy_config_test.sh
	bash phase4-coordinator/dist/test/coordinator_release_tag_guard.test.sh

GO_MODULES := phase4-coordinator phase5-gateway phase7-verify relayblind test/integration test/network-harness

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
