.PHONY: help build test lint check

BINARY ?= bin/quark-migrator

help:
	@echo "make build   build static $(BINARY) (CGO_ENABLED=0)"
	@echo "make test    run unit tests"
	@echo "make lint    run golangci-lint"
	@echo "make check   run lint and test"

build:
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/quark-migrator

test:
	go test -race ./...

lint:
	golangci-lint run ./...

check: lint test
