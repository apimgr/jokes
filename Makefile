# Project variables come from IDEA.md first, then the git remote, then the directory name.
PROJECT_NAME := $(shell sed -n 's/^project_name:[[:space:]]*//p' IDEA.md 2>/dev/null | head -n1 | tr -d '[:space:]')
ifeq ($(PROJECT_NAME),)
PROJECT_NAME := $(shell git remote get-url origin 2>/dev/null | sed -E 's|.*/([^/]+)$$|\1|; s|\.git$$||' || basename "$(PWD)")
endif
PROJECT_ORG := $(shell sed -n 's/^project_org:[[:space:]]*//p' IDEA.md 2>/dev/null | head -n1 | tr -d '[:space:]')
ifeq ($(PROJECT_ORG),)
PROJECT_ORG := $(shell git remote get-url origin 2>/dev/null | sed -E 's|.*/([^/]+)/[^/]+(\.git)?$$|\1|' || basename "$(dir $(PWD))")
endif
INTERNAL_NAME := $(shell sed -n 's/^internal_name:[[:space:]]*//p' IDEA.md 2>/dev/null | head -n1 | tr -d '[:space:]')
ifeq ($(INTERNAL_NAME),)
INTERNAL_NAME := $(PROJECT_NAME)
endif
INTERNAL_ORG := $(shell sed -n 's/^internal_org:[[:space:]]*//p' IDEA.md 2>/dev/null | head -n1 | tr -d '[:space:]')
ifeq ($(INTERNAL_ORG),)
INTERNAL_ORG := $(PROJECT_ORG)
endif

TMP_ROOT ?= $(if $(TMPDIR),$(TMPDIR),$(HOME)/.local/tmp)
PROJECT_TMP_DIR ?= $(TMP_ROOT)/$(PROJECT_ORG)/$(INTERNAL_NAME)

# Local build version precedence: explicit environment, release.txt, then commit id.
VERSION ?= $(shell version=; [ ! -r release.txt ] || version=$$(tr -d '[:space:]' < release.txt); if [ -n "$$version" ]; then printf '%s\n' "$$version"; else git rev-parse --short=7 HEAD 2>/dev/null || printf '%s\n' devel; fi)

BUILD_EPOCH := $(shell date -u +%s)
BUILD_DATE := $(shell date -u -d @$(BUILD_EPOCH) +%Y-%m-%dT%H:%M:%SZ)
COMMIT_ID := $(shell git rev-parse --short=7 HEAD 2>/dev/null || echo N/A)

# An explicit site.txt wins. Otherwise use the optional environment value.
OFFICIAL_SITE_INPUT := $(OFFICIAL_SITE)
ifneq ($(wildcard site.txt),)
OFFICIAL_SITE := $(shell cat site.txt)
else
OFFICIAL_SITE := $(OFFICIAL_SITE_INPUT)
endif

BINDIR ?= $(PROJECT_TMP_DIR)/go/bin
RELDIR ?= $(PROJECT_TMP_DIR)/go/release
PLATFORMS ?= linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64,windows/arm64,freebsd/amd64,freebsd/arm64
REGISTRY ?= ghcr.io/$(PROJECT_ORG)/$(PROJECT_NAME)
DOCS_URL ?= https://github.com/$(PROJECT_ORG)/$(PROJECT_NAME)/tree/main/docs
GO_CACHE ?= $(PROJECT_TMP_DIR)/go/mod
GO_BUILD ?= $(PROJECT_TMP_DIR)/go/build
GO_BUILD_MAX_MB ?= 20480
TRIM_GO_BUILD = { [ $$(du -sm $$GOCACHE | cut -f1) -lt $(GO_BUILD_MAX_MB) ] || go clean -cache; }
GO_TMP ?=
DOCKER_MEM ?= 8g
DOCKER_CPUS ?= 2
DOCKER_CPU_SHARES ?= 256
DOCKER_TIMEOUT ?= 3600
DOCKER_PLATFORM ?= $(shell docker info --format '{{.OSType}}/{{.Architecture}}' 2>/dev/null | sed -e 's/x86_64/amd64/g' -e 's/aarch64/arm64/g')
COVERAGE_MINIMUM ?= 60
INCUS ?= 0
INCUS_MODE ?= all
DOCKER ?= 0

LDFLAGS := -s -w -X 'main.ProjectName=$(PROJECT_NAME)' -X 'main.Version=$(VERSION)' -X 'main.CommitID=$(COMMIT_ID)' -X 'main.BuildEpoch=$(BUILD_EPOCH)' -X 'main.OfficialSite=$(OFFICIAL_SITE)' \
	-X 'github.com/apimgr/jokes/src/paths.appName=$(INTERNAL_NAME)' -X 'github.com/apimgr/jokes/src/paths.orgName=$(INTERNAL_ORG)' \
	-X 'github.com/apimgr/jokes/src/svcmgr.appName=$(INTERNAL_NAME)' -X 'github.com/apimgr/jokes/src/svcmgr.orgName=$(INTERNAL_ORG)'

DEBUG_LDFLAGS := $(filter-out -s -w,$(LDFLAGS))
DEBUG_GCFLAGS := all=-N -l

GO_DOCKER_RUN := timeout -k 30 $(DOCKER_TIMEOUT) docker run --rm --no-healthcheck \
	--name $(PROJECT_NAME)-$$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n') \
	--memory=$(DOCKER_MEM) --cpus=$(DOCKER_CPUS) --cpu-shares=$(DOCKER_CPU_SHARES) \
	-v $(PWD):/app \
	-v $(PROJECT_TMP_DIR):$(PROJECT_TMP_DIR) \
	-v $(GO_CACHE):/usr/local/share/go/pkg/mod \
	-v $(GO_BUILD):/usr/local/share/go/cache \
	$(if $(strip $(GO_TMP)),-v $(GO_TMP):/tmp) \
	-w /app \
	-e GOMODCACHE=/usr/local/share/go/pkg/mod \
	-e GOCACHE=/usr/local/share/go/cache \
	-e GOMEMLIMIT=4GiB \
	-e CGO_ENABLED=0 \
	-e GOFLAGS=-buildvcs=false \
	-e XDG_CACHE_HOME=/usr/local/share/go/cache/xdg
GO_DOCKER := $(GO_DOCKER_RUN) casjaysdev/go:latest

.DEFAULT_GOAL := help
.PHONY: build release docker lint test clean help

build: clean
	@mkdir -p $(BINDIR) $(GO_CACHE) $(GO_BUILD)
	@$(GO_DOCKER_RUN) -e BUILD_LDFLAGS="$(DEBUG_LDFLAGS)" -e BUILD_GCFLAGS="$(DEBUG_GCFLAGS)" casjaysdev/go:latest sh -c ' \
		set -e; \
		$(TRIM_GO_BUILD); \
		go mod tidy; \
		go mod download; \
		go generate ./src/swagger; \
		GOOS=$$(go env GOOS) GOARCH=$$(go env GOARCH) go build -buildvcs=false -gcflags "$$BUILD_GCFLAGS" -ldflags "$$BUILD_LDFLAGS" -o $(BINDIR)/$(PROJECT_NAME) ./src; \
		if [ -d src/client ]; then GOOS=$$(go env GOOS) GOARCH=$$(go env GOARCH) go build -buildvcs=false -gcflags "$$BUILD_GCFLAGS" -ldflags "$$BUILD_LDFLAGS" -o $(BINDIR)/$(PROJECT_NAME)-cli ./src/client; fi; \
		for platform in $$(echo "$(PLATFORMS)" | tr "," " "); do \
			os=$${platform%/*}; arch=$${platform#*/}; ext=""; \
			[ "$$os" != windows ] || ext=.exe; \
			GOOS=$$os GOARCH=$$arch go build -buildvcs=false -gcflags "$$BUILD_GCFLAGS" -ldflags "$$BUILD_LDFLAGS" -o $(BINDIR)/$(PROJECT_NAME)-$$os-$$arch$$ext ./src; \
			if [ -d src/client ]; then GOOS=$$os GOARCH=$$arch go build -buildvcs=false -gcflags "$$BUILD_GCFLAGS" -ldflags "$$BUILD_LDFLAGS" -o $(BINDIR)/$(PROJECT_NAME)-cli-$$os-$$arch$$ext ./src/client; fi; \
		done'
release:
	@mkdir -p $(RELDIR) $(GO_CACHE) $(GO_BUILD)
	@find $(RELDIR) -maxdepth 1 -type f \( -name '$(PROJECT_NAME)-linux-*' -o -name '$(PROJECT_NAME)-darwin-*' -o -name '$(PROJECT_NAME)-windows-*' -o -name '$(PROJECT_NAME)-freebsd-*' -o -name '$(PROJECT_NAME)-cli-*' -o -name '$(PROJECT_NAME)-*-source.tar.gz' -o -name version.txt -o -name sha256.txt -o -name sha512.txt \) -delete
	@$(GO_DOCKER_RUN) -e BUILD_LDFLAGS="$(LDFLAGS)" casjaysdev/go:latest sh -c ' \
		set -e; \
		$(TRIM_GO_BUILD); \
		go mod tidy; \
		go mod download; \
		go generate ./src/swagger; \
		for platform in $$(echo "$(PLATFORMS)" | tr "," " "); do \
			os=$${platform%/*}; arch=$${platform#*/}; ext=""; \
			[ "$$os" != windows ] || ext=.exe; \
			GOOS=$$os GOARCH=$$arch go build -buildvcs=false -trimpath -ldflags "$$BUILD_LDFLAGS" -o $(RELDIR)/$(PROJECT_NAME)-$$os-$$arch$$ext ./src; \
			if [ -d src/client ]; then GOOS=$$os GOARCH=$$arch go build -buildvcs=false -trimpath -ldflags "$$BUILD_LDFLAGS" -o $(RELDIR)/$(PROJECT_NAME)-cli-$$os-$$arch$$ext ./src/client; fi; \
		done'
	@printf '%s\n' "$(VERSION)" > $(RELDIR)/version.txt
	@tar --exclude='.git' --exclude='.github' --exclude='.gitea' --exclude='binaries' --exclude='releases' --exclude='*.tar.gz' -czf $(RELDIR)/$(PROJECT_NAME)-$(VERSION)-source.tar.gz .
	@cd $(RELDIR) && checksum_files="$$(find . -maxdepth 1 -type f ! -name sha256.txt ! -name sha512.txt -printf '%f\n' | sort)" && sha256sum $$checksum_files > sha256.txt && sha512sum $$checksum_files > sha512.txt

docker:
	@test -n "$(DOCKER_PLATFORM)" || { echo "docker: unable to detect the Docker host platform" >&2; exit 1; }
	@timeout -k 30 $(DOCKER_TIMEOUT) docker buildx build --file docker/Dockerfile --platform "$(DOCKER_PLATFORM)" --load \
		--build-arg VERSION="$(VERSION)" --build-arg BUILD_DATE="$(BUILD_DATE)" \
		--build-arg BUILD_EPOCH="$(BUILD_EPOCH)" --build-arg COMMIT_ID="$(COMMIT_ID)" \
		--build-arg OFFICIAL_SITE="$(OFFICIAL_SITE)" \
		--label "maintainer=$(PROJECT_ORG)" \
		--label "org.opencontainers.image.vendor=$(PROJECT_ORG)" \
		--label "org.opencontainers.image.authors=$(PROJECT_ORG)" \
		--label "org.opencontainers.image.title=$(PROJECT_NAME)" \
		--label "org.opencontainers.image.base.name=$(PROJECT_NAME)" \
		--label "org.opencontainers.image.description=$(PROJECT_NAME) - $(shell awk -F': ' '/^tagline:/ {print $$2; exit}' IDEA.md)" \
		--label "org.opencontainers.image.licenses=MIT" \
		--label "org.opencontainers.image.created=$(BUILD_DATE)" \
		--label "org.opencontainers.image.version=$(VERSION)" \
		--label "org.opencontainers.image.schema-version=$(VERSION)" \
		--label "org.opencontainers.image.revision=$(COMMIT_ID)" \
		--label "org.opencontainers.image.url=https://github.com/$(PROJECT_ORG)/$(PROJECT_NAME)" \
		--label "org.opencontainers.image.source=https://github.com/$(PROJECT_ORG)/$(PROJECT_NAME)" \
		--label "org.opencontainers.image.documentation=$(DOCS_URL)" \
		--label "org.opencontainers.image.vcs-type=Git" \
		--label "com.github.containers.toolbox=false" \
		--annotation "org.opencontainers.image.licenses=MIT" \
		--tag "$(REGISTRY):$(VERSION)" --tag "$(REGISTRY):latest" .
	@sh tests/image_check.sh "$(REGISTRY):$(VERSION)"

lint:
	@mkdir -p "$(GO_CACHE)" "$(GO_BUILD)"
	@$(GO_DOCKER) sh -c 'set -e; go mod download; go vet ./...; staticcheck ./...; if ls tests/*.sh >/dev/null 2>&1; then shellcheck tests/*.sh; shfmt -d -i 2 -ci tests/*.sh; fi'

test:
	@mkdir -p $(GO_CACHE) $(GO_BUILD)
	@echo "Running tests with coverage..."
	@$(GO_DOCKER) sh -c ' \
		set -e; \
		$(TRIM_GO_BUILD); \
		go mod download; \
		go generate ./src/swagger; \
		mkdir -p "$(PROJECT_TMP_DIR)/runs"; \
		coverage_dir=$$(mktemp -d "$(PROJECT_TMP_DIR)/runs/coverage-XXXXXX"); \
		trap "rm -rf $$coverage_dir" EXIT; \
		go vet ./...; \
		staticcheck ./...; \
		govulncheck ./...; \
		if ls tests/*.sh >/dev/null 2>&1; then shellcheck tests/*.sh && shfmt -d -i 2 -ci tests/*.sh; fi; \
		mkdir -p "$$coverage_dir/data"; \
		TMPDIR="$$coverage_dir" go test -v -cover ./... -args -test.gocoverdir="$$coverage_dir/data"; \
		go tool covdata textfmt -i="$$coverage_dir/data" -o="$$coverage_dir/coverage.out"; \
		coverage=$$(go tool cover -func="$$coverage_dir/coverage.out" | awk "/^total:/ {gsub(/%/, \"\", \$$3); print \$$3}"); \
		echo "Coverage: $$coverage% (minimum $(COVERAGE_MINIMUM)%)"; \
		awk -v coverage="$$coverage" -v minimum="$(COVERAGE_MINIMUM)" "BEGIN { if (coverage+0 < minimum) exit 1 }"; \
		echo "Tests complete - Coverage: $$coverage% (minimum $(COVERAGE_MINIMUM)%) ✓"'
	@./tests/run_tests.sh
	@if [ "$(DOCKER)" = 1 ]; then bash tests/docker.sh; fi
	@if [ "$(INCUS)" = 1 ]; then bash tests/incus.sh "$(INCUS_MODE)"; fi
clean:
	@rm -rf -- "$(BINDIR)" "$(RELDIR)"

help:
	@printf '%s\n' 'Targets:' \
	  '  build    Debug binaries for all platforms in $(BINDIR)/' \
	  '  lint     Static analysis and shell checks in Docker' \
	  '  test     Lint, scan, test with coverage, then run binary checks' \
	  '  release  Production binaries, source archive and checksums in $(RELDIR)/' \
	  '  docker   Build and check the host-platform image locally (no push)' \
	  '  clean    Remove $(BINDIR)/ and $(RELDIR)/' \
	  '  help     List available targets (default)'
