# Copyright 2022 The configurer Authors. All rights reserved.
# Use of this source code is governed by a MIT
# license that can be found in the LICENSE file.

###
# Params.
###

PROJECT_NAME := "configurer"
BIN_NAME := $(PROJECT_NAME)
BIN_DIR := bin
BIN_PATH := $(BIN_DIR)/$(BIN_NAME)

HAS_GODOC := $(shell command -v godoc;)
HAS_GORELEASER := $(shell command -v goreleaser;)

GORELEASER_VERSION := v2.4.8
COVERAGE_PROFILE ?= coverage.out

default: ci

.NOTPARALLEL:

###
# Entries.
###

build:
	@go build -o $(BIN_PATH) && echo "Build OK"

build-debug:
	@go build -gcflags="all=-N -l" -o $(BIN_PATH) && echo "Build OK"

ci: lint test coverage
ci-integration: lint test-integration coverage

coverage:
	@report=$$(go tool cover -func="$(COVERAGE_PROFILE)") && \
	printf '%s\n' "$$report" && \
	printf '%s\n' "$$report" | awk '$$1 == "total:" && $$3 + 0 >= 90 { passed = 1 } END { if (!passed) { print "Statement coverage must reach 90%"; exit 1 } }'

doc:
ifndef HAS_GODOC
	@echo "Could not find godoc, installing it"
	@go install golang.org/x/tools/cmd/godoc@latest
endif
	@echo "Open http://localhost:6060/pkg/github.com/thalesfsp/configurer/ in your browser\n"
	@godoc -http :6060

lint:
	@golangci-lint config verify -c .golangci.yml
	@golangci-lint run --timeout 10m -v -c .golangci.yml && echo "Lint OK"

release-local:
ifndef HAS_GORELEASER
	@echo "Could not find goreleaser, installing it"
	@go install github.com/goreleaser/goreleaser@$(GORELEASER_VERSION)
endif
	@goreleaser build --clean --snapshot && echo "Local release OK"

test:
	@VENDOR_ENVIRONMENT="testing" go test -timeout 180s -short -v -race -cover \
	-coverprofile="$(COVERAGE_PROFILE)" ./... && echo "Test OK"

test-integration:
	@VENDOR_ENVIRONMENT="testing-integration" go test -timeout 120s -v -race \
	-cover -coverprofile="$(COVERAGE_PROFILE)" ./... && echo "Integration test OK"

.PHONY: default build build-debug ci ci-integration coverage doc lint release-local test test-integration
