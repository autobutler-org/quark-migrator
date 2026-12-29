.PHONY: help build test test-integration lint check

BINARY ?= bin/quark-migrator

help:
	@echo "make build             build static $(BINARY) (CGO_ENABLED=0)"
	@echo "make test              run unit tests"
	@echo "make test-integration  run live Quark integration tests (requires QUARK_INTEGRATION_HOST and QUARK_INTEGRATION_TOKEN)"
	@echo "make lint              run golangci-lint"
	@echo "make check             run lint and test"

build:
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/quark-migrator

test:
	go test -race ./...

test-integration:
	go test -v -run Integration ./...

lint:
	golangci-lint run ./...

check: lint test
