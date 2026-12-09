VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test install

build:
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o baton .

test:
	go vet ./...
	go test ./...

# Build, then run setup with your options: make install ARGS="--handle +15555550100 --name Instinct"
install: build
	./baton setup $(ARGS)
