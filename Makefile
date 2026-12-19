.DEFAULT_GOAL := standard

GO ?= go
BASH ?= $(dir $(shell command -v sh))bash

WEB_DIR ?= web/frontend
WEB_ADDR ?= 127.0.0.1:8080
WEB_TOKEN ?=
BIN_DIR ?= bin

# `OS` comes from the environment, which `make` can lose when it is started
# from an MSYS/Git-Bash shell. Fall back to `uname -s`; redirecting its stderr
# breaks under MSYS path rewriting.
UNAME_S := $(shell uname -s)

ifeq ($(OS),Windows_NT)
WINDOWS := 1
else ifneq ($(filter MINGW% MSYS% CYGWIN%,$(UNAME_S)),)
WINDOWS := 1
else
WINDOWS :=
endif

ifeq ($(WINDOWS),1)
EXE := .exe
NPM ?= npm.cmd
else
EXE :=
NPM ?= npm
endif

# A `make` started from an MSYS/Git-Bash shell can lose the environment
# entirely, which breaks the frontend toolchain and the Go compiler's temp
# directory. `OS` is set by Windows itself, so an empty one on Windows means
# the environment is gone; fail fast instead of failing lower down.
ifeq ($(WINDOWS),1)
ifeq ($(OS),)
$(error make lost its environment; run it from cmd.exe or PowerShell, e.g. cmd /c "make full")
endif
endif

STANDARD_BIN ?= $(BIN_DIR)/cyber-scan$(EXE)
FULL_BIN ?= $(BIN_DIR)/cyber-harness$(EXE)
RECORD_BIN ?= $(BIN_DIR)/cyber-scan-record$(EXE)
AGENT_BIN ?= $(BIN_DIR)/agent$(EXE)
AUDIT_BIN ?= $(BIN_DIR)/cyber-audit$(EXE)

# The edition tag sets live in editions.env, which the CI workflows read too.
include editions.env

BUILD_FLAGS := -trimpath -buildvcs=false
GO_LDFLAGS ?= -s -w

# `emptytemplates`/`noembed` make dependencies load their resource templates at
# runtime. EMBED=1 drops both so the templates are compiled in.
ifeq ($(EMBED),1)
RESOURCE_TAGS := emptytemplates noembed
STANDARD_TAGS := $(filter-out $(RESOURCE_TAGS),$(STANDARD_TAGS))
FULL_TAGS := $(filter-out $(RESOURCE_TAGS),$(FULL_TAGS))
RECORD_TAGS := $(filter-out $(RESOURCE_TAGS),$(RECORD_TAGS))
endif

# ARSENAL_EMBED=1 downloads the tools a bundle selects and compiles them in.
# Default builds use the committed bundle_spec_generated.go metadata, which
# `go generate` refreshes and TestArsenalMetadataCurrent keeps current.
ARSENAL_CONFIG ?= cmd/cyber-scan/bundle.yaml
AUDIT_ARSENAL_CONFIG ?= cmd/audit/bundle.yaml
ifeq ($(ARSENAL_EMBED),1)
ARSENAL_PREREQ := embed-arsenal
AUDIT_PREREQ := embed-audit
STANDARD_TAGS += arsenal_embed
RECORD_TAGS += arsenal_embed
AUDIT_TAGS := arsenal_embed
endif

# crtm-bundle runs on the host; GOOS/GOARCH in the environment pick the target.
CRTM_BUNDLE = GOOS=$$($(GO) env GOHOSTOS) GOARCH=$$($(GO) env GOHOSTARCH) $(GO) run github.com/chainreactors/crtm/cmd/crtm-bundle -target "$$($(GO) env GOOS)/$$($(GO) env GOARCH)"

# The recorder SDK is published by chainreactors/native. sdk.sh detects the
# platform, downloads and verifies the SDK, and prints its link environment.
SDK := "$(BASH)" .github/native/sdk.sh

.PHONY: help frontend proto-gen standard agent audit full record record-native embed-arsenal embed-audit web all clean harness harness-llm

help:
	@echo "cyber-scan build targets:"
	@echo "  make / make standard  Build the cyber-scan execution node"
	@echo "  make agent            Build the minimal local agent binary"
	@echo "  make audit ARSENAL_EMBED=1  Build audit with all required external tools"
	@echo "  make full             Build frontend and the standalone cyber-harness Hub"
	@echo "  make record           Build the record-enabled edition (supported platforms only)"
	@echo "  make web              Build cyber-harness and start the Web UI"
	@echo "  make frontend         Build only web/frontend into web/static"
	@echo "  make embed-arsenal    Download tools and generate target-specific embedding"
	@echo "  make record-native    Install the recorder SDK"
	@echo "  make proto-gen        Regenerate all AOP and Cyber protobuf bindings"
	@echo "  make harness          Run user scenarios against the real application process"
	@echo "  make harness-llm      Run real LLM scenarios (requires explicit credentials)"
	@echo "  make all              Build cyber-scan, agent and cyber-harness"
	@echo ""
	@echo "Variables:"
	@echo "  EMBED=1               Compile resource templates in instead of loading them"
	@echo "  ARSENAL_EMBED=1       Embed tools selected by ARSENAL_CONFIG"
	@echo "  BIN_DIR=path          Binary output directory (default: $(BIN_DIR))"
	@echo "  WEB_ADDR=host:port    Web listen address (default: $(WEB_ADDR))"
	@echo "  WEB_TOKEN=token       Optional fixed Web access token"

harness:
	$(GO) test -count=1 -v -timeout 5m ./cmd/harness/...

harness-llm:
	$(GO) test -tags live_llm -run '^TestLiveLLM' -count=1 -v -timeout 8m ./cmd/harness/...

embed-arsenal:
	$(CRTM_BUNDLE) -config "$(ARSENAL_CONFIG)" -output cmd/cyber-scan -package main

embed-audit:
	$(CRTM_BUNDLE) -config "$(AUDIT_ARSENAL_CONFIG)" -output cmd/audit/internal/toolchain -package toolchain

audit: $(AUDIT_PREREQ)
	CGO_ENABLED=0 GOWORK=off $(GO) -C cmd/audit build $(BUILD_FLAGS) -ldflags "$(GO_LDFLAGS)" -tags "$(AUDIT_TAGS)" -o "$(abspath $(AUDIT_BIN))" .
	@echo "Built audit: $(AUDIT_BIN)"

proto-gen:
	$(GO) run ./cmd/gen

frontend:
	$(NPM) --prefix "$(WEB_DIR)" run build

standard: $(ARSENAL_PREREQ)
	CGO_ENABLED=$(STANDARD_CGO) $(GO) build $(BUILD_FLAGS) -ldflags "$(GO_LDFLAGS)" -tags "$(STANDARD_TAGS)" -o "$(STANDARD_BIN)" ./cmd/cyber-scan
	@echo "Built standard edition: $(STANDARD_BIN)"

agent:
	CGO_ENABLED=0 $(GO) build $(BUILD_FLAGS) -ldflags "$(GO_LDFLAGS)" -o "$(AGENT_BIN)" ./cmd/agent
	@echo "Built minimal agent: $(AGENT_BIN)"

# The Web Hub embeds web/static; execution nodes do not.
full: frontend
	CGO_ENABLED=$(FULL_CGO) $(GO) build $(BUILD_FLAGS) -ldflags "$(GO_LDFLAGS)" -tags "$(FULL_TAGS)" -o "$(FULL_BIN)" ./cmd/cyber-harness
	@echo "Built Web Hub: $(FULL_BIN)"

record-native:
	$(SDK) fetch record

record: $(ARSENAL_PREREQ) record-native
	export "$$($(SDK) env record)" && CGO_ENABLED=$(RECORD_CGO) $(GO) build $(BUILD_FLAGS) -ldflags "$(GO_LDFLAGS)" -tags "$(RECORD_TAGS)" -o "$(RECORD_BIN)" ./cmd/cyber-scan
	@echo "Built record-enabled edition: $(RECORD_BIN)"

web: full
	"$(FULL_BIN)" --addr "$(WEB_ADDR)" $(if $(strip $(WEB_TOKEN)),--token "$(WEB_TOKEN)",)

all: standard agent full

clean:
	rm -f "$(STANDARD_BIN)" "$(FULL_BIN)" "$(RECORD_BIN)" "$(AGENT_BIN)" "$(AUDIT_BIN)"
