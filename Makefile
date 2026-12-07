# Copyright © 2026 Michael Shields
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

.PHONY: test-image image build test lint fmt install run actions-lock actions-lock-install actions-lock-verify-local actions-lock-verify
VERSION ?= dev
install: install-formatter
	go tool lefthook install
.PHONY: install-formatter
install-formatter:
	npm ci --prefix tools/format --include=dev --ignore-scripts
build:
	go build ./...
# -race requires cgo, which Go leaves off on some machines.
test: export CGO_ENABLED := 1
test:
	go test -race -coverprofile=coverage.out ./...
	@LC_ALL=C awk 'NR>1{t+=$$2;if($$3>0)c+=$$2} END{printf "Coverage: %.1f%%\n",(t?100*c/t:0); if(c!=t)exit 1}' coverage.out
lint:
	gh actions-lock --verify-local
	tools/format/node_modules/.bin/prettier --check '*.md' '**/*.yml' '**/*.yaml' --no-error-on-unmatched-pattern
	go tool -modfile=tools/go.mod golangci-lint run
fmt:
	go tool gofumpt -w .
	tools/format/node_modules/.bin/prettier --write '*.md' '**/*.yml' '**/*.yaml' --no-error-on-unmatched-pattern
test-image: image
	VERSION=$(VERSION) sh scripts/test-image.sh ko.local/zota:latest
image:
	KO_DOCKER_REPO=ko.local VERSION=$(VERSION) go tool -modfile=tools/image/go.mod ko build --platform=linux/$(shell go env GOARCH) --base-import-paths ./cmd/zota
run:
	go run ./cmd/zota
actions-lock-install:
	@installed=$$(gh extension list) && { if printf '%s\n' "$$installed" | grep -q '^gh actions-lock[[:space:]]'; then gh extension remove actions-lock; fi; }
	gh extension install github/gh-actions-lock --pin v0.5.1
actions-lock:
	gh actions-lock --no-interactive
	@{ sed -n '1,/^$$/p' Makefile; sed -n '/^# This file is machine-generated/,$$p' .github/workflows/actions.lock; } > .github/workflows/actions.lock.tmp
	@mv .github/workflows/actions.lock.tmp .github/workflows/actions.lock
actions-lock-verify-local:
	gh actions-lock --verify-local
actions-lock-verify:
	gh actions-lock --verify
