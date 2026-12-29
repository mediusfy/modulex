.PHONY: ci ci-tidy ci-fmt ci-test deps test test-arch test-integration fmt lint lint-nested build vuln check-consumer-boundary check-module-boundary check-scaffold check-api-compat check-changelog check-nested-modules check-nested-release release publish-godev proto-gen help

help:
	@echo "Available targets:"
	@echo "  ci                      - Run every check the CI workflow runs (use make -k ci to see all failures)"
	@echo "  deps                    - Download Go module dependencies"
	@echo "  test                    - Run go test"
	@echo "  test-arch               - Run go test -race ./..."
	@echo "  test-integration        - Build and smoke-test every entry point (integration/)"
	@echo "  fmt                     - Format code using gofmt"
	@echo "  lint                    - Verify linter config and run golangci-lint on every module"
	@echo "  lint-nested             - Run golangci-lint on the nested modules only"
	@echo "  build                   - Compile packages and examples"
	@echo "  vuln                    - Run govulncheck vulnerability scan"
	@echo "  check-consumer-boundary - Verify core package has no adapter deps"
	@echo "  check-module-boundary   - Run the optional modboundary analyzer on examples/deployment"
	@echo "  check-scaffold          - Generate modules with tools/scaffold and run modtest + modboundary on them"
	@echo "  check-api-compat        - Report API changes since the latest git tag"
	@echo "  check-changelog         - Verify CHANGELOG.md is updated when required (PR diff vs origin/main)"
	@echo "  check-nested-modules    - Verify tidy/build/test for all NESTED_MODULES"
	@echo "  check-nested-release    - Verify adapter modules build against their required root tag (before tagging them)"
	@echo "  release                 - Preflight (clean tree, on main, up to date, no duplicate tag, gates pass), then tag/push (VERSION required)"
	@echo "  publish-godev           - Manually request go.dev to re-index the module"
	@echo "  proto-gen               - Regenerate notificationpb from its .proto (requires protoc; not part of build/test/CI)"

deps:
	go mod download

# ci runs locally the checks that .github/workflows/ci.yml runs, for when
# GitHub Actions is backed up. Each prerequisite matches one CI step, in
# this order:
#   ci-tidy, ci-fmt, ci-test     Build & Test (one leg: the local Go only,
#                                not the ubuntu/macOS x 1.26.x/stable matrix)
#   test-integration             Integration Smoke
#   lint                         Lint (root + nested modules; uses whatever
#                                golangci-lint is installed, CI pins v2.12.2)
#   vuln                         Vulnerability Scan
#   check-consumer-boundary      Consumer Dependency Boundary
#   check-module-boundary        Module Boundary Analyzer
#   check-scaffold               PR Review (review.Checks); no ci.yml job
#                                yet, since adding one is a protected-path
#                                change
#   check-api-compat             API Compatibility Report (advisory)
#   check-changelog              CHANGELOG.md Check (diff vs origin/main)
#   check-nested-modules         Nested Go Module matrix
# Not covered: the RabbitMQ integration tests run inside ci-test but skip
# unless a broker is reachable at RABBITMQ_URL (default localhost:5672),
# and the Editor Plugins job (needs Node and Java; run npm test in
# editors/vscode and ./gradlew test in editors/intellij by hand when
# editors/ changed). make stops at the first failure; make -k ci runs
# every check and reports all failures. The order above holds for a plain
# (serial) make. Every check only reads the tree (ci-tidy uses
# go mod tidy -diff, which never rewrites go.mod), so make -j ci is safe
# too, but its output interleaves.
ci: ci-tidy ci-fmt ci-test test-integration lint vuln check-consumer-boundary check-module-boundary check-scaffold check-api-compat check-changelog check-nested-modules
	@echo "ok: every CI check passed locally"

ci-tidy:
	go mod tidy -diff

ci-fmt:
	@out="$$(gofmt -s -l .)" || exit $$?; \
	if [ -n "$$out" ]; then \
		echo "code is not formatted. Run make fmt"; \
		echo "$$out"; \
		exit 1; \
	fi

# Same as CI's Run Tests step: integration/ runs once, in test-integration.
# The package list is captured first so a go list failure stops the
# target instead of silently testing only the root package.
ci-test:
	pkgs="$$(go list ./...)" && go test -race -count=1 $$(printf '%s\n' "$$pkgs" | grep -v '/integration$$')

test:
	go test -v ./...

test-arch:
	go test -race ./... -count=1

fmt:
	gofmt -s -w .

test-integration:
	(cd integration && go test -race -count=1 ./...)

# NESTED_MODULES lists every Go module below the root. The root module's
# ./... never descends into them, so lint and check-nested-modules visit
# each one explicitly.
NESTED_MODULES := tools/modboundary tools/scaffold tools/provenanceci tools/mcpserver tools/agentcli examples/external-consumer examples/hexagonal examples/deployment services/prreview kafka connect nats rabbitmq watermill grpc integration

# lint is a required gate, so a missing golangci-lint fails it instead of
# silently skipping (a skipped lint is easy to mistake for a passing one).
# Nested modules pick up the root .golangci.yml through golangci-lint's
# parent-directory config lookup.
lint:
	@command -v golangci-lint >/dev/null 2>&1 || { \
		echo "golangci-lint is not installed; see https://golangci-lint.run/docs/welcome/install/"; \
		exit 1; \
	}
	golangci-lint config verify
	golangci-lint run ./...
	@$(MAKE) --no-print-directory lint-nested

# lint-nested lints only the nested modules; CI runs it after the
# golangci-lint action has linted the root module.
lint-nested:
	@for dir in $(NESTED_MODULES); do \
		echo "--- lint $$dir ---"; \
		(cd "$$dir" && golangci-lint run ./...) || exit 1; \
	done

build:
	go build ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...
	@for dir in $(NESTED_MODULES); do \
		echo "--- vuln $$dir ---"; \
		(cd "$$dir" && go run golang.org/x/vuln/cmd/govulncheck@latest ./...) || exit 1; \
	done

check-consumer-boundary:
	./scripts/check-consumer-boundary.sh

check-module-boundary:
	./scripts/check-module-boundary.sh

check-scaffold:
	./scripts/check-scaffold.sh

check-api-compat:
	./scripts/check-api-compat.sh

check-changelog:
	./scripts/check-changelog.sh

check-nested-modules:
	@for dir in $(NESTED_MODULES); do \
		echo "--- $$dir ---"; \
		(cd "$$dir" && go mod tidy -diff && go build ./... && go test ./...) || exit 1; \
	done
	@echo "ok: nested modules ($(NESTED_MODULES)) are tidy and build/test cleanly"

# check-nested-release builds each separately tagged adapter module without
# its replace directive, against the root version its go.mod requires, the
# way a consumer of a tag such as connect/v0.1.0 would. Run it before tagging
# a nested module. MODULES narrows it, e.g. make check-nested-release MODULES=connect
check-nested-release:
	./scripts/check-nested-release.sh $(MODULES)

# release runs a local preflight before tagging: a dirty tree, a non-main
# branch, a local main that has diverged from origin/main, a duplicate tag,
# or a missing CHANGELOG.md section for VERSION all abort before anything
# is tagged or pushed. See docs/planning/... release-process notes and the
# v0.4.0/v0.5.1 incident history for why this exists: a tag pushed to a
# proxy-cached module version is effectively irreversible.
release:
ifndef VERSION
	$(error VERSION is not set. Usage: make release VERSION=v0.2.0)
endif
	@echo "Running release preflight checks for $(VERSION)..."
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "error: working tree is not clean; commit or stash changes before releasing" >&2; \
		exit 1; \
	fi
	@current_branch="$$(git rev-parse --abbrev-ref HEAD)"; \
	if [ "$$current_branch" != "main" ]; then \
		echo "error: on branch '$$current_branch', not 'main'; releases must be tagged from main" >&2; \
		exit 1; \
	fi
	@git fetch --quiet origin main
	@local_head="$$(git rev-parse HEAD)"; \
	remote_head="$$(git rev-parse origin/main)"; \
	if [ "$$local_head" != "$$remote_head" ]; then \
		echo "error: local main ($$local_head) does not match origin/main ($$remote_head); push or pull before releasing" >&2; \
		exit 1; \
	fi
	@if git rev-parse --verify --quiet "refs/tags/$(VERSION)" >/dev/null 2>&1 || \
	   git ls-remote --exit-code --tags origin "refs/tags/$(VERSION)" >/dev/null 2>&1; then \
		echo "error: tag $(VERSION) already exists locally or on origin" >&2; \
		exit 1; \
	fi
	@version_no_v="$${VERSION#v}"; \
	if ! grep -q "^## \[$$version_no_v\]" CHANGELOG.md; then \
		echo "error: CHANGELOG.md has no '## [$$version_no_v]' section; add one before releasing" >&2; \
		exit 1; \
	fi
	@echo "Running required local gates (build, test-arch, lint, check-consumer-boundary, check-module-boundary, check-nested-modules)..."
	$(MAKE) build test-arch lint check-consumer-boundary check-module-boundary check-nested-modules
	@echo "Preflight passed. Creating release $(VERSION)..."
	git tag -a "$(VERSION)" -m "Release $(VERSION)"
	git push origin "$(VERSION)"

proto-gen:
	@command -v protoc >/dev/null 2>&1 || { echo "protoc not found on PATH; see docs/planning/grpc-adapter-guide.md"; exit 1; }
	@command -v protoc-gen-go >/dev/null 2>&1 || { echo "protoc-gen-go not found on PATH (go install google.golang.org/protobuf/cmd/protoc-gen-go@latest)"; exit 1; }
	@command -v protoc-gen-go-grpc >/dev/null 2>&1 || { echo "protoc-gen-go-grpc not found on PATH (go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest)"; exit 1; }
	protoc --go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		examples/deployment/notification/notificationpb/notification.proto
	@echo "Regenerated notificationpb. Review and commit the .pb.go/_grpc.pb.go changes."

publish-godev:
	@echo "Requesting proxy.golang.org to index the latest version..."
	@MODULE="github.com/mediusfy/modulex"; \
	LATEST=$$(git describe --tags --abbrev=0 2>/dev/null || echo "latest"); \
	echo "Fetching $$MODULE@$$LATEST from proxy.golang.org..."; \
	curl -sL "https://proxy.golang.org/$$MODULE/@v/$$LATEST.info" || \
		echo "Note: you can also run: GOPROXY=https://proxy.golang.org GO111MODULE=on go get $$MODULE@$$LATEST"; \
	echo ""; \
	echo "Then visit: https://pkg.go.dev/$$MODULE"
