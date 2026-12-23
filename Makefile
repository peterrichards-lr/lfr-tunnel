.PHONY: sigpipe-ratchet fmt vet test test-locked ui-dist compile-check test-hooks check-contexts check-contexts-live check-workflow-failures check-attribution check-css check-contrast check-i18n check-e2e-names check-bundle-decoration check-mcp-coverage check-html check-status check-alerts check-print check-testids check-load-errors check-privacy check-docs-nav check-docs-fences check-docs-rendered check-doc-links check-docs-routing check-skill-routing check-deprecated-flags check-inspector check-v2-capabilities check-tunnel-grouping check-access-mode-parity verify-release confirm-tap build deploy clean install-hook install-go-guard ops-bin e2e e2e-sso e2e-edge e2e-ui help

VERSION ?= $(shell grep -oE 'Version = "[^"]+"' pkg/config/version.go | cut -d'"' -f2)

# Where `verify-release` looks for the built artefact set to compare a release against. Same
# directory `./bin/lfr-tunnel-ops build` and the release workflow write to.
DIST ?= dist

# What `confirm-tap` reads back. The owner is resolved from this checkout's own remote rather
# than hardcoded, so a fork confirms its own tap; ?= keeps the lookup lazy, so no other target
# pays for it. tap-bucket.yml uses GITHUB_REPOSITORY_OWNER for the same value.
TAP_OWNER ?= $(shell gh repo view --json owner --jq .owner.login 2>/dev/null)
TAP_REPO ?= $(TAP_OWNER)/homebrew-tap
TAP_FILE ?= Formula/lfr-tunnel.rb

# Which gateway, status page and portal a build points at by default. These describe one
# deployment rather than the software, so they are not in the source tree (#1188) -- set
# them in your own environment to bake your deployment's values into your binaries:
#
#   LFT_DEFAULT_SERVER_URL=https://tunnel.example.com make build
#
# Unset is fully supported: the client then asks to be pointed at a gateway instead of
# guessing one, and the status-page and portal hints are simply omitted.
LFT_DEFAULT_SERVER_URL ?=
LFT_DEFAULT_STATUS_PAGE_URL ?=
LFT_DEFAULT_PORTAL_URL ?=
DEPLOYMENT_LDFLAGS = \
	-X lfr-tunnel/pkg/config.DefaultServerURL=$(LFT_DEFAULT_SERVER_URL) \
	-X lfr-tunnel/pkg/config.DefaultStatusPageURL=$(LFT_DEFAULT_STATUS_PAGE_URL) \
	-X lfr-tunnel/pkg/config.DefaultPortalURL=$(LFT_DEFAULT_PORTAL_URL)

# EDR-safe test execution directory (defaults to /private/tmp on macOS to match SentinelOne EDR whitelist, or /tmp / %TEMP% on Linux/Windows)
ifeq ($(OS),Windows_NT)
LFT_TEST_DIR ?= $(subst \,/,$(or $(TMPDIR),$(TEMP),$(TMP),/tmp))
else
LFT_TEST_DIR ?= $(shell [ -d /private/tmp ] && echo /private/tmp || echo /tmp)
endif
# := rather than ?=, because this is the variable the EDR whitelist actually depends on (#1335).
#
# The Go toolchain links every executable inside GOTMPDIR and only then moves it to the -o path,
# so GOTMPDIR -- not -o -- decides where an unsigned binary first appears on disk. With ?=, any
# inherited GOTMPDIR (a shell profile, direnv, an IDE terminal) silently won and the build left
# the whitelist while reporting nothing. LFT_TEST_DIR stays overridable on purpose; GOTMPDIR now
# always follows it.
export GOTMPDIR := $(LFT_TEST_DIR)
TEST_BINARY := $(LFT_TEST_DIR)/lfr-tunnel$(shell go env GOEXE)
# The ops tool is built to bin/ and run from there rather than through `go run` (#1333).
OPS_BINARY := bin/lfr-tunnel-ops$(shell go env GOEXE)

PKG ?= ./...
TEST_FLAGS ?=
# Compile-time flags for the test binary. TEST_FLAGS is passed to the binary at run
# time, so options that must be set when building -- notably -race -- belong here:
#   make test TEST_BUILD_FLAGS=-race
# The binary is still built to and executed from LFT_TEST_DIR, so this stays EDR-safe.
TEST_BUILD_FLAGS ?=


help:
	@echo "Liferay Tunnel Developer Commands:"
	@echo "  make fmt          - Format Go files using gofmt"
	@echo "  make vet          - Run go vet static analysis"
	@echo "  make test         - Run all unit tests (EDR safe via LFT_TEST_DIR=$(LFT_TEST_DIR))"
	@echo "  make e2e          - Run the Docker integration E2E tests"
	@echo "  make e2e-sso      - Run the SSO / Keycloak E2E integration tests"
	@echo "  make e2e-edge     - Run the multi-region edge E2E integration tests"
	@echo "  make e2e-ui       - Run the Playwright UI E2E integration tests"
	@echo "  make build        - Clean and build client and server binaries"
	@echo "  make deploy       - Cross-compile and deploy server binary to VPS"
	@echo "  make clean        - Delete build binaries"
	@echo "  make install-hook - Install the native Git pre-commit and pre-push hooks"
	@echo "  make install-go-guard - Install the PATH shim that keeps go inside the EDR whitelist"
	@echo "  make ops-bin      - Build bin/lfr-tunnel-ops with GOTMPDIR pinned (never a bare go build)"
	@echo "  make help         - Show this help message"
	@echo ""
	@echo "Gates (these run in CI and in the git hooks -- run them before pushing):"
	@echo "  make compile-check     - Build every package, including those with no tests"
	@echo "  make test-hooks        - Run the shell hook/guard test suites"
	@echo "  make check-contexts    - Required status checks must all produce a check run"
	@echo "  make check-contexts-live - As above, verified against live branch protection"
	@echo "  make check-attribution - Commits are attributable"
	@echo "  make check-css         - Portal V2 BEM modifiers have a matching rule"
	@echo "  make check-contrast    - Theme danger colours meet WCAG AA"
	@echo "  make check-i18n        - Portal keys are defined in Language.properties"
	@echo "  make check-e2e-names   - e2e name assertions are not prefixes of other strings"
	@echo "  make check-bundle-decoration - bundle values carry words, not markup or icons"
	@echo "  make check-mcp-coverage - every advertised MCP tool is mentioned by a test"
	@echo "  make check-status      - Portal V2 user statuses match the server's vocabulary"
	@echo "  make check-alerts      - Every admin alert has a toggle in Portal V2"
	@echo "  make check-print       - Print stylesheets only target markup that exists"
	@echo "  make check-testids     - E2E specs only name data-testids that markup renders"
	@echo "  make check-html        - Every HTML document has balanced tags"
	@echo "  make check-load-errors - Portal pages surface a failed data load"
	@echo "  make check-privacy     - Served /privacy covers every PRIVACY.md category"
	@echo "  make check-docs-nav    - Every docs page is in mkdocs nav or explicitly excluded"
	@echo "  make check-docs-fences - No markdown code fence is left open"
	@echo "  make check-doc-links   - Every docs link in source resolves to a real file/heading"
	@echo "  make check-docs-routing - Every docs page is reachable from a landing page"
	@echo "  make check-skill-routing - Every skill is routed from AGENTS.md and every link to one resolves"
	@echo "  make check-deprecated-flags - No user-visible string names a deprecated flag"
	@echo "  make check-inspector   - Inspector page functions behave (executed, not grepped)"
	@echo "  make check-v2-capabilities - Portal V2 keeps every capability it was fixed to have"
	@echo "  make check-tunnel-grouping - Portal V2 groups a client's tunnels into one row"
	@echo "  make check-access-mode-parity - The Inspector, Portal V2 and the server agree on access modes"
	@echo "  make check-docs-rendered - Built site consumed the markup the source intends (needs a build)"
	@echo "  make nolint-ratchet    - //nolint:errcheck suppressions have not grown"
	@echo "  make sigpipe-ratchet   - pipefail + grep -q pipelines have not grown"
	@echo "  make home-isolation    - tests never read the developer's real home directory"
	@echo "  make check-branches    - Report stale remote branches"
	@echo "  make prune-branches    - Delete merged remote branches"
	@echo "  make check-workflow-failures - Report workflows failing repeatedly on master"
	@echo "  make verify-release    - Re-check a published release carries every built artefact"
	@echo "  make confirm-tap       - Re-check the Homebrew tap advertises a released version"

fmt:
	gofmt -w .

vet:
	go vet ./...

# Branches whose work has landed (#1528). CONTRIBUTING.md has always said to delete them as they
# merge; nothing ran it, and the checkout reached 271 branches and 6 stale worktrees. Reports by
# default and fails only once the pile is over a threshold, so it nags when it matters. Refuses
# to touch master or checksums in code rather than in prose -- deleting checksums breaks the
# portal's checksum delivery silently.
check-branches:
	@./scripts/check-stale-branches.sh

prune-branches:
	@./scripts/check-stale-branches.sh --delete

# Ceiling on suppressed errcheck findings (#1331). Runs in CI's Lint & Format Check job as of
# #1498 -- until then it was wired nowhere, and the count drifted five over the ceiling without
# anything failing.
nolint-ratchet:
	@./scripts/check-nolint-ratchet.sh

# Ceiling on `producer | grep -q` under pipefail, which can report the opposite of the truth
# (#2290). Runs beside nolint-ratchet in CI's Lint & Format Check.
sigpipe-ratchet:
	@./scripts/check-sigpipe-ratchet.sh

# Every package whose tests resolve os.UserHomeDir() isolates it, so the suite does not read the
# developer's own ~/.lfr-tunnel (#1798). Runs in CI's Lint & Format Check job too.
home-isolation:
	@./scripts/check-test-home-isolation.sh

# Asserts that the toolchain will really link inside the whitelisted directory, rather than
# assuming it (#1335). The macOS default is resolved by an existence test, so a missing
# /private/tmp would otherwise fall through to /tmp and compile outside the whitelist while
# reporting success -- the exact "looks configured, is not working" shape this repo keeps hitting.
edr-guard:
	@mkdir -p $(LFT_TEST_DIR)
	@if [ "$$(go env GOTMPDIR)" != "$(LFT_TEST_DIR)" ]; then \
		echo "EDR GUARD FAILED: go will link in [$$(go env GOTMPDIR)], not [$(LFT_TEST_DIR)]."; \
		echo "Every executable is written inside that directory before it is moved to -o,"; \
		echo "so building now would drop an unsigned binary outside the EDR whitelist."; \
		exit 1; \
	fi
	@if [ ! -d "$(LFT_TEST_DIR)" ]; then \
		echo "EDR GUARD FAILED: [$(LFT_TEST_DIR)] does not exist."; \
		exit 1; \
	fi
	@if [ "$$(uname)" = "Darwin" ] && [ -d /private/tmp ] && [ "$(LFT_TEST_DIR)" != "/private/tmp" ]; then \
		echo "EDR GUARD FAILED: on macOS the whitelist is the literal path /private/tmp,"; \
		echo "but LFT_TEST_DIR resolved to [$(LFT_TEST_DIR)]."; \
		echo "/tmp is a symlink to the same directory, but the whitelist matches on the path"; \
		echo "as written, so the two are not interchangeable here."; \
		exit 1; \
	fi

# The test loop below only ever compiles packages that have test files, because `go list` is
# filtered on TestGoFiles. A package with no _test.go never reaches `go test -c`, so its compile
# errors are invisible and `make test` exits 0 on a tree that does not build (#1556). Four
# packages are in that position today, `cmd/lfr-tunnel-ops` among them.
#
# `go build` with multiple packages compiles and DISCARDS the objects -- it writes no executable
# -- so this is a typecheck rather than a build step. It still links inside GOTMPDIR, which is
# why it depends on edr-guard rather than running as a bare recipe line.
compile-check: edr-guard
	@echo "Checking every package compiles, including those with no tests..."
	@go build ./...

# Serialised through the lock because TEST_BINARY is a fixed absolute path shared by every
# worktree and clone -- concurrent runs deleted each other's binary and reported it as a test
# failure (#1714). compile-check stays a prerequisite of test, not of test-locked, so it is
# still guaranteed to run and does not hold the lock while it builds.
test: compile-check
	@./scripts/with-test-lock.sh $(MAKE) --no-print-directory test-locked

# Internal: the body of `test`, run while holding the lock. Use `make test`.
test-locked:
	@for pkg in $$(go list -f '{{if .TestGoFiles}}{{.ImportPath}}{{end}}' $(PKG)); do \
		rm -f $(TEST_BINARY); \
		go test -c $(TEST_BUILD_FLAGS) -o $(TEST_BINARY) $$pkg || exit 1; \
		if [ ! -f $(TEST_BINARY) ]; then \
			echo "FAILED: $$pkg has test files but no binary was produced at $(TEST_BINARY)."; \
			echo "Nothing ran for this package. If another test run is active it removed the"; \
			echo "binary -- that is #1714, and it is not a failure of the code under test."; \
			exit 1; \
		fi; \
		(cd "$$(go list -f '{{.Dir}}' $$pkg | tr '\\' '/')" && $(TEST_BINARY) $(TEST_FLAGS)) || exit 1; \
	done
	@rm -f $(TEST_BINARY)

clean:
	rm -rf bin

# The UI build lives here on its own so `deploy` can invoke exactly this rule rather than
# depending on someone having run `make build` at some point in the past. That dependency is
# what shipped a 12-day-old portal v2 to production in #1632: ui-dist is gitignored and embedded
# via //go:embed, so the portal that ships is a function of when the operator last built, not of
# the commit being deployed.
ui-dist:
	@echo "Building UI..."
	@# The fallback used to name a pnpm store path with exact transitive versions in it --
	@# node_modules/.pnpm/vite@8.1.5_@types+node@24.13.3/... -- while ui/package.json declares
	@# "^8.1.1" and "^24.13.2". The next install resolving a new patch of either moved the
	@# directory and broke the fallback, and it only runs on machines without pnpm on PATH,
	@# which is exactly where nobody would notice (#1330).
	@#
	@# corepack ships with Node 16.9+ and is the supported way to get pnpm without installing
	@# it globally, so it covers the same case without pinning anything.
	@cd ui && \
	if command -v pnpm >/dev/null 2>&1; then \
		pnpm install && pnpm run build; \
	elif command -v corepack >/dev/null 2>&1; then \
		corepack pnpm install && corepack pnpm run build; \
	else \
		echo "Neither pnpm nor corepack found. Install pnpm, or Node 16.9+ for corepack."; \
		exit 1; \
	fi
	rm -rf pkg/server/ui-dist
	cp -r ui/dist pkg/server/ui-dist
	@# ui/dist has no .gitkeep, so the two lines above delete a TRACKED file on every build
	@# and leave it staged for whoever next runs `git commit -a` (#1511). Losing it means a
	@# fresh clone has no pkg/server/ui-dist/ at all and `//go:embed ui-dist/*` stops
	@# compiling -- and CI cannot catch that, because every job creates the directory itself
	@# before building.
	@#
	@# Restored here rather than by narrowing the rm to `ui-dist/*`, which spares the dotfile
	@# only because `*` does not match it in sh -- true by accident, and undone by the next
	@# person who tidies that line.
	touch pkg/server/ui-dist/.gitkeep

build: clean ui-dist
	mkdir -p bin
	go build -ldflags="-s -w $(DEPLOYMENT_LDFLAGS) -X lfr-tunnel/pkg/config.Version=$(VERSION)" -trimpath -o bin/lfr-tunnel ./cmd/lfr-tunnel
	go build -ldflags="-s -w $(DEPLOYMENT_LDFLAGS) -X lfr-tunnel/pkg/config.Version=$(VERSION)" -trimpath -o bin/lfr-tunneld ./cmd/lfr-tunneld

# Built and then executed, never `go run` (#1333). go run links the binary inside GOTMPDIR and
# executes it from there, which is precisely the unsigned-binary-in-a-temp-directory shape the
# local EDR quarantines -- and this one goes on to open SSH, AWS and Route53 connections, which
# is what makes it look malicious rather than merely unknown.
#
# The repo already forbade this pattern in three other places; only the Makefile disagreed.
# One place builds the ops tool, and it is a target rather than a documented `go build` (#1859).
# AGENTS.md and the edr-constraints skill used to prescribe `go build -o bin/lfr-tunnel-ops`
# directly. That advice is right about `go run` and wrong about safety: run outside make it
# inherits no GOTMPDIR, so it links into /var/folders regardless of -o -- the exact misreading
# #1337 exists to kill, still live in the docs one step from where it was fixed.
ops-bin: edr-guard
	@go build -o $(OPS_BINARY) ./cmd/lfr-tunnel-ops

deploy: ops-bin
	@$(OPS_BINARY) deploy

e2e:
	@./scripts/run-e2e.sh standard

e2e-sso:
	@./scripts/run-e2e.sh sso

e2e-edge:
	@./scripts/run-e2e.sh edge

e2e-ui:
	@./scripts/run-e2e-ui.sh

# Installs hook SHIMS that exec the scripts in the working tree (#1425). It used to copy them, so
# every edit was inert until each person re-ran this -- silently, since a stale hook's output is
# indistinguishable from a current one. The attribution guard added in #1384 ran for nobody who
# had not reinstalled since.
#
# pre-commit is the fast, irreversible-only set; pre-push carries vet, tests and the conditional
# UI build (#1343). They go together: installing one leaves a gap rather than a slow hook.
#
# The destination is resolved with `git rev-parse --git-path hooks` rather than hardcoded to
# `.git/hooks` (#1377). In a linked worktree `.git` is a FILE, not a directory, so the old
# hardcoded path failed outright with "cp: .git/hooks/pre-commit: Not a directory" -- leaving a
# worktree with NO hooks installed, which is worse than a slow one. Hooks live in the common
# gitdir and are shared across worktrees, which is what rev-parse resolves to.
HOOKS_DIR = $(shell git rev-parse --git-path hooks)

install-hook:
	@./scripts/install-hook-shim.sh

# Installs scripts/edr-go-wrapper.sh as `go` on PATH ahead of the real toolchain (#1860).
#
# A copy rather than a symlink into the worktree: this guard must keep working while a branch is
# checked out that predates it, and while the repo is not mounted at all. The hook shims make the
# opposite choice on purpose -- they must follow the branch (#1425) -- so the reasoning is spelt
# out here rather than assumed to match.
install-go-guard:
	@./scripts/install-go-guard.sh

# Tests the hook and guard scripts themselves (#1377, #1395, #1402). Fast: the stubbed cases
# need no Docker, and only the end-to-end cases do. Not part of `test`, which is the Go suite.
test-hooks:
	@./tests/hooks/test-scan-staged-secrets.sh
	@./tests/hooks/test-edr-guard.sh
	@./tests/hooks/test-edr-deny-list.sh
	@./tests/hooks/test-edr-bash-guard.sh
	@./tests/hooks/test-go-guard.sh
	@./tests/hooks/test-shell-portability.sh
	@./tests/hooks/test-drain-and-wait.sh
	@./tests/hooks/test-geoip-update.sh
	@./tests/hooks/test-gateway-units.sh
	@./tests/hooks/test-check-staged-prettier.sh
	@./tests/hooks/test-hook-shim.sh
	@./tests/hooks/test-build-keeps-tracked-files.sh
	@./tests/hooks/test-stale-branches.sh
	@./tests/hooks/test-pull-images.sh
	@./tests/hooks/test-closing-refs.sh
	@./tests/hooks/test-e2e-accessible-names.sh
	@./tests/hooks/test-bundle-decoration.sh
	@./tests/hooks/test-mcp-tool-coverage.sh
	@./tests/hooks/test-standalone-page-locale.sh
	@./tests/hooks/test-compile-check.sh
	@./tests/hooks/test-test-lock.sh
	@./tests/hooks/test-make-help-covers-targets.sh
	@./tests/hooks/test-gate-anti-vacuity.sh
	@./tests/hooks/test-decisions-integrity.sh
	@./tests/hooks/test-sigpipe-ratchet.sh
	@./tests/hooks/test-privacy-disclosures.sh
	@./tests/hooks/test-gate-fires.sh
	@./tests/hooks/test-install-paths.sh
	@./tests/hooks/test-install-ldm-link.sh
	@./tests/hooks/test-install-rc-path.sh
	@./tests/hooks/test-e2e-teardown.sh
	@./tests/hooks/test-e2e-ui-containerised.sh
	@./tests/hooks/test-status-vocabulary.sh
	@./tests/hooks/test-alert-vocabulary.sh
	@./tests/hooks/test-alerts-hook-titles.sh
	@./tests/hooks/test-ci-runs-every-gate.sh
	@./tests/hooks/test-tap-bucket.sh
	@./tests/hooks/test-tap-version-confirmation.sh
	@./tests/hooks/test-release-completeness.sh
	@./tests/hooks/test-release-asset-verification.sh
	@./tests/hooks/test-ci-path-filter.sh
	@./tests/hooks/test-print-selectors.sh
	@./tests/hooks/test-spec-testids.sh
	@./tests/hooks/test-load-failure-gate.sh
	@./tests/hooks/test-outage-visibility.sh
	@./tests/hooks/test-watchdog-spool.sh
	@./tests/hooks/test-power-hook-credentials.sh
	@./tests/hooks/test-ci-hook-gate.sh
	@./tests/hooks/test-ci-docs-gate.sh
	@./tests/hooks/test-mkdocs-nav.sh
	@./tests/hooks/test-ci-platform-matrix.sh
	@./tests/hooks/test-ci-suite-legs.sh
	@./tests/hooks/test-ci-runner-retry.sh
	@./tests/hooks/test-coverage-signal.sh
	@./tests/hooks/test-install-script.sh
	@./tests/hooks/test-install-in-place.sh
	@./tests/hooks/test-install-dir-case.sh
	@./tests/hooks/test-install-ps1-path.sh
	@./tests/hooks/test-required-contexts-mirror.sh
	@./tests/hooks/test-required-contexts-concurrency.sh
	@./tests/hooks/test-setup-go-check-latest.sh
	@./tests/hooks/test-skill-routing.sh
	@./tests/hooks/test-workflow-failure-alert.sh
	@./tests/hooks/test-css-modifiers.sh
	@./tests/hooks/test-theme-tokens.sh
	@./tests/hooks/test-v1-usage-parity.sh
	@./tests/hooks/test-html-balance.sh
	@./tests/hooks/test-edge-real-ip-provisioning.sh
	@./tests/hooks/test-nested-worktree-scope.sh
	@./tests/hooks/test-pre-push-range.sh
	@./tests/hooks/test-gate-scope-boundaries.sh

# The pre-merge CI-configuration gate (#1391). Worth a target rather than only a path to type:
# the whole point of this check is being run BEFORE pushing, and a check nobody can invoke
# conveniently is a check nobody invokes. Also makes the script reachable from the Makefile,
# which is how tests/hooks/test-shell-portability.sh discovers what must stay bash 3.2 clean.
check-contexts:
	@./scripts/check-required-contexts.sh

# The same gate, with the mirror actually compared against master's live required contexts
# instead of only reported as unverified (#1729). Separate target because it needs a token
# that can read branch protection, which neither CI's GITHUB_TOKEN nor an offline pre-push
# run has -- so `check-contexts` must stay able to pass without it, and this one must not.
check-contexts-live:
	@./scripts/check-required-contexts.sh --verify-mirror

# Replays the master-only / scheduled workflow failure sweep (#1730) without creating or
# closing anything, so its verdicts can be inspected against live run history before trusting
# the scheduled job. Also what puts the detector in the bash 3.2 portable set.
check-workflow-failures:
	@./scripts/detect-workflow-failure-streak.sh --dry-run

# Replays the release workflow's final gate against a published release (#2203). The workflow
# cannot be re-run -- it triggers only on a tag push and a tag cannot be re-pushed -- so
# answering "is this release actually complete?" otherwise means reading a two-minute job log
# and comparing asset lists by hand, which is what #2203 cost. Defaults to the version in the
# tree and the dist/ produced by `./bin/lfr-tunnel-ops build`:
#
#   make verify-release                              # the current version, against dist/
#   make verify-release VERSION=v1.48.52 DIST=dist
#
# Also what puts the script in the bash 3.2 portable set (tests/hooks/test-shell-portability.sh
# derives that set from what make and the git hooks invoke).
verify-release:
	@./scripts/verify-release-assets.sh "$(VERSION)" "$(DIST)"

# Replays tap-bucket.yml's post-push confirmation against the live tap (#2204). Read-only: it
# polls the contents API and, only if that never agrees, reads the formula at the branch head to
# say whether a push failed or a cache is merely behind. Answering that by hand means comparing
# a cached web view against the repository's commit list, which is exactly the confusion the
# single inline read created.
#
#   make confirm-tap                                   # the version in the tree
#   make confirm-tap VERSION=v1.48.52
#   make confirm-tap TAP_REPO=me/scoop-bucket TAP_FILE=lfr-tunnel.json
#
# Also what puts the script in the bash 3.2 portable set (tests/hooks/test-shell-portability.sh
# derives that set from what make and the git hooks invoke).
confirm-tap:
	@./scripts/confirm-tap-version.sh "$(TAP_REPO)" "$(TAP_FILE)" "$(VERSION)"

# Same reasoning as check-contexts above: a gate with no convenient invocation is a gate
# nobody runs, and being make-reachable is what puts it in the bash 3.2 portable set.
check-attribution:
	@./scripts/check-commit-attribution.sh

# Catches a Portal V2 BEM modifier class that is used but has no CSS rule (#1383). Node
# rather than shell because it has to parse both TSX and CSS; the bash 3.2 rule in
# AGENTS.md covers .sh files, so this one is outside that constraint by construction.
check-css:
	@node scripts/check-css-modifiers.cjs

# The user status vocabulary lived in six places and was checked in none, so #1830 added one and
# the portal did not learn it (#1847, #1851). Compares rather than documents.
check-alerts:
	@node scripts/check-alert-vocabulary.cjs

check-status:
	@node scripts/check-status-vocabulary.cjs

check-print:
	@node scripts/check-print-selectors.cjs

# The mirror image of check-print, one corpus over (#1974). An E2E assertion keyed on a
# data-testid -- `expect(locator('[data-testid="geo-attribution"]')).toHaveCount(0)` -- is
# satisfied just as well by the testid having been renamed out of ui/src as by the element
# being absent, so it goes permanently green on the day it should go red. The behavioural
# control needs a geo-IP database the E2E stack deliberately does not ship, which is #1779's
# condition for a gate being the right answer instead of a better test.
check-testids:
	@node scripts/check-spec-testids.cjs

# Checks every theme's danger colours against WCAG AA (#1458). Discovers theme files
# rather than listing them, so a theme added later is covered without touching this.
check-contrast:
	@node scripts/check-theme-contrast.cjs

# Catches an i18n key used by either portal that has no entry in Language.properties, and a
# locale bundle that has drifted from the English one (#1701). Same shape as check-css: the
# inline English fallback hides the gap from whoever added the string, so only a gate finds it.
check-i18n:
	@node scripts/check-i18n-keys.cjs

# Catches an e2e name assertion that is a strict PREFIX of a different shipped string (#2311).
# Playwright matches `name` as a substring unless exact: true, so `name: 'Primary'` passed
# against both the untranslated fallback and the shipped "Primary Navigation" -- the three
# landmark specs could not tell whether the i18n mechanism had run at all.
check-e2e-names:
	@python3 scripts/check-e2e-accessible-names.py

# Catches a translated value carrying DECORATION rather than words (#2327): markup, which renders
# only where the consumer uses innerHTML, and a leading icon the view already draws, which shows
# the user two. Both reported from the live Gateway Maintenance page in V2.
check-bundle-decoration:
	@python3 scripts/check-bundle-decoration.py

check-mcp-coverage:
	@./scripts/check-mcp-tool-coverage.sh

# Catches an HTML document whose tags do not balance (#1791). Nothing else in this repo can:
# it is not a parse error, *.html is in .prettierignore, and the browser silently recovers
# into a DIFFERENT DOM -- which is how #1785 shipped a System Settings tab with no reachable
# Save button, and how #dashboard-shell went unclosed for months. Node rather than shell
# because it needs a tag stack, so the bash 3.2 rule in AGENTS.md does not apply to it.
check-html:
	@node scripts/check-html-balance.mjs

# A page that logs a failed load and carries on renders as if it succeeded -- an empty table that
# reads as "no results", or a settings form showing React's initial state (#1868).
check-load-errors:
	@node scripts/check-load-failure-surfaced.cjs

# The served /privacy page is a SECOND privacy text -- hand-written prose in five languages, no
# i18n keys, so check-i18n cannot see it. It fell behind PRIVACY.md twice (#1894's §1.D and
# #1955's §1.E) and the second time users had already re-consented to a disclosure absent from the
# page they would open to read it (#1954). Compares §1's subsections against the templates'
# data-disclosure markers; structure only, not prose.
check-privacy:
	@node scripts/check-privacy-disclosures.cjs

# A page under docs/ that is in no nav: entry still builds and deploys -- it is just unreachable
# except by direct URL or site search, and mkdocs reports that as INFO, so --strict passes
# (#1918). docker_hub_readme.md had been in that state since #94. The exclusion list lives in
# mkdocs.yml as `# nav-exclude: <path> -- <reason>` comments, so a page deliberately off the site
# can be told apart from one that was forgotten.
check-docs-nav:
	@node scripts/check-mkdocs-nav.cjs

# An unclosed fence swallows everything below it, so a heading silently stops being a heading:
# `### 3.4. Configure Nginx Maintenance Mode` rendered as a bash comment and vanished from the
# table of contents, with every gate green (#2081).
check-docs-fences:
	@python3 scripts/check-docs-fences.py

# A link printed by the binary is documentation too. pkg/config/metadata.go held an anchor no
# heading has ever matched, and the gateway serves it to the portal as a live href (#2081).
check-doc-links:
	@python3 scripts/check-doc-links.py

# A page no landing page names is reachable only by site search (#2081).
check-docs-routing:
	@python3 scripts/check-docs-routing.py

# A skill AGENTS.md does not route is invisible to every agent that does not read
# .claude/skills, and a link to a renamed skill resolves to nothing (#2363).
check-skill-routing:
	@python3 scripts/check-skill-routing.py

# A deprecated flag still works, so a string naming one breaks nothing and tells nobody (#2090).
check-deprecated-flags:
	@python3 scripts/check-deprecated-flag-strings.py

# Runs functions from dashboard.html against a DOM stub. Every other gate on that page reads it
# as text, and text cannot throw -- which is how a ReferenceError that blanked the whole Settings
# tab reached CI twice (#2094).
check-inspector:
	@node scripts/check-inspector-behaviour.cjs

# Was check-portal-parity (#2101), which required every capability in both arms. Decision 0007
# froze V1 as an admin-only fallback, so #2529 kept only V2's half: a capability V2 was fixed to
# have must not quietly disappear.
check-v2-capabilities:
	@node scripts/check-v2-capabilities.cjs

# A client that maps several ports gets one lease per port, so it occupied one ROW per port --
# repeating the node, the client and the status, which describe the client and not the port
# (#2129). V2 only since #2529; V1 is frozen.
check-tunnel-grouping:
	@node scripts/check-tunnel-grouping.cjs

# The Inspector, Portal V2 and the server's missingAccessControlValue agree on every access mode
# (#2155, #2156). V1 is no longer read (#2529).
check-access-mode-parity:
	@node scripts/check-access-mode-parity.cjs

# Checks the BUILT output, so it needs a site to look at. CI builds to _site; locally, point it
# at whatever you built:  make check-docs-rendered SITE=site
SITE ?= _site
check-docs-rendered:
	@python3 scripts/check_docs_rendered.py $(SITE)

