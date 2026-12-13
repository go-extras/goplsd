SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GO ?= go
PYTHON ?= python3
FEASIBILITY_ARTIFACTS ?= .artifacts/feasibility
FEASIBILITY_BACKEND ?=
FEASIBILITY_VERSION ?=
export GO FEASIBILITY_BACKEND FEASIBILITY_VERSION

.PHONY: help tools backend-tools private-backend private-service tool-versions feasibility build test test-race smoke fmt fmt-check lint lint-go lint-qtlint lint-nolintguard mod-check fork-check security check-repo check clean release-package engine-package release-tests

help:
	@printf '%s\n' \
	  'make check         Check repository policy, formatting, lint, modules, tests, and CLI smoke' \
	  'make tools         Install the pinned development tools into .tools/' \
	  'make backend-tools Install the pinned stock gopls feasibility backend' \
	  'make private-backend Build and qualify the pinned private service backend' \
	  'make private-service Exercise the real private shared-service release gate' \
	  'make release-package Build a verifiable unsigned native bundle (RELEASE_VERSION and RELEASE_BACKEND required)' \
	  'make engine-package  Build an unsigned standalone engine candidate (RELEASE_VERSION required)' \
	  'make release-tests Check archive safety and release acceptance rejection cases' \
	  'make tool-versions Show the configured Go tool pins' \
	  'make feasibility   Run the real-worktree stock-gopls experiment three times' \
	  'make build         Build bin/goplsd (bin/goplsd.exe on Windows)' \
	  'make test          Run Go unit tests' \
	  'make test-race     Run the internal package tests with the race detector' \
	  'make smoke         Build and exercise the native CLI contract' \
	  'make fmt           Apply gofmt and gci formatting' \
	  'make fmt-check     Report formatting differences without writing files' \
	  'make fork-check    Check that go.mod uses tagged gopls and x/tools from the fork' \
	  'make lint          Run golangci-lint, qtlint, and nolintguard' \
	  'make mod-check     Require go.mod/go.sum to be tidy without writing them' \
	  'make security      Check reachable known Go vulnerabilities' \
	  'make check-repo    Check repository documentation, policy, and skill structure'

tools:
	$(PYTHON) scripts/policy.py install
	$(PYTHON) scripts/tools.py install

backend-tools:
	$(PYTHON) scripts/tools.py install gopls

private-backend:
	$(PYTHON) scripts/build-backend.py --output ".tools/private-gopls/gopls$$('$(GO)' env GOEXE)"

private-service: private-backend
	GOPLSD_TEST_PRIVATE_GOPLS="$$($(PYTHON) -c 'import pathlib, sys; print(pathlib.Path(sys.argv[1]).resolve())' ".tools/private-gopls/gopls$$('$(GO)' env GOEXE)")" \
	GOPLSD_REQUIRE_PRIVATE_IPC=1 GOPROXY=off GOSUMDB=off \
	GO="$$($(PYTHON) -c 'import pathlib, shutil, sys; path = shutil.which(sys.argv[1]); assert path, "Go executable not found"; print(pathlib.Path(path).resolve())' '$(GO)')" \
	"$(GO)" test -v -count=2 -timeout=10m ./internal/backend ./internal/localipc ./internal/project ./internal/keeper ./internal/supervisor ./internal/service ./internal/cli ./internal/parity

feasibility:
	@backend="$${FEASIBILITY_BACKEND}"; \
	  version="$${FEASIBILITY_VERSION}"; \
	  if [[ -z "$$backend" ]]; then backend="$$($(PYTHON) scripts/tools.py path gopls)"; fi; \
	  if [[ -z "$$version" ]]; then version="$$($(PYTHON) scripts/tools.py pin gopls)"; fi; \
	  sdk="$$('$(GO)' env GOROOT)"; \
	  PATH="$$sdk/bin:$$PATH" GOROOT="$$sdk" \
	  GOPLSD_TEST_GOPLS="$$backend" \
	  GOPLSD_TEST_GOPLS_VERSION="$$version" \
	  GOPLSD_TEST_ARTIFACTS="$(abspath $(FEASIBILITY_ARTIFACTS))" \
	  GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local \
	  "$(GO)" test -v -count=3 -timeout=10m -run '^TestStockGoplsWorktrees$$' ./internal/feasibility

tool-versions:
	$(PYTHON) scripts/tools.py versions

build test smoke mod-check:
	bash scripts/check-go.sh $@

test-race:
	bash scripts/check-go.sh race

fmt:
	$(PYTHON) scripts/tools.py run golangci-lint fmt

fmt-check:
	$(PYTHON) scripts/tools.py run golangci-lint fmt --diff

lint: lint-go lint-qtlint lint-nolintguard

lint-go:
	$(PYTHON) scripts/tools.py run golangci-lint run ./...

lint-qtlint:
	$(PYTHON) scripts/tools.py run qtlint -require-qt-c-receiver -require-data-rows -require-testing-run ./...

lint-nolintguard:
	@analyzer="$$($(PYTHON) scripts/tools.py path nolintguard)"; \
	  "$(GO)" vet -vettool="$$analyzer" -require-justification ./...

fork-check:
	$(PYTHON) scripts/check_gopls_fork.py

security:
	$(PYTHON) scripts/tools.py run govulncheck ./...

check-repo:
	$(PYTHON) scripts/policy.py check
	$(PYTHON) scripts/policy.py test

# Keep the complete local gate non-mutating and sequential, including under -j.
check:
	$(MAKE) check-repo
	$(MAKE) fmt-check
	$(MAKE) lint
	$(MAKE) mod-check
	$(MAKE) fork-check
	$(MAKE) test
	$(MAKE) smoke

clean:
	rm -rf bin dist

# These targets create local candidates only. Publication is a separate owner action.
release-package:
	$(PYTHON) scripts/release.py build --version "$(RELEASE_VERSION)" --backend "$(RELEASE_BACKEND)" $(if $(RELEASE_BACKEND_REBUILD),--backend-rebuild "$(RELEASE_BACKEND_REBUILD)",)

engine-package:
	$(PYTHON) scripts/release.py build --version "$(RELEASE_VERSION)" --engine

release-tests:
	$(PYTHON) -m unittest discover -s scripts -p test_release.py
