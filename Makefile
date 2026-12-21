# Define variables for the application
APP_NAME = llama-swap
BUILD_DIR = build

# Get closest tag or if that fails (no git repo or no tags) then devel
GIT_VERSION := $(shell git describe --abbrev=6 --tags 2>/dev/null || echo devel)
# Get the current Git hash
ifneq ($(wildcard .git),)
    GIT_HASH := $(shell git rev-parse --short HEAD)
    ifneq ($(shell git status --porcelain),)
        # There are untracked changes
        GIT_HASH := $(GIT_HASH)+
    endif
else
    # outside a git checkout (e.g. a release tarball) use the hash git archive
    # wrote into .git-commit, unless it is still the $Format placeholder
    GIT_HASH := $(shell grep -v Format .git-commit 2>/dev/null | cut -c1-7)
endif

# Capture the current build date in RFC3339 format
BUILD_DATE := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")

# Target platform for the `native`, `wol-proxy` and `kubeswap` targets.
# Override on the command line to cross compile: make GOOS=linux GOARCH=arm64
GOOS ?= $(shell go env GOOS 2>/dev/null || echo linux)
GOARCH ?= $(shell go env GOARCH 2>/dev/null || echo amd64)
ifeq ($(GOOS),windows)
EXE = .exe
else
EXE =
endif

LDFLAGS = -X main.commit=${GIT_HASH} -X main.version=${GIT_VERSION} -X main.date=${BUILD_DATE}

# Default target: build llama-swap for the platform running make
native: $(BUILD_DIR) ui src
	@echo "Building $(APP_NAME) for $(GOOS)-$(GOARCH)..."
	GOOS=$(GOOS) GOARCH=$(GOARCH) go build -tags embed_ui,embed_src -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-$(GOOS)-$(GOARCH)$(EXE)

# Build binaries for every platform this Makefile supports (see the per OS
# groups below) plus the test responder
all: mac linux windows freebsd simple-responder

# Clean build directory
clean:
	rm -rf $(BUILD_DIR)

# use cached test results while developing
test-dev:
	go test -short ./...
	staticcheck ./... || true

test:
	go test -short -count=1 ./internal/... ./docs/... ./docbot/...

# for CI - full test (takes longer)
test-all:
	go test -race -count=1 . ./internal/... ./docs/... ./docbot/...

# Test suites for the cmd utilities (kubeswap, vllm-wrapper). Kept
# separate from test-all: those packages are unix-only (vllm-wrapper
# signals the serve proxy with syscall.Kill), so they must not be part
# of the target the Windows CI runs.
test-cmd:
	go test -race -count=1 ./cmd/kubeswap ./cmd/vllm-wrapper

# Windows CI only. Runs the packages that carry Windows-specific code
# (internal/config load, internal/hw detection, internal/perf PDH and
# D3DKMT metrics, internal/process runtime and tree cleanup) plus their
# windows-tagged test suites. Everything else is platform independent or
# POSIX-only and already covered by the Linux CI (make test-all), so it
# is not duplicated here.
test-windows:
	go test -race -count=1 ./internal/config ./internal/hw ./internal/perf ./internal/process
	# Server level shutdown of real subprocesses (taskkill tree kill) is
	# Windows specific behaviour; run only that suite instead of all of
	# internal/server.
	go test -race -count=1 -run '^TestServer_CapacityProcessLifecycle$$' ./internal/server

# Lint and render the kubeswap Helm chart (requires helm on PATH).
# Renders every supported config shape (stock defaults, structured with
# each matrix builder, an existing ConfigMap) and asserts that the
# chart's own contradictory-input guards still fail rendering.
test-chart:
	helm lint cmd/kubeswap/chart
	@helm template llama-swap cmd/kubeswap/chart -n llama-swap > /dev/null \
		&& echo "chart: default (inline demo) render OK"
	@for f in cmd/kubeswap/chart/test-values/*.yaml; do \
		if ! helm template llama-swap cmd/kubeswap/chart -n llama-swap -f $$f > /dev/null; then \
			echo "chart: render FAILED: $$f"; exit 1; \
		fi; \
		echo "chart: render OK: $$f"; \
	done
	@for f in cmd/kubeswap/chart/test-values-invalid/*.yaml; do \
		if helm template llama-swap cmd/kubeswap/chart -n llama-swap -f $$f > /dev/null 2>&1; then \
			echo "chart: $$f was expected to fail rendering"; exit 1; \
		else \
			echo "chart: correctly rejected: $$f"; \
		fi; \
	done

# Stamp file so the install re-runs whenever the dependencies change. The
# ui/node_modules directory itself can't be the target because make treats an
# existing directory as up to date. The stamp lives inside node_modules so
# deleting node_modules also forces a reinstall.
UI_DEPS_STAMP = ui/node_modules/.stamp

$(UI_DEPS_STAMP): ui/package.json ui/package-lock.json
	cd ui && npm ci
	touch $@

# build the UI into internal/server/ui_dist; the `embed_ui` build tag embeds
# this output into the binary (see internal/server/embed.go)
ui: $(UI_DEPS_STAMP)
	cd ui && npm run build

# copy the Go and TypeScript source, without tests, into
# internal/mcptools/sourcecode/_src; the `embed_src` build tag embeds it for
# the Help agent's code__* tools (see internal/mcptools/sourcecode/embed.go)
SRC_DIR = internal/mcptools/sourcecode/_src
src:
	rm -rf $(SRC_DIR)
	mkdir -p $(SRC_DIR)
	@# outside a git checkout (e.g. a release tarball) find the same files
	if [ -e .git ]; then \
		git ls-files -z --cached --others --exclude-standard -- '*.go' 'ui/*.ts' 'ui/*.svelte' \
			':(exclude)*_test.go' ':(exclude)*.test.ts'; \
	else \
		find . -name node_modules -prune -o -path ./$(SRC_DIR) -prune -o -type f \
			\( \( -name '*.go' ! -name '*_test.go' \) -o \( -path './ui/*' \
			\( \( -name '*.ts' ! -name '*.test.ts' \) -o -name '*.svelte' \) \) \) -print0; \
	fi | tar -cf - --null -T - | tar -xf - -C $(SRC_DIR)

# One target per GOOS/GOARCH pair. CGO is off so these cross compile on any
# host, same as the release builds in .goreleaser.yaml. Intel Mac binaries are
# not built here; GoReleaser publishes them.
darwin-arm64: $(BUILD_DIR) ui src
	@echo "Building Darwin ARM64 binary..."
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -tags embed_ui,embed_src -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-darwin-arm64

linux-amd64: $(BUILD_DIR) ui src
	@echo "Building Linux AMD64 binary..."
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -tags embed_ui,embed_src -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-linux-amd64

linux-arm64: $(BUILD_DIR) ui src
	@echo "Building Linux ARM64 binary..."
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags embed_ui,embed_src -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-linux-arm64

windows-amd64: $(BUILD_DIR) ui src
	@echo "Building Windows AMD64 binary..."
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -tags embed_ui,embed_src -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-windows-amd64.exe

freebsd-amd64: $(BUILD_DIR) ui src
	@echo "Building FreeBSD AMD64 binary..."
	CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -tags embed_ui,embed_src -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME)-freebsd-amd64

# Per OS groups: the architectures built from this Makefile
mac: darwin-arm64
linux: linux-arm64 linux-amd64
windows: windows-amd64
freebsd: freebsd-amd64

# for testing with real external processes
simple-responder: $(BUILD_DIR)
	@echo "Building simple responder"
	GOOS=darwin GOARCH=arm64 go build -o $(BUILD_DIR)/simple-responder_darwin_arm64 cmd/simple-responder/simple-responder.go
	GOOS=linux GOARCH=amd64 go build -o $(BUILD_DIR)/simple-responder_linux_amd64 cmd/simple-responder/simple-responder.go

simple-responder-windows: $(BUILD_DIR)
	@echo "Building simple responder for windows"
	GOOS=windows GOARCH=amd64 go build -o $(BUILD_DIR)/simple-responder.exe cmd/simple-responder/simple-responder.go

# Ensure build directory exists
$(BUILD_DIR):
	mkdir -p $(BUILD_DIR)

# Create an annotated release tag: make release VERSION=0.1.0-rc.1
# Push the tag to publish the release.
release:
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "Error: uncommitted changes; commit or stash them before tagging." >&2; exit 1; \
	fi
	@if ! echo "$(VERSION)" | grep -Eq '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-(alpha|beta|rc)\.[1-9][0-9]*)?$$'; then \
		echo "Error: VERSION must be X.Y.Z or X.Y.Z-(alpha|beta|rc).N, got '$(VERSION)'." >&2; exit 1; \
	fi
	@if git rev-parse -q --verify "refs/tags/v$(VERSION)" >/dev/null || git ls-remote --exit-code --tags origin "refs/tags/v$(VERSION)" >/dev/null 2>&1; then \
		echo "Error: tag v$(VERSION) already exists; published versions are immutable." >&2; exit 1; \
	fi
	@if [ ! -f "changelog/v$(VERSION).md" ]; then \
		echo "Error: changelog/v$(VERSION).md does not exist. Add and commit it first." >&2; exit 1; \
	fi
	git tag -a "v$(VERSION)" -m "Fulcro v$(VERSION)"

wol-proxy: $(BUILD_DIR)
	@echo "Building wol-proxy"
	go build -o $(BUILD_DIR)/wol-proxy-$(GOOS)-$(GOARCH)-$(shell date +%Y-%m-%d) cmd/wol-proxy/wol-proxy.go

# Build the kubeswap Kubernetes backend wrapper (host-side binary; also
# built into the unified image, see docker/unified/install-kubeswap.sh)
KUBESWAP_VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

kubeswap: $(BUILD_DIR)
	@echo "Building kubeswap"
	go build -trimpath -ldflags "-X main.version=$(KUBESWAP_VERSION) -X main.buildTime=$(shell date -u +%Y-%m-%dT%H:%M:%SZ)" -o $(BUILD_DIR)/kubeswap-$(GOOS)-$(GOARCH) ./cmd/kubeswap

test-ui:
	cd ui && npm ci && npm run check && npm test

# Score the Playground's Docs Agent against a local model. Builds and starts
# llama-swap itself; see evals/docs-agent/README.md for the tuning loop.
eval-docs-agent:
	./evals/docs-agent/run.sh $(EVAL_ARGS)

# Phony targets
.PHONY: all native clean ui src simple-responder simple-responder-windows test test-all test-chart test-cmd test-dev test-ui test-windows wol-proxy kubeswap eval-docs-agent release
.PHONY: mac linux windows freebsd
.PHONY: darwin-arm64 linux-arm64 linux-amd64 windows-amd64 freebsd-amd64
