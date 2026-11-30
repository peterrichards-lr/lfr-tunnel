#!/usr/bin/env bash
# test-install-ps1-path.sh — install.ps1 puts the install folder first on PATH and drops the old
# runningpoc\bin entry (#2611)
#
# The pre-v1.48.11 installer put the client in %USERPROFILE%\runningpoc\bin and on PATH. The
# current one appended the new folder AFTER that entry (and checked for itself with a substring
# match), so while the old file existed `lfr-tunnel` still resolved to it -- and since the EDR rules
# went company-wide (2026-11-25) that copy is blocked.
#
# The PATH logic is two pure functions between the BEGIN/END path-functions markers in install.ps1.
# They are extracted and run under pwsh in a Linux container: string in, string out, no
# environment touched. The rest of the installer cannot run here and is checked by reading it.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
TEMPLATE="${REPO_ROOT}/pkg/server/static/install.ps1"
IMAGE="${PS1_TEST_IMAGE:-mcr.microsoft.com/powershell:7.4-alpine-3.20}"

PASS=0
FAIL=0
pass() { printf '  \033[32mPASS\033[0m  %s\n' "$1"; PASS=$((PASS + 1)); }
fail() { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; FAIL=$((FAIL + 1)); }
skip() { printf '  \033[33mSKIP\033[0m  %s\n' "$1"; }

echo "Testing install.ps1's PATH handling (#2611), inside $IMAGE..."

FUNCS="$(awk '/^# BEGIN path-functions/{on=1; next} /^# END path-functions/{on=0} on' "$TEMPLATE")"
if ! grep -q 'function Remove-PathEntry' <<<"$FUNCS" || ! grep -q 'function Set-PathFirst' <<<"$FUNCS"; then
  fail "could not extract Remove-PathEntry and Set-PathFirst from install.ps1 (BEGIN/END path-functions markers)"
  exit 1
fi

# Static: the installer uses them, and no longer appends to PATH.
code="$(grep -vE '^\s*#' "$TEMPLATE")"
# shellcheck disable=SC2016 # PowerShell variables in the text searched for, not expansions
if grep -qE 'SetEnvironmentVariable\("Path", "\$UserPath;' <<<"$code" || grep -qE '\$env:Path \+= ' <<<"$code"; then
  fail "install.ps1 still APPENDS its folder to PATH, so an older folder earlier on PATH wins"
else
  pass "install.ps1 does not append its folder to PATH"
fi
# shellcheck disable=SC2016 # PowerShell variables in the text searched for, not expansions
if grep -qF 'runningpoc\bin' <<<"$code" && grep -qE 'Remove-PathEntry -PathValue \$UserPath -Remove \$RemoveFromPath' <<<"$code"; then
  pass "install.ps1 takes the legacy runningpoc\\bin folder off the user PATH"
else
  fail "install.ps1 does not remove the legacy runningpoc\\bin folder from the user PATH"
fi

if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
  if [ "${LFT_HOOK_TEST_ALLOW_SKIP:-0}" = "1" ]; then
    skip "Docker unavailable, skip explicitly allowed"
    exit 0
  fi
  fail "Docker unavailable; set LFT_HOOK_TEST_ALLOW_SKIP=1 to skip deliberately"
  exit 1
fi

# The cases live in a file: bash 3.2 (macOS) mis-parses a heredoc inside $(...) when it
# contains parentheses, and hangs.
CASES_FILE="${SCRIPT_DIR}/fixtures/install-ps1-path/cases.ps1"

# A script file, not stdin: pwsh reads stdin line by line, which breaks multi-line functions. Under
# the repository, because a colima VM does not share macOS's temp directories.
WORK="$(mktemp -d "${REPO_ROOT}/.ps1-path-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
{ printf '%s\n' "$FUNCS"; cat "$CASES_FILE"; } > "$WORK/cases.ps1"
# The image is amd64-only. On an arm64 host (Apple Silicon) it runs under emulation, where pwsh
# intermittently crashes ("Object reference not set to an instance of an object") or hangs for
# minutes -- measured 2026-11-30, about one run in five. A hang would block `make test-hooks`, so
# off amd64 the pwsh cases are skipped unless asked for. CI's Hook Tests job runs on ubuntu-latest
# (amd64), natively, on every PR, so they are never skipped where it counts.
case "$(docker info --format '{{.Architecture}}' 2>/dev/null)" in
  x86_64|amd64) ;;
  *)
    if [ "${LFT_PS1_EMULATED:-0}" != "1" ]; then
      skip "pwsh cases: this host is not amd64 and pwsh is unreliable under emulation; CI runs them natively (LFT_PS1_EMULATED=1 to run here)"
      echo
      printf '\033[32mAll %d checks passed\033[0m (pwsh cases skipped on this host)\n' "$PASS"
      [ "$FAIL" -eq 0 ] || exit 1
      exit 0
    fi
    ;;
esac
out="$(docker run --rm -v "$WORK":/t:ro "$IMAGE" pwsh -NoProfile -NonInteractive -File /t/cases.ps1 2>&1)"
if ! grep -qE '^(PASS|FAIL) ' <<<"$out"; then
  fail "pwsh produced no results:"
  printf '%s\n' "$out" | sed 's/^/        /'
fi
while IFS= read -r line; do
  case "$line" in
    "PASS "*) pass "${line#PASS }" ;;
    "FAIL "*) fail "${line#FAIL }" ;;
  esac
done <<<"$out"

echo
if [ "$FAIL" -gt 0 ]; then
  printf '\033[31m%d of %d checks failed\033[0m\n' "$FAIL" "$((PASS + FAIL))"
  exit 1
fi
printf '\033[32mAll %d checks passed\033[0m\n' "$PASS"
