BIN_DIR := bin
BINARY := $(BIN_DIR)/airsonos
PKG := ./cmd/airsonos
GO := CGO_ENABLED=0 go
DOCKER_IMAGE ?= airsonos:local

.PHONY: build build-linux-arm64 build-linux-amd64 build-linux build-darwin-arm64 build-all test vet fmt fmt-check tidy check clean docker docker-build help

build:
	@mkdir -p $(BIN_DIR)
	$(GO) build -o $(BINARY) $(PKG)

build-linux-arm64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o $(BIN_DIR)/airsonos-linux-arm64 $(PKG)

build-linux-amd64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o $(BIN_DIR)/airsonos-linux-amd64 $(PKG)

build-linux: build-linux-arm64 build-linux-amd64

build-darwin-arm64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o $(BIN_DIR)/airsonos-darwin-arm64 $(PKG)

build-all: build build-linux build-darwin-arm64

test:
	CGO_ENABLED=1 go test -race -count=1 ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

fmt-check:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

tidy:
	$(GO) mod tidy

check: fmt-check vet test

clean:
	rm -rf $(BIN_DIR)

docker: docker-build

docker-build:
	docker build -t $(DOCKER_IMAGE) .

help:
	@echo "Targets:"
	@echo "  build              Build native binary ($(BINARY))"
	@echo "  build-linux-arm64  Cross-compile Linux arm64 binary"
	@echo "  build-linux-amd64  Cross-compile Linux amd64 binary"
	@echo "  build-linux        Cross-compile all Linux binaries"
	@echo "  build-darwin-arm64 Cross-compile macOS arm64 binary"
	@echo "  build-all          Build native, Linux, and macOS arm64 binaries"
	@echo "  test               Run full Go test suite with race detector"
	@echo "  vet                Run go vet across all packages"
	@echo "  fmt                Format Go files with gofmt"
	@echo "  fmt-check          Fail if any Go files are unformatted"
	@echo "  tidy               Run go mod tidy"
	@echo "  check              Run fmt-check, vet, and test"
	@echo "  clean              Remove $(BIN_DIR)/ build outputs"
	@echo "  docker             Alias for docker-build"
	@echo "  docker-build       Build Docker image ($(DOCKER_IMAGE))"
	@echo "  help               Show this help message"
