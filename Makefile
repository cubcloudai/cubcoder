BINARY  := cubcoder
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"
GOFILES := $(shell find . -name '*.go')

.PHONY: build vet test cross dist install clean

## build: compile for the host platform
build:
	$(GOBUILD) -o $(BINARY) .

## vet: static checks
vet:
	go vet ./...

## test: run tests
test:
	go test ./...

## cross: build binaries for common targets into dist/
cross: dist/$(BINARY)-linux-amd64 dist/$(BINARY)-linux-arm64 dist/$(BINARY)-darwin-arm64 dist/$(BINARY)-darwin-amd64

dist/$(BINARY)-linux-amd64: $(GOFILES)
	GOOS=linux GOARCH=amd64 $(GOBUILD) -o $@ .
dist/$(BINARY)-linux-arm64: $(GOFILES)
	GOOS=linux GOARCH=arm64 $(GOBUILD) -o $@ .
dist/$(BINARY)-darwin-arm64: $(GOFILES)
	GOOS=darwin GOARCH=arm64 $(GOBUILD) -o $@ .
dist/$(BINARY)-darwin-amd64: $(GOFILES)
	GOOS=darwin GOARCH=amd64 $(GOBUILD) -o $@ .

## dist: the binary client VMs run (linux/amd64)
dist: dist/$(BINARY)-linux-amd64

## install: build and install to /usr/local/bin (needs sudo)
install: build
	install -m 0755 $(BINARY) /usr/local/bin/$(BINARY)

## clean: remove build artifacts
clean:
	rm -f $(BINARY)
	rm -rf dist
