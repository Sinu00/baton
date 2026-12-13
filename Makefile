VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test install

build:
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o baton .

test:
	go vet ./...
	go test ./...

# Build, then run setup (it asks which chat is your agent). Options go in ARGS: make install ARGS="--name Instinct"
install: build
	./baton setup $(ARGS)
