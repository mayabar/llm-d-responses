# Copyright 2026 The llm-d-responses Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

include Makefile.tools.mk

# Makefile for the llm-d-responses project

SHELL := /usr/bin/env bash

# Defaults
TARGETARCH ?= $(shell go env GOARCH)
PROJECT_NAME ?= llm-d-responses

##@ Development

.PHONY: lint
lint: $(GOLANGCI_LINT) ## Run lint
	@printf "\033[33;1m==== Running linting ====\033[0m\n"
	$(GOLANGCI_LINT) run

.PHONY: test
test: $(GINKGO) ## Run tests
	@printf "\033[33;1m==== Running tests ====\033[0m\n"
ifdef GINKGO_FOCUS
	CGO_ENABLED=0 $(GINKGO) -v -r -- -ginkgo.v -ginkgo.focus="$(GINKGO_FOCUS)"
else
	CGO_ENABLED=0 $(GINKGO) -v -r $(TEST_PKG)
endif

##@ Build

.PHONY: build
build: ## Build the server binary
	@printf "\033[33;1m==== Building $(PROJECT_NAME) ====\033[0m\n"
	CGO_ENABLED=0 go build -o $(LOCALBIN)/$(PROJECT_NAME) ./cmd/$(PROJECT_NAME)

