# forge-waf: a Coraza WAF with the OWASP Core Rule Set, tuned for Gitea
# and Forgejo. Its own Go module and image, released with the operator.

IMG ?= forge-waf:latest
# VERSION is stamped into the binary (forge-waf --version).
VERSION ?= dev

GO := $(shell which go)
CONTAINER_TOOL ?= docker

SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

V ?= 0
ifeq ($(V), 1)
	Q =
	VV = -v
else
	Q = @
	VV =
endif

.PHONY: all
all: build

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: fmt
fmt: ## Run go fmt.
	$Q$(GO) fmt ./...

.PHONY: vet
vet: ## Run go vet, with the integration tests.
	$Q$(GO) vet ./...
	$Q$(GO) vet -tags integration ./...

.PHONY: test
test: fmt vet ## Unit tests, the request corpus in testdata/, and CRS's own regression suite (go-ftw).
	$Q$(GO) test ./... -coverprofile cover.out

# GITEA_IMAGE and FORGEJO_IMAGE pick other forge releases. WAF_PUSH_MIB sets
# the size of the push (default 32 MiB; the design's large push is 500).
.PHONY: test-integration
test-integration: ## Drive real git, LFS, registry, runner, API and web traffic through the WAF in Block mode against Gitea and Forgejo (needs Docker).
	$Q$(GO) test -tags integration -count 1 -v ./test/integration/

.PHONY: bench
bench: ## Benchmark inspection: a crawler's GET, an API call, a form with code.
	$Q$(GO) test -run '^$$' -bench . -benchmem ./internal/proxy/

.PHONY: lint
lint: golangci-lint ## Run golangci-lint.
	$Q$(GOLANGCI_LINT) run --config $(CURDIR)/.golangci.yml --build-tags integration

.PHONY: gosec
gosec: gosecbin ## Run gosec.
	$Q$(GOSEC) ./...

# The module must stay tidy: Dependabot bumps coraza-coreruleset for CRS
# security releases.
.PHONY: check-tidy
check-tidy: ## Check go.mod and go.sum are tidy.
	$Q$(GO) mod tidy -diff || { echo "waf/ is not tidy: run go mod tidy in it"; exit 1; }

##@ Build

# forge-waf is pure Go (CGO_ENABLED=0), so each architecture is a cross
# compile on the build host. The image only COPYs the binary, which lets
# buildx assemble a multi-arch image without emulating the target (no QEMU).
GOARCH ?= amd64
ARCHES ?= amd64 arm64
GO_BUILD = CGO_ENABLED=0 GOOS=linux $(GO) build $(VV) \
		-trimpath \
		-ldflags "-s -w -X main.version=$(VERSION)" \
		-installsuffix cgo

.PHONY: build
build: fmt vet ## Build forge-waf for linux/$GOARCH.
	$QGOARCH=$(GOARCH) $(GO_BUILD) -o forge-waf .

IMAGE_BINARIES := $(foreach a,$(ARCHES),forge-waf-linux-$(a))
.PHONY: $(IMAGE_BINARIES)
$(IMAGE_BINARIES):
	$QGOARCH=$(lastword $(subst -, ,$@)) $(GO_BUILD) -o $@ .

.PHONY: image-binaries
image-binaries: $(IMAGE_BINARIES) ## Build forge-waf for every architecture in ARCHES, as the image copies them.

.PHONY: run
run: ## Run forge-waf from your host in front of UPSTREAM (default http://127.0.0.1:3000).
	$(GO) run . --upstream $${UPSTREAM:-http://127.0.0.1:3000} --listen 127.0.0.1:8080 --admin-listen 127.0.0.1:9090

.PHONY: docker-build
docker-build: forge-waf-linux-$(GOARCH) ## Build the image for linux/$GOARCH as ${IMG}.
	$Q$(CONTAINER_TOOL) build --platform linux/$(GOARCH) -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push ${IMG}.
	$(CONTAINER_TOOL) push ${IMG}

comma := ,
empty :=
space := $(empty) $(empty)
PLATFORMS ?= $(subst $(space),$(comma),$(addprefix linux/,$(ARCHES)))
.PHONY: docker-buildx
docker-buildx: image-binaries ## Build and push the multi-arch image.
	- $(CONTAINER_TOOL) buildx create --name forge-waf-builder
	$(CONTAINER_TOOL) buildx use forge-waf-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} .
	- $(CONTAINER_TOOL) buildx rm forge-waf-builder

##@ Dependencies

LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
GOSEC ?= $(LOCALBIN)/gosec
GOLANGCI_LINT_VERSION ?= v2.15.0
GOSEC_VERSION ?= v2.30.0

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: gosecbin
gosecbin: $(GOSEC) ## Download gosec locally if necessary.
$(GOSEC): $(LOCALBIN)
	$(call go-install-tool,$(GOSEC),github.com/securego/gosec/v2/cmd/gosec,${GOSEC_VERSION})

define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef
