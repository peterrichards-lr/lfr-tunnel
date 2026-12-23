#!/usr/bin/env bash
# test-ci-suite-legs.sh — which Test Suite legs run the suite, and where a no-op leg runs (#2740)
#
# Two halves:
#
#   1. scripts/ci-suite-legs.sh, run with real inputs. It decides, per leg, whether the suite
#      runs. The case that matters most is the one that must NOT change: an ordinary PR with a
#      platform-sensitive diff still runs macOS. A rule that skipped macOS too widely would fail
#      green -- the leg reports success having tested nothing.
#
#   2. ci.yml, asserted rather than observed, for the reason test-ci-platform-matrix.sh gives:
#      a PR that edits ci.yml is platform-sensitive itself, so its own green run proves nothing
#      about the cases it does not exercise. Checked: the decision is declared, emitted on both
#      paths (normal and fail-open), and read by BOTH RUN_SUITE and runs-on, and the matrix
#      still always expands all three legs (#1380, #1365).
#
# Kept to bash 3.2 (see AGENTS.md): no associative arrays, no mapfile, no ${var^^}.
# Literal ${{ ... }} and $VAR in single quotes are the text being searched for, not expansions.
# shellcheck disable=SC2016
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
CI="${REPO_ROOT}/.github/workflows/ci.yml"
LEGS="${REPO_ROOT}/scripts/ci-suite-legs.sh"

[ -f "$CI" ] || { echo "FATAL: $CI missing"; exit 1; }
[ -x "$LEGS" ] || { echo "FATAL: $LEGS missing or not executable"; exit 1; }
command -v jq >/dev/null 2>&1 || { echo "FATAL: jq is required"; exit 1; }

PASS=0
FAIL=0
pass() { printf '  \033[32mPASS\033[0m  %s\n' "$1"; PASS=$((PASS + 1)); }
fail() { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; FAIL=$((FAIL + 1)); }

echo "Testing which Test Suite legs run the suite (ci-suite-legs.sh)..."

DEPENDABOT='dependabot[bot]'

# expect <description> <ubuntu> <macos> <windows> -- env assignments...
# Runs the script with ONLY the given env (env -i), so nothing from this shell leaks in.
expect() {
  desc="$1"; want="$2 $3 $4"; shift 5
  out=$(env -i PATH="$PATH" "$@" "$LEGS" 2>&1) || { fail "$desc: script exited non-zero: $out"; return; }
  got=$(jq -r '[.["ubuntu-latest"].run, .["macos-latest"].run, .["windows-latest"].run] | map(tostring) | join(" ")' <<<"$out" 2>/dev/null)
  if [ "$got" = "$want" ]; then
    pass "$desc -> $got"
  else
    fail "$desc: want '$want', got '$got' ($out)"
  fi
  # Every no-op leg must say why; every running leg must not.
  bad=$(jq -r 'to_entries[] | select((.value.run and .value.why != "") or ((.value.run | not) and .value.why == "")) | .key' <<<"$out" 2>/dev/null)
  [ -z "$bad" ] || fail "$desc: reason missing or misplaced for: $bad"
}

# 1. The ordinary rules, unchanged by #2740.
expect "ordinary PR, platform-sensitive Go change" true true true -- \
  GO=true PLATFORM_SENSITIVE=true EVENT_NAME=pull_request PR_AUTHOR=someone ACTOR=someone
expect "ordinary PR, Go change, nothing platform-specific" true false false -- \
  GO=true PLATFORM_SENSITIVE=false EVENT_NAME=pull_request PR_AUTHOR=someone ACTOR=someone
expect "ordinary PR, no Go change" false false false -- \
  GO=false PLATFORM_SENSITIVE=false EVENT_NAME=pull_request PR_AUTHOR=someone ACTOR=someone
expect "master push" true true true -- \
  GO=true PLATFORM_SENSITIVE=true EVENT_NAME=push ACTOR=someone

# 2. Dependabot: macOS only, and only when Dependabot both opened the PR and pushed this commit.
expect "Dependabot PR, Dependabot push (go.mod is platform-sensitive)" true false true -- \
  GO=true PLATFORM_SENSITIVE=true EVENT_NAME=pull_request PR_AUTHOR="$DEPENDABOT" ACTOR="$DEPENDABOT"
expect "Dependabot PR, someone else pushed to it" true true true -- \
  GO=true PLATFORM_SENSITIVE=true EVENT_NAME=pull_request PR_AUTHOR="$DEPENDABOT" ACTOR=someone
expect "master push of a merged Dependabot bump" true true true -- \
  GO=true PLATFORM_SENSITIVE=true EVENT_NAME=push PR_AUTHOR= ACTOR="$DEPENDABOT"
expect "not a pull_request event, even with Dependabot as author and actor" true true true -- \
  GO=true PLATFORM_SENSITIVE=true EVENT_NAME=workflow_dispatch PR_AUTHOR="$DEPENDABOT" ACTOR="$DEPENDABOT"

# 3. Fail open: missing or malformed inputs run more, never less.
expect "no inputs at all" true true true --
expect "malformed GO / PLATFORM_SENSITIVE" true true true -- \
  GO=yes PLATFORM_SENSITIVE=1 EVENT_NAME=pull_request PR_AUTHOR=someone ACTOR=someone

# 4. Valid single-line JSON with exactly the three matrix legs.
out=$(env -i PATH="$PATH" "$LEGS")
if [ "$(printf '%s\n' "$out" | wc -l | tr -d ' ')" = "1" ] && \
   [ "$(jq -r 'keys | sort | join(",")' <<<"$out")" = "macos-latest,ubuntu-latest,windows-latest" ]; then
  pass "prints one line of JSON naming exactly the three matrix legs"
else
  fail "output is not one line of JSON with exactly the three legs: $out"
fi

echo
echo "Testing how ci.yml consumes it..."

# 5. Declared, emitted on the normal path and on the fail-open path.
if grep -qE '^\s+suite_legs: \$\{\{ steps\.filter\.outputs\.suite_legs \}\}' "$CI"; then
  pass "the changes job declares a suite_legs output"
else
  fail "the changes job does not declare suite_legs -- fromJSON('') breaks every leg"
fi
if grep -qE 'echo "suite_legs=\$SUITE_LEGS"' "$CI"; then
  pass "suite_legs is written to GITHUB_OUTPUT on the normal path"
else
  fail "suite_legs is not written on the normal path"
fi
RUN_EVERYTHING=$(awk '/run_everything\(\) \{/ { inside = 1 } inside { print } inside && /^          \}/ { exit }' "$CI")
if grep -qF 'echo "suite_legs=$ALL_LEGS"' <<<"$RUN_EVERYTHING"; then
  pass "run_everything (fail open) writes suite_legs too"
else
  fail "run_everything does not write suite_legs -- a fail-open run would break every leg"
fi
ALL_LEGS=$(grep -oE "ALL_LEGS='[^']+'" "$CI" | head -1 | sed "s/^ALL_LEGS='//;s/'$//")
if [ "$(jq -r '[.[] | .run] | all' <<<"$ALL_LEGS" 2>/dev/null)" = "true" ] && \
   [ "$(jq -r 'keys | length' <<<"$ALL_LEGS" 2>/dev/null)" = "3" ]; then
  pass "the fail-open ALL_LEGS literal runs all three legs"
else
  fail "ALL_LEGS does not run all three legs: '$ALL_LEGS'"
fi

# The filter step must hand the script its Dependabot inputs. A dropped one defaults to empty
# and quietly turns the exemption off -- safe, but the feature would regress unnoticed.
FILTER_STEP=$(awk '/id: filter/ { inside = 1 } inside { print } inside && /^        run: \|/ { exit }' "$CI")
for wiring in 'EVENT_NAME: ${{ github.event_name }}' 'PR_AUTHOR: ${{ github.event.pull_request.user.login }}' 'ACTOR: ${{ github.actor }}'; do
  if grep -qF "$wiring" <<<"$FILTER_STEP"; then
    pass "the filter step passes $wiring"
  else
    fail "the filter step does not pass '$wiring' to ci-suite-legs.sh"
  fi
done

# The fail-open check must validate the shape, not only that it is JSON: {} would read every
# leg's run as null -- routed to ubuntu-latest with the suite skipped, all green.
if grep -qF '(keys | sort) == ["macos-latest", "ubuntu-latest", "windows-latest"]' "$CI" && \
   grep -qF 'all(.[]; (.run | type) == "boolean")' "$CI"; then
  pass "the fail-open check validates the three legs and a boolean run for each"
else
  fail "the fail-open check does not validate the shape of suite_legs -- {} would skip every leg"
fi

# 6. The test job reads it in BOTH places, from the same output.
TEST_JOB=$(awk '/^  test:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$CI")
if grep -qF "runs-on: \${{ fromJSON(needs.changes.outputs.suite_legs)[matrix.os].run && matrix.os || 'ubuntu-latest' }}" <<<"$TEST_JOB"; then
  pass "runs-on: a running leg gets its own OS, a no-op leg gets ubuntu-latest"
else
  fail "runs-on does not route no-op legs to ubuntu-latest -- a no-op macOS leg waits for a Mac again"
fi
if grep -qF 'RUN_SUITE: ${{ fromJSON(needs.changes.outputs.suite_legs)[matrix.os].run }}' <<<"$TEST_JOB"; then
  pass "RUN_SUITE reads the same decision"
else
  fail "RUN_SUITE does not read suite_legs -- it can disagree with runs-on"
fi

# 7. The matrix still always expands all three legs, with no job-level if: (#1380, #1365).
if grep -qF 'os: [ubuntu-latest, macos-latest, windows-latest]' <<<"$TEST_JOB"; then
  pass "the matrix still lists all three OSes"
else
  fail "the matrix no longer lists all three OSes -- a required Test Suite context would never report"
fi
if grep -qE '^    if:' <<<"$TEST_JOB"; then
  fail "the test job has a job-level if: -- #1380: the matrix does not expand and the PR cannot merge"
else
  pass "no job-level if: on the matrix job"
fi

echo
echo "  ${PASS} passed, ${FAIL} failed"
[ "$FAIL" -eq 0 ] || exit 1
