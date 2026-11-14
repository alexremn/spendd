# Everything runs in Docker; no host Go toolchain is needed.
GO_IMAGE    ?= golang:1.27.4
STATICCHECK ?= honnef.co/go/tools/cmd/staticcheck@v0.8.2
PKG         ?= ./...
FILES       ?= .
FUZZTIME    ?= 30s
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
HOST_OS     := $(shell uname -s | tr '[:upper:]' '[:lower:]')
HOST_ARCH   := $(shell uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')

DOCKER := docker run --rm \
	-v "$(CURDIR)":/src -w /src \
	-v spendd-gomod:/go/pkg/mod \
	-v spendd-gocache:/root/.cache/go-build \
	-e GOFLAGS=-buildvcs=false \
	$(GO_IMAGE)

.PHONY: build test cover fmt fmt-check vet lint check golden-update tidy demo fuzz

build: ## cross-compile a static binary for this host into bin/spendd
	$(DOCKER) env CGO_ENABLED=0 GOOS=$(HOST_OS) GOARCH=$(HOST_ARCH) \
		go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/spendd ./cmd/spendd

test: ## unit + golden tests with the race detector
	$(DOCKER) go test -race -count=1 $(PKG)

cover: ## total statement coverage
	$(DOCKER) sh -c 'go test -count=1 -coverprofile=coverage.out ./... >/dev/null && go tool cover -func=coverage.out | tail -1'

fmt: ## format; FILES="a.go dir/" limits it to your own files
	$(DOCKER) gofmt -w $(FILES)

fmt-check:
	$(DOCKER) sh -c 'out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi'

vet:
	$(DOCKER) go vet ./...

lint:
	$(DOCKER) go run $(STATICCHECK) ./...

check: fmt-check vet lint test ## the gate: run before every commit

golden-update: ## regenerate golden files after an intended output change
	$(DOCKER) go test -count=1 ./internal/cli -run Golden -update

fuzz: ## fuzz the OTLP decoders; not part of check (FUZZTIME=30s per target)
	$(DOCKER) go test ./internal/source -run '^$$' -fuzz FuzzAddJSON -fuzztime $(FUZZTIME)
	$(DOCKER) go test ./internal/source -run '^$$' -fuzz FuzzAddProto -fuzztime $(FUZZTIME)

tidy:
	$(DOCKER) go mod tidy

demo: ## the 2-minute demo on fixture data
	$(DOCKER) sh scripts/demo.sh
