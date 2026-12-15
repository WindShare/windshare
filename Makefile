# Local gates consume the developer's installed toolchain and the committed
# production module graph, so validation cannot mutate tool versions or inherit
# an ambient workspace.
override GOTOOLCHAIN := local
override GOWORK := off
export GOTOOLCHAIN GOWORK

PUBLIC_TARGETS := ci ci-parallel ci-full check hygiene sloc workflow-lint lint vet short-go race coverage vectors vectors-update rust desktop-check web e2e browser browser-weekly gopls long-go
include scripts/ci/ci-gates.mk

INTERNAL_TARGETS := browser-weekly-supplement $(CI_PARALLEL_LANES)
COMPOSITE_TARGETS := ci ci-parallel ci-full browser-weekly $(CI_PARALLEL_LANES)
PORTABLE_TARGETS := rust desktop-check
PLATFORM_TARGETS := $(filter-out $(COMPOSITE_TARGETS) $(PORTABLE_TARGETS),$(PUBLIC_TARGETS) $(INTERNAL_TARGETS))

# rustup run fails when stable is missing instead of installing it during a gate.
# Bound Cargo workers because two other CI lanes can be active at the same time.
RUST_CARGO := rustup run stable cargo
RUST_WORKSPACE := relay-rust
RUST_BUILD_JOBS := 2
RUST_COVERAGE_MIN := 60
RUST_COVERAGE_PACKAGE_MIN := 50

ifeq ($(OS),Windows_NT)
RUN_PLATFORM_GATE = pwsh -NoLogo -NoProfile -NonInteractive -File scripts/ci/windows/$@.ps1
else
RUN_PLATFORM_GATE = bash scripts/ci/linux/$@.sh
endif

# Gate order is part of the default local feedback contract. The explicit
# ci-parallel target delegates only the three reviewed resource-domain lanes to
# a separate make instance; arbitrary `make -j` combinations remain serialized.
.NOTPARALLEL:
.DEFAULT_GOAL := ci
.PHONY: $(PUBLIC_TARGETS) $(INTERNAL_TARGETS)

ci: $(CI_GATES)
	@echo "ci: all production source gates passed"

ci-parallel:
	+@$(MAKE) --no-print-directory -j$(words $(CI_PARALLEL_LANES)) -f scripts/ci/ci-parallel.mk ci-parallel

ci-parallel-runtime: $(CI_PARALLEL_RUNTIME_GATES)
	@echo "ci-parallel: runtime lane passed"

ci-parallel-web: $(CI_PARALLEL_WEB_GATES)
	@echo "ci-parallel: web lane passed"

ci-parallel-static: $(CI_PARALLEL_STATIC_GATES)
	@echo "ci-parallel: static lane passed"

# `browser` runs `test:browser:smoke` followed by `test:browser:contract:short`.
# The ordinary CI therefore owns both Chromium short lanes; reusing only the
# weekly supplement covers the remaining current-host gates without rerunning
# either ordinary Chromium project. Standalone Cloudflare Worker checks
# (Miniflare and live smoke) stay outside `ci-full` so core local gates do not
# require `worker-build` or Wrangler/Miniflare dependencies.
ci-full: ci long-go browser-weekly-supplement
	@echo "ci-full: all current-host source gates passed"

browser-weekly: browser browser-weekly-supplement
	@echo "browser-weekly: all gates passed"

check: rust desktop-check

# Cargo owns its bounded workers; MSYS Make's jobserver handles cannot be used by
# native Windows Cargo. Keep scheduler state out of this leaf gate on all hosts
# without GNU Make 3.82+ `private` syntax so stock macOS Make 3.81 works too.
rust: export MAKEFLAGS :=
rust: export MFLAGS :=
rust: export CARGO_MAKEFLAGS :=
rust:
	@echo "== rust =="
	cd $(RUST_WORKSPACE) && $(RUST_CARGO) fmt --all -- --check
	cd $(RUST_WORKSPACE) && $(RUST_CARGO) clippy --workspace --all-targets --locked --jobs $(RUST_BUILD_JOBS) -- -D warnings
	node --test scripts/ci/rust/*.test.mjs
	node scripts/ci/rust/check-coverage.mjs "$(RUST_WORKSPACE)" $(RUST_COVERAGE_MIN) $(RUST_COVERAGE_PACKAGE_MIN) $(RUST_BUILD_JOBS)
	cd $(RUST_WORKSPACE) && $(RUST_CARGO) test --workspace --doc --locked --jobs $(RUST_BUILD_JOBS)
	cd $(RUST_WORKSPACE) && $(RUST_CARGO) clippy -p windshare-relay-cloudflare -p windshare-network-authority --target wasm32-unknown-unknown --locked --jobs $(RUST_BUILD_JOBS) -- -D warnings
	cd $(RUST_WORKSPACE) && $(RUST_CARGO) build -p windshare-relay-core -p windshare-relay-cloudflare -p windshare-network-authority --target wasm32-unknown-unknown --locked --jobs $(RUST_BUILD_JOBS)
	@echo "== rust: PASS =="

# Native UI dependencies have their own workspace and CI cache. Staging uses
# Cargo artifact messages because intermediate directory layouts are private.
DESKTOP_BUILD = $(RUST_CARGO) build --manifest-path desktop/Cargo.toml --locked --jobs $(RUST_BUILD_JOBS) $(DESKTOP_CARGO_ARGS)
.PHONY: desktop desktop-preview desktop-package

desktop-package: export CARGO_BUILD_JOBS := $(RUST_BUILD_JOBS)
desktop-package:
	node desktop/package.mjs release $(RUST_CARGO)

desktop:
	node desktop/build.mjs $(DESKTOP_BUILD) -- $(DESKTOP_ARGS)

desktop-preview:
	node desktop/build.mjs $(DESKTOP_BUILD) -- --preview $(DESKTOP_ARGS)

ifeq ($(OS),Windows_NT)
# Dispatch tests exercise the bootstrap with a missing runtime. Enabling the
# entire installer would also make cargo test link the runtime DLL.
desktop-check: DESKTOP_TEST_FEATURES := --features windshare-desktop/windows-bootstrap
endif
desktop-check: export MAKEFLAGS :=
desktop-check: export MFLAGS :=
desktop-check: export CARGO_MAKEFLAGS :=
desktop-check:
	$(RUST_CARGO) fmt --manifest-path desktop/Cargo.toml --all -- --check
	$(RUST_CARGO) clippy --manifest-path desktop/Cargo.toml --workspace --all-targets --all-features --locked --jobs $(RUST_BUILD_JOBS) -- -D warnings
	$(RUST_CARGO) test --manifest-path desktop/Cargo.toml --workspace --locked --jobs $(RUST_BUILD_JOBS) $(DESKTOP_TEST_FEATURES)
	node --test "desktop/*.test.mjs" "desktop/install/**/*.test.mjs"
	node desktop/build.mjs $(DESKTOP_BUILD)

$(PLATFORM_TARGETS):
	$(RUN_PLATFORM_GATE)
