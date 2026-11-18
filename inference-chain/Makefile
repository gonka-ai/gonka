.PHONY: all install build build-docker init clean-state mock-expected-keepers docker-push release build-all package deploy proto

BRANCH := $(shell git rev-parse --abbrev-ref HEAD)
COMMIT := $(shell git log -1 --format='%H')

include ../scripts/blst-portable.mk

VERSION ?= $(shell git describe --always)
SET_LATEST ?= 0
SET_LATEST := $(shell if [ "$(SET_LATEST)" = "1" ]; then echo 1; else echo 0; fi)
PLATFORM ?= linux/amd64
GOOS ?= linux
GOARCH ?= amd64

ldflags = \
  -X github.com/cosmos/cosmos-sdk/version.Name=inference-chain \
  -X github.com/cosmos/cosmos-sdk/version.AppName=inferenced \
  -X github.com/cosmos/cosmos-sdk/version.Version=$(VERSION) \
  -X github.com/cosmos/cosmos-sdk/version.Commit=$(COMMIT)

GENESIS_OVERRIDES_FILE ?= inference-chain/prod_genesis_overrides.json
TESTS ?= 0
TESTS := $(shell if [ "$(TESTS)" = "1" ]; then echo 1; else echo 0; fi)

LIBWASMVM_SCRIPT := sh ../scripts/fetch-libwasmvm.sh
WASMVM_STATIC_DARWIN_URL := $(shell $(LIBWASMVM_SCRIPT) print LIBWASMVM_DARWIN_URL)
WASMVM_STATIC_DARWIN_SHA256 := $(shell $(LIBWASMVM_SCRIPT) print LIBWASMVM_DARWIN_SHA256)
WASMVM_STATIC_LINUX_X64_URL := $(shell $(LIBWASMVM_SCRIPT) print LIBWASMVM_X64_URL)
WASMVM_STATIC_LINUX_X64_SHA256 := $(shell $(LIBWASMVM_SCRIPT) print LIBWASMVM_X64_SHA256)
WASMVM_STATIC_LINUX_ARM64_URL := $(shell $(LIBWASMVM_SCRIPT) print LIBWASMVM_AARCH64_URL)
WASMVM_STATIC_LINUX_ARM64_SHA256 := $(shell $(LIBWASMVM_SCRIPT) print LIBWASMVM_AARCH64_SHA256)

USE_REGISTRY_CACHE ?= 0
GHCR_CACHE_NAMESPACE ?= gonka-ai
ifeq ($(USE_REGISTRY_CACHE),1)
DOCKER_CACHE_ARGS := --cache-from type=registry,ref=ghcr.io/$(GHCR_CACHE_NAMESPACE)/inferenced:buildcache --cache-to type=registry,ref=ghcr.io/$(GHCR_CACHE_NAMESPACE)/inferenced:buildcache,mode=min
DOCKER_CACHE_ARGS_UPGRADE := --cache-from type=registry,ref=ghcr.io/$(GHCR_CACHE_NAMESPACE)/inferenced:buildcache-upgrade --cache-to type=registry,ref=ghcr.io/$(GHCR_CACHE_NAMESPACE)/inferenced:buildcache-upgrade,mode=min
DOCKER_BUILD_PREFIX := docker buildx build --load $(DOCKER_CACHE_ARGS)
DOCKER_BUILD_UPGRADE_PREFIX := docker buildx build $(DOCKER_CACHE_ARGS_UPGRADE)
else
DOCKER_CACHE_ARGS :=
DOCKER_CACHE_ARGS_UPGRADE :=
DOCKER_BUILD_PREFIX := DOCKER_BUILDKIT=1 docker build
DOCKER_BUILD_UPGRADE_PREFIX := DOCKER_BUILDKIT=1 docker build
endif

install:
	@echo "Installing locally with ldflags..."
	@go install -ldflags "$(ldflags)" -mod=readonly ./cmd/inferenced/main.go

_build-macos:
	@echo "Building macOS binary with static wasmvm library..."
	@echo "Downloading static wasmvm library for macOS..."
	@mkdir -p /tmp/wasmvm-static
	@curl -fsSL -o /tmp/wasmvm-static/libwasmvm.a $(WASMVM_STATIC_DARWIN_URL)
	@echo "$(WASMVM_STATIC_DARWIN_SHA256)  /tmp/wasmvm-static/libwasmvm.a" | shasum -a 256 -c
	@echo "Building with static wasmvm library..."
	@CGO_ENABLED=1 CC=gcc \
		CGO_LDFLAGS="-L/tmp/wasmvm-static -lwasmvm" \
		go build -ldflags "$(ldflags)" -tags "sys_wasmvm" -o ./build/inferenced ./cmd/inferenced/main.go
	@echo "Running codesign for macOS..."
	@codesign --remove-signature ./build/inferenced || true
	@codesign --force --sign - ./build/inferenced || true
	@echo "Cleaning up..."
	@rm -rf /tmp/wasmvm-static

_build-linux: download-linux-deps
	@echo "Building with static wasmvm linking for Linux..."
	@CGO_ENABLED=1 CC=gcc \
		CGO_LDFLAGS="-L$(PWD)/build/deps -lwasmvm_muslc -lm" \
		go build -ldflags "$(ldflags)" -tags "muslc" -o ./build/inferenced ./cmd/inferenced/main.go

build:
	@if [ "$(shell uname)" = "Darwin" ]; then \
		$(MAKE) _build-macos; \
	else \
		$(MAKE) _build-linux; \
	fi

download-linux-deps:
	@echo "--> Downloading static wasmvm library for Linux (x86_64)..."
	@mkdir -p build/deps
	@archive=build/deps/libwasmvm_muslc.x86_64.a; \
	expected='$(WASMVM_STATIC_LINUX_X64_SHA256)'; \
	sum_file() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$$1"; else shasum -a 256 "$$1"; fi; }; \
	if [ -f "$$archive" ]; then \
		actual=$$(sum_file "$$archive" | awk '{print $$1}'); \
		if [ "$$actual" != "$$expected" ]; then \
			echo "Cached $$archive checksum $$actual does not match $$expected; replacing"; \
			rm -f "$$archive"; \
		fi; \
	fi; \
	if [ ! -f "$$archive" ]; then \
		curl -fsSL -o "$$archive" '$(WASMVM_STATIC_LINUX_X64_URL)'; \
		actual=$$(sum_file "$$archive" | awk '{print $$1}'); \
		if [ "$$actual" != "$$expected" ]; then \
			rm -f "$$archive"; \
			echo "Downloaded wasmvm archive checksum $$actual does not match $$expected" >&2; \
			exit 1; \
		fi; \
	fi
	@ln -sf libwasmvm_muslc.x86_64.a build/deps/libwasmvm_muslc.a
	@echo "Dependencies downloaded to ./build/deps/"

define DOCKER_BUILD
	@echo "--> building inferenced docker image"
	@echo "platform:  $(PLATFORM)"
	@echo "GOARCH:    $(GOARCH)"
	@echo "BLST_PORTABLE: $(BLST_PORTABLE)"
	@echo "LDFLAGS:   $(ldflags)"
	@echo "GOOS:      $(GOOS)"
	@echo "GENESIS_OVERRIDES_FILE: $(GENESIS_OVERRIDES_FILE)"


	@echo "Creating minimal build context..."
	@rm -rf .docker-context && mkdir -p .docker-context/inference-chain
	@cp -r * .docker-context/inference-chain/ 2>/dev/null || true
	@cp -r .[^.]* .docker-context/inference-chain/ 2>/dev/null || true
	@rm -rf .docker-context/inference-chain/.docker-context
	@mkdir -p .docker-context/cosmovisor && cp -r ../cosmovisor/* .docker-context/cosmovisor/
	@mkdir -p .docker-context/scripts && cp ../scripts/fetch-libwasmvm.sh .docker-context/scripts/
	@$(DOCKER_BUILD_PREFIX) \
		--platform $(PLATFORM) \
		--build-arg LDFLAGS='$(ldflags)' \
		--build-arg GOOS=$(GOOS) \
		--build-arg GOARCH=$(GOARCH) \
		--build-arg BLST_PORTABLE=$(BLST_PORTABLE) \
		--build-arg GENESIS_OVERRIDES_FILE=$(GENESIS_OVERRIDES_FILE) \
		-f $(DOCKER_FILE) \
		.docker-context \
		-t $(DOCKER_TAG)
	@rm -rf .docker-context
endef

define DOCKER_BUILD_UPGRADE
	@echo "--> building inferenced docker image"
	@echo "platform:  $(PLATFORM)"
	@echo "GOARCH:    $(GOARCH)"
	@echo "BLST_PORTABLE: $(BLST_PORTABLE)"
	@echo "LDFLAGS:   $(ldflags)"
	@echo "GOOS:      $(GOOS)"
	@echo "TAGS:      $(if $(filter 1,$(TESTS)),upgraded,not set)"

	@echo "Creating minimal build context for upgrade..."
	@rm -rf .docker-context && mkdir -p .docker-context/inference-chain
	@cp -r * .docker-context/inference-chain/ 2>/dev/null || true
	@cp -r .[^.]* .docker-context/inference-chain/ 2>/dev/null || true
	@rm -rf .docker-context/inference-chain/.docker-context
	@mkdir -p .docker-context/cosmovisor && cp -r ../cosmovisor/* .docker-context/cosmovisor/
	@mkdir -p .docker-context/scripts && cp ../scripts/fetch-libwasmvm.sh .docker-context/scripts/
	@$(DOCKER_BUILD_UPGRADE_PREFIX) \
		--platform $(PLATFORM) \
		--build-arg LDFLAGS='$(ldflags)' \
		--build-arg GOOS=$(GOOS) \
		--build-arg GOARCH=$(GOARCH) \
		$(if $(filter 1,$(TESTS)),--build-arg TAGS='upgraded',) \
		--target binary-exporter \
		-f $(DOCKER_FILE) \
		--output type=local,dest=./output \
		.docker-context
	@rm -rf .docker-context
endef

include ../scripts/blst-portable.mk

build-docker:
	rm -rf build/
	$(eval PLATFORM=$(DOCKER_PLATFORM))
	$(eval GOOS=$(DOCKER_GOOS))
	$(eval GOARCH=$(DOCKER_GOARCH))
	$(eval DOCKER_FILE=Dockerfile)
	$(eval DOCKER_TAG=ghcr.io/product-science/inferenced:$(VERSION))
	$(eval GENESIS_OVERRIDES_FILE=$(GENESIS_OVERRIDES_FILE))
	$(DOCKER_BUILD)
	@if [ "$(SET_LATEST)" = "1" ]; then \
    	echo "Setting latest tag..."; \
		docker tag $(DOCKER_TAG) ghcr.io/product-science/inferenced:latest; \
	fi


clean-state:
	rm -rf "$(HOME)/.inference"

docker-push:
	@echo "pushing to GitHub Container Registry"
	@docker push ghcr.io/product-science/inferenced:$(VERSION)

	@if [ "$(SET_LATEST)" = "1" ]; then \
		@echo "Setting latest tag..."; \
		@docker tag ghcr.io/product-science/inferenced:$(VERSION) ghcr.io/product-science/inferenced:latest; \
		@echo "Pushing latest tag to GitHub Container Registry"; \
		@docker push ghcr.io/product-science/inferenced:latest; \
	fi

build-for-upgrade:
	$(eval DOCKER_FILE=Dockerfile)
	$(DOCKER_BUILD_UPGRADE)
	@echo "--> staging inferenced binary and dependencies for $(GOARCH)"
	@mkdir -p ../public-html/v2/inferenced
	@rm -rf ./output/upgrade-package-$(GOARCH)
	@mkdir -p ./output/upgrade-package-$(GOARCH)
	@cp ./output/build_output/* ./output/upgrade-package-$(GOARCH)/
	@echo "--> zipping inferenced binary with dependencies for $(GOARCH)"
	# We set the timestamp to a const and strip metadata in zip so we have a reproduceable checksum
	@TZ=UTC find ./output/upgrade-package-$(GOARCH) -type f -exec touch -t 200001010000 {} \;
	@archive_path="$$(pwd)/../public-html/v2/inferenced/inferenced-$(GOARCH).zip"; \
		rm -f "$$archive_path"; \
		cd ./output/upgrade-package-$(GOARCH) && zip -X -r "$$archive_path" .
	@echo "--> generating shasum for inferenced-$(GOARCH).zip"
	@shasum -a 256 ../public-html/v2/inferenced/inferenced-$(GOARCH).zip
	@echo "--> appending to ../public-html/v2/checksums.txt"
	@checksum=$$(shasum -a 256 ../public-html/v2/inferenced/inferenced-$(GOARCH).zip | awk '{print $$1}'); \
		echo "inferenced-$(GOARCH).zip $$checksum" >> ../public-html/v2/checksums.txt
	@echo "--> cleaning up intermediate build output"
	@rm -rf ./output

#################################################
# CROSS-COMPILATION SECTION
#################################################

PLATFORMS := linux darwin windows
ARCHS := amd64 arm64

release: build-docker

build-all:
	@echo "Building all platforms/architectures..."
	@echo "Building native Darwin binaries..."
	@$(MAKE) --no-print-directory build-darwin-amd64 build-darwin-arm64
	@echo "Building Linux binaries via Docker..."
	@$(MAKE) --no-print-directory build-linux-docker
	@echo "Note: Windows builds require additional setup. Use build-windows-docker if needed."
	@echo "All builds complete."

build-windows-docker:
	@echo "Building Windows binary using Docker (amd64 only)..."
	@mkdir -p build/windows/amd64
	@docker run --rm --platform linux/amd64 \
		-v "$(PWD)":/workspace \
		-w /workspace \
		golang:1.25.9-bookworm \
		bash -c '\
			echo "Installing mingw-w64..." && \
			apt-get update -qq && apt-get install -y -qq gcc-mingw-w64 && \
			echo "Building windows/amd64..." && \
			CGO_ENABLED=1 CC=x86_64-w64-mingw32-gcc GOOS=windows GOARCH=amd64 go build -ldflags "$(ldflags)" -o build/windows/amd64/inferenced.exe ./cmd/inferenced/main.go && \
			echo "Windows build complete!"'

build-linux-docker:
	@echo "Building Linux binaries using Docker..."
	@mkdir -p build/linux/amd64 build/linux/arm64
	@echo "Building linux/amd64..."
	@docker run --rm --platform linux/amd64 \
		-v "$(PWD)":/workspace \
		-w /workspace \
		golang:1.25.9-alpine \
		sh -c '\
			echo "Installing dependencies..." && \
			apk add --no-cache gcc musl-dev curl && \
			echo "Downloading Go modules..." && \
			go mod download && \
			echo "Downloading static wasmvm library for amd64..." && \
			mkdir -p /lib/wasmvm-static && \
			curl -fsSL -o /lib/wasmvm-static/libwasmvm_muslc.x86_64.a $(WASMVM_STATIC_LINUX_X64_URL) && \
			echo "$(WASMVM_STATIC_LINUX_X64_SHA256)  /lib/wasmvm-static/libwasmvm_muslc.x86_64.a" | sha256sum -c && \
			ln -sf /lib/wasmvm-static/libwasmvm_muslc.x86_64.a /lib/libwasmvm_muslc.a && \
		echo "Building static linux/amd64..." && \
		CGO_ENABLED=1 CC=gcc CGO_LDFLAGS="-L/lib/wasmvm-static" GOOS=linux GOARCH=amd64 \
		go build -ldflags "$(ldflags) -extldflags '\''-static'\''" -tags "muslc" -o build/linux/amd64/inferenced ./cmd/inferenced/main.go'
	@echo "Building linux/arm64..."
	@docker run --rm --platform linux/arm64 \
		-v "$(PWD)":/workspace \
		-w /workspace \
		golang:1.25.9-alpine \
		sh -c '\
			echo "Installing dependencies..." && \
			apk add --no-cache gcc musl-dev curl && \
			echo "Downloading Go modules..." && \
			go mod download && \
			echo "Downloading static wasmvm library for arm64..." && \
			mkdir -p /lib/wasmvm-static && \
			curl -fsSL -o /lib/wasmvm-static/libwasmvm_muslc.aarch64.a $(WASMVM_STATIC_LINUX_ARM64_URL) && \
			echo "$(WASMVM_STATIC_LINUX_ARM64_SHA256)  /lib/wasmvm-static/libwasmvm_muslc.aarch64.a" | sha256sum -c && \
			ln -sf /lib/wasmvm-static/libwasmvm_muslc.aarch64.a /lib/libwasmvm_muslc.a && \
		echo "Building static linux/arm64..." && \
		CGO_ENABLED=1 CC=gcc CGO_LDFLAGS="-L/lib/wasmvm-static" GOOS=linux GOARCH=arm64 \
		go build -ldflags "$(ldflags) -extldflags '\''-static'\''" -tags "muslc" -o build/linux/arm64/inferenced ./cmd/inferenced/main.go'
	@echo "Static Linux builds complete!"


build-%:
	$(eval OS := $(word 1,$(subst -, ,$*)))
	$(eval ARCH := $(word 2,$(subst -, ,$*)))

	@echo "Building binary for OS: $(OS), ARCH: $(ARCH)"
	@mkdir -p build/$(OS)/$(ARCH)
	@if [ "$(OS)" = "$(shell go env GOOS)" ]; then \
		echo "Building for $(OS)/$(ARCH) with static wasmvm..."; \
		if [ "$(OS)" = "darwin" ]; then \
			echo "Setting up static wasmvm for macOS..."; \
			mkdir -p /tmp/wasmvm-static-$(OS)-$(ARCH); \
			curl -fsSL -o /tmp/wasmvm-static-$(OS)-$(ARCH)/libwasmvm.a $(WASMVM_STATIC_DARWIN_URL) && \
			echo "$(WASMVM_STATIC_DARWIN_SHA256)  /tmp/wasmvm-static-$(OS)-$(ARCH)/libwasmvm.a" | shasum -a 256 -c || exit 1; \
			CGO_ENABLED=1 CC=gcc GOOS=$(OS) GOARCH=$(ARCH) \
			CGO_LDFLAGS="-L/tmp/wasmvm-static-$(OS)-$(ARCH) -lwasmvm" \
			go build -ldflags "$(ldflags)" -tags "sys_wasmvm" -o build/$(OS)/$(ARCH)/inferenced ./cmd/inferenced/main.go; \
			rm -rf /tmp/wasmvm-static-$(OS)-$(ARCH); \
			codesign --remove-signature build/$(OS)/$(ARCH)/inferenced || true; \
			codesign --force --sign - build/$(OS)/$(ARCH)/inferenced || true; \
		else \
			echo "Building static for Linux..."; \
			CGO_ENABLED=1 CC=gcc GOOS=$(OS) GOARCH=$(ARCH) \
			go build -ldflags "$(ldflags) -extldflags '-static'" -tags "muslc" -o build/$(OS)/$(ARCH)/inferenced ./cmd/inferenced/main.go; \
		fi; \
	else \
		echo "Cross-compilation for $(OS)/$(ARCH) requires Docker build..."; \
		echo "Use 'make build-all-docker' for cross-compilation"; \
		mkdir -p build/$(OS)/$(ARCH) && touch build/$(OS)/$(ARCH)/.skipped; \
	fi

package:
	@echo "Packaging binaries..."
	@mkdir -p release
	@for os in $(PLATFORMS); do \
		for arch in $(ARCHS); do \
			if [ -f build/$$os/$$arch/inferenced ] && [ ! -f build/$$os/$$arch/.skipped ]; then \
				echo "Packaging $$os/$$arch..."; \
				zip -j release/inferenced-$$os-$$arch.zip build/$$os/$$arch/inferenced; \
			else \
				echo "Skipping $$os/$$arch (no binary found)"; \
			fi; \
		done; \
	done

mock-expected-keepers:
	@mockgen -source=x/inference/types/expected_keepers.go \
		-package keeper \
		-destination=testutil/keeper/expected_keepers_mocks.go

proto:
	ignite generate proto-go
