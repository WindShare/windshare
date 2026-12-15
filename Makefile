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

# Bound Cargo workers because two other local CI lanes can be active at once.
RUST_BUILD_JOBS := 2
include scripts/ci/rust/gates.mk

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

$(PLATFORM_TARGETS):
	$(RUN_PLATFORM_GATE)
