VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/bograh/chokepoint/internal/cli.Version=$(VERSION)

.PHONY: build test race vet fmt lint check

build:
	go build -ldflags "$(LDFLAGS)" -o bin/chokepoint ./cmd/chokepoint

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

lint:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	go vet ./...

check: lint race build
