VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS  = -s -w -X main.version=$(VERSION)

.PHONY: build install test vet lint run-http clean

build:
	go build -ldflags '$(LDFLAGS)' -o bin/rex-mcp ./cmd/rex-mcp

install:
	go install -ldflags '$(LDFLAGS)' ./cmd/rex-mcp

test:
	go test ./...

vet:
	go vet ./...

run-http: build
	./bin/rex-mcp -http 127.0.0.1:8765 -log-level info

clean:
	rm -rf bin dist
