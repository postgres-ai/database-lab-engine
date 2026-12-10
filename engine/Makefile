.DEFAULT_GOAL = all

SERVER_BINARY = dblab-server
RUN_CI_BINARY = run-ci
CLI_BINARY = dblab
RDS_REFRESH_BINARY = rds-refresh
JOE_BINARY = joe
GOARCH ?= amd64
GOLANGCI_LINT_VERSION = v2.14.0

PWD= $(shell pwd)

COMMIT?=$(shell git rev-parse HEAD)
BUILD_TIME?=$(shell date -u '+%Y%m%d-%H%M')
VERSION=$(shell git describe --tags --match "v*" 2>/dev/null || echo "${COMMIT}")

# Symlink into GOPATH
BUILD_DIR=${GOPATH}/${SERVER_BINARY}

# Setup the -ldflags option for go build here, interpolate the variable values
LDFLAGS = -ldflags "-s -w \
	-X gitlab.com/postgres-ai/database-lab/v3/version.version=${VERSION} \
	-X gitlab.com/postgres-ai/database-lab/v3/version.buildTime=${BUILD_TIME}"

# Go tooling command aliases
GOBUILD = GO111MODULE=on CGO_ENABLED=0 GOARCH=${GOARCH} go build ${LDFLAGS}
GOTEST = GO111MODULE=on go test -race

CLIENT_PLATFORMS=darwin linux freebsd windows
ARCHITECTURES=amd64 arm64

help: ## Display the help message
	@echo "Please use \`make <target>\` where <target> is one of:"
	@grep '^[a-zA-Z]' $(MAKEFILE_LIST) | \
		awk -F ':.*?## ' 'NF==2 {printf "  %-22s%s\n", $$1, $$2}'

all: clean build ## Build all binary components of the project

install-lint: ## Install the linter to $GOPATH/bin which is expected to be in $PATH
	curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/$(GOLANGCI_LINT_VERSION)/install.sh | sh -s -- -b $$(go env GOPATH)/bin $(GOLANGCI_LINT_VERSION)

run-lint: ## Run linters
	golangci-lint run
	golangci-lint fmt --diff

lint: install-lint run-lint ## Install and run linters

build: ## Build binary files of all Database Lab components (Engine, CI Checker, CLI, RDS Refresh)
	${GOBUILD} -o bin/${SERVER_BINARY} ./cmd/database-lab/main.go
	${GOBUILD} -o bin/${RUN_CI_BINARY} ./cmd/runci/main.go
	${GOBUILD} -o bin/${CLI_BINARY} ./cmd/cli/main.go
	${GOBUILD} -o bin/${RDS_REFRESH_BINARY} ./cmd/rds-refresh/main.go

build-debug: ## Build the Database Lab Server binary for debugging
	${GOBUILD} -ldflags "-X gitlab.com/postgres-ai/database-lab/v3/version.version=${VERSION} \
	-X gitlab.com/postgres-ai/database-lab/v3/version.buildTime=${BUILD_TIME}" \
	-gcflags="all=-N -l" -o bin/${SERVER_BINARY}-debug ./cmd/database-lab/main.go

build-ci-checker: ## Build the Database Lab CI Checker binary
	${GOBUILD} -o bin/${RUN_CI_BINARY} ./cmd/runci/main.go

build-rds-refresh: ## Build the RDS Refresh binary
	${GOBUILD} -o bin/${RDS_REFRESH_BINARY} ./cmd/rds-refresh/main.go

build-zfscmd-test: ## Build the real-ZFS client test binary the e2e runners execute against a scratch pool
	CGO_ENABLED=0 go test -c -tags=integration -o bin/zfscmd.test ./internal/zfscmd

build-joe: ## Build the Joe Bot binary
	${GOBUILD} -o bin/${JOE_BINARY} ./joe/cmd/joe/main.go

build-client: ## Build Database Lab CLI binaries for all supported operating systems and platforms
	$(foreach GOOS, $(CLIENT_PLATFORMS),\
		$(foreach GOARCH, $(ARCHITECTURES), \
		$(shell \
			export GOOS=$(GOOS); \
			export GOARCH=$(GOARCH); \
			${GOBUILD} -o bin/cli/$(CLI_BINARY)-$(GOOS)-$(GOARCH) ./cmd/cli/main.go)))

build-image: ## Build Docker image with the locally compiled DLE binary
	docker build -t dblab_server:local  -f Dockerfile.dblab-server .

build-dle: build build-image ## Build Database Lab Engine binary and Docker image

test: ## Run unit tests
	${GOTEST} ./...

test-coverage: ## Run unit tests with coverage report
	${GOTEST} -coverprofile=coverage.out ./...
	@go tool cover -func=coverage.out

test-ci-integration: ## Run integration tests
	# -v so that a skipped test is visible in the job trace. Without it a suite that skipped itself
	# entirely - an unreachable image, a daemon that does not share the filesystem - is
	# indistinguishable from one that ran and passed.
	GO111MODULE=on go test -race -v -tags=integration ./...

fmt: ## Format code
	go fmt $$(go list ./... | grep -v /vendor/)

clean: ## Remove compiled binaries from the local bin/ directory
	rm -f bin/*

run-dle: build-dle
	docker run \
	--rm \
	--volume /tmp:/tmp \
	--volume /var/run/docker.sock:/var/run/docker.sock \
	--volume /var/lib/dblab:/var/lib/dblab/:rshared \
	--volume /sys/kernel/debug:/sys/kernel/debug:rw \
	--volume /lib/modules:/lib/modules:ro \
    --volume $(PWD)/configs:/home/dblab/configs:ro \
    --volume $(PWD)/meta:/home/dblab/meta \
	--volume /proc:/host_proc:ro \
	-p "2345:2345" \
	dblab_server:local

.PHONY: help all build test test-coverage run-lint install-lint lint fmt clean build-image build-dle build-ci-checker build-client build-rds-refresh run-dle
