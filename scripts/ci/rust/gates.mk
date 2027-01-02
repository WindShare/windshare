# rustup run fails when stable is missing instead of installing it during a gate.
RUST_CARGO := rustup run stable cargo
RUST_WORKSPACE := relay-rust
# The root scheduler supplies a smaller budget when other local gates share the host.
ifndef RUST_BUILD_JOBS
RUST_BUILD_JOBS := $(shell node -p "require('node:os').availableParallelism()")
endif
RUST_COVERAGE_MIN := 60
RUST_COVERAGE_PACKAGE_MIN := 50

.PHONY: rust desktop-check desktop-check-fmt desktop-check-rust desktop-check-installers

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
	cd $(RUST_WORKSPACE) && $(RUST_CARGO) clippy -p windshare-relay-cloudflare -p windshare-network-authority -p windshare-relay-pairing --features windshare-relay-pairing/hibernation --target wasm32-unknown-unknown --locked --jobs $(RUST_BUILD_JOBS) -- -D warnings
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
desktop-check-rust: DESKTOP_TEST_FEATURES := --features windshare-desktop/windows-bootstrap
endif
desktop-check desktop-check-fmt desktop-check-rust: export MAKEFLAGS :=
desktop-check desktop-check-fmt desktop-check-rust: export MFLAGS :=
desktop-check desktop-check-fmt desktop-check-rust: export CARGO_MAKEFLAGS :=
# Only the dedicated runner uses -j2. Both prerequisites must pass before
# staging, and the root Makefile retains the local serial order.
desktop-check: desktop-check-rust desktop-check-installers
	node desktop/build.mjs $(DESKTOP_BUILD)

# A format error should fail immediately, without waiting for installer tests.
desktop-check-fmt:
	$(RUST_CARGO) fmt --manifest-path desktop/Cargo.toml --all -- --check

desktop-check-rust: desktop-check-fmt
	@echo "event=desktop_check_started operation=rust jobs=$(RUST_BUILD_JOBS)"
	$(RUST_CARGO) clippy --manifest-path desktop/Cargo.toml --workspace --all-targets --all-features --locked --jobs $(RUST_BUILD_JOBS) -- -D warnings
	$(RUST_CARGO) test --manifest-path desktop/Cargo.toml --workspace --locked --jobs $(RUST_BUILD_JOBS) $(DESKTOP_TEST_FEATURES)

desktop-check-installers: desktop-check-fmt
	@echo "event=desktop_check_started operation=installers"
	node --test "desktop/*.test.mjs" "desktop/install/**/*.test.mjs"
