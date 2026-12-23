#!/usr/bin/env bash
# ci-suite-legs.sh — decide, per Test Suite leg, whether it runs the suite and why not (#2740)
#
# Called by the `changes` job in .github/workflows/ci.yml. Prints ONE line of JSON, for
# $GITHUB_OUTPUT as `suite_legs=<json>`:
#
#   {"ubuntu-latest":{"run":true,"why":""},"macos-latest":{"run":false,"why":"..."},...}
#
# The test job reads it twice, and both reads must agree, which is why it is decided here once
# rather than written as two expressions in ci.yml:
#
#   * RUN_SUITE -- whether the leg's steps run the suite.
#   * runs-on  -- a leg that runs the suite gets its own OS; a no-op leg runs on ubuntu-latest.
#
# The second read is the point of #2740. A no-op leg used to ask for its own OS anyway, so when
# the hosted macOS arm64 runners ran short (22-23 Dec 2026) a docs-only PR still queued 15
# minutes for a Mac to print one line, was cancelled, and failed CI Gate. The leg still REPORTS
# under its own name -- the matrix value names the check run, runs-on does not -- so the
# required `Test Suite (macos-latest)` context is always produced (#1380, #1365).
#
# Inputs, all from the environment:
#   GO                  "true" when Go-relevant paths changed (the `go` filter output)
#   PLATFORM_SENSITIVE  "true" when the diff could behave differently per OS
#   MAC_SENSITIVE       "true" when the diff touches darwin-specific code (#2748); narrower,
#                       and consulted for the macOS leg only
#   EVENT_NAME          github.event_name
#   PR_AUTHOR           github.event.pull_request.user.login (empty when not a PR)
#   ACTOR               github.actor -- whose push triggered the run; a re-run keeps it
#
# Dependabot: on a pull_request opened by Dependabot AND triggered by Dependabot's own push,
# the macOS leg is a no-op. Every check a bad bump could fail has run on Ubuntu and Windows,
# and the master push after the merge runs the full macOS leg. Both conditions, so a commit
# anyone else pushes to a Dependabot branch gets the ordinary rules. Windows is unaffected.
# Covers every Dependabot ecosystem, github-actions bumps included. github.actor survives a
# re-run and @dependabot rebase/recreate; Update branch or close+reopen by a person makes that
# person the actor, so the leg needs a real Mac again (fail safe).
#
# FAIL OPEN, like the rest of the filter: an input that is not exactly "true"/"false" counts
# as "true", so a malformed value runs more, never less.
#
# Kept to bash 3.2 (see AGENTS.md): no associative arrays, no mapfile, no ${var^^}.
set -euo pipefail

is_false() { [ "${1:-}" = "false" ]; }

GO="${GO:-true}"
PLATFORM_SENSITIVE="${PLATFORM_SENSITIVE:-true}"
MAC_SENSITIVE="${MAC_SENSITIVE:-true}"
EVENT_NAME="${EVENT_NAME:-}"
PR_AUTHOR="${PR_AUTHOR:-}"
ACTOR="${ACTOR:-}"

DEPENDABOT="dependabot[bot]"

# leg <os> -> prints "true" or the reason it is a no-op
leg() {
  os="$1"
  if is_false "$GO"; then
    echo "No Go, Makefile, script, workflow, Dockerfile or tests/ changes -- nothing to test."
    return
  fi
  if [ "$os" = "ubuntu-latest" ]; then
    echo true
    return
  fi
  if [ "$os" = "macos-latest" ] && [ "$EVENT_NAME" = "pull_request" ] \
     && [ "$PR_AUTHOR" = "$DEPENDABOT" ] && [ "$ACTOR" = "$DEPENDABOT" ]; then
    echo "A Dependabot pull request: macOS is not tested on the PR. The other legs prove the bump, and the master push after the merge runs the full macOS leg (#2740)."
    return
  fi
  if is_false "$PLATFORM_SENSITIVE"; then
    echo "Go changed, but nothing platform-specific did, so $os would only re-prove what the ubuntu-latest leg is already proving on this same commit. The full matrix still runs on master pushes, on tags, and whenever a platform-sensitive path changes -- see platform_sensitive in the changes job."
    return
  fi
  # #2748: macOS differs from Linux only where code is darwin-specific. Windows keeps the wider
  # platform_sensitive rule above.
  if [ "$os" = "macos-latest" ] && is_false "$MAC_SENSITIVE"; then
    echo "Nothing darwin-specific changed (the client, its OS layer, _darwin/_unix/_other files, go.mod, the Makefile or this leg's definition), so macOS would only re-prove what the ubuntu-latest leg is already proving on this same commit. The master push after the merge runs the full macOS leg -- see mac_sensitive in the changes job (#2748)."
    return
  fi
  echo true
}

json=""
for os in ubuntu-latest macos-latest windows-latest; do
  verdict=$(leg "$os")
  if [ "$verdict" = "true" ]; then
    entry="\"$os\":{\"run\":true,\"why\":\"\"}"
  else
    entry="\"$os\":{\"run\":false,\"why\":\"$verdict\"}"
  fi
  json="${json:+$json,}$entry"
done
echo "{$json}"
