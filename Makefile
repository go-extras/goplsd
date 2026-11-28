SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GO ?= go
PYTHON ?= python3
export GO

.PHONY: help tools tool-versions build test test-race smoke fmt fmt-check lint lint-go lint-qtlint lint-nolintguard mod-check security check-repo check clean

help:
	@printf '%s\n' \
	  'make check         Check repository policy, formatting, lint, modules, tests, and CLI smoke' \
	  'make tools         Install the pinned development tools into .tools/' \
	  'make tool-versions Show the configured Go analyzer pins' \
	  'make build         Build bin/goplsd (bin/goplsd.exe on Windows)' \
	  'make test          Run Go unit tests' \
	  'make test-race     Run the internal package tests with the race detector' \
	  'make smoke         Build and exercise the native CLI contract' \
	  'make fmt           Apply gofmt and gci formatting' \
	  'make fmt-check     Report formatting differences without writing files' \
	  'make lint          Run golangci-lint, qtlint, and nolintguard' \
	  'make mod-check     Require go.mod/go.sum to be tidy without writing them' \
	  'make security      Check reachable known Go vulnerabilities' \
	  'make check-repo    Check repository documentation, policy, and skill structure'

tools:
	$(PYTHON) scripts/policy.py install
	$(PYTHON) scripts/tools.py install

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
	$(MAKE) test
	$(MAKE) smoke

clean:
	rm -rf bin dist
