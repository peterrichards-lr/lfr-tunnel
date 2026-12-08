#!/usr/bin/env bash
# test-install-dir-case.sh — install.sh gives an existing folder the case the EDR exclusion names (#2653)
#
# The exclusion is /Users/*/liferay/lfr-tunnel/lfr-tunnel and the EDR matches it case-sensitively.
# APFS is case-insensitive by default, so with ~/Liferay already present the installer reused it
# and the client was stored, and quarantined, as ~/Liferay/lfr-tunnel/lfr-tunnel.
#
# Runs on the host, deliberately: case-insensitivity is a property of the file system, and the
# macOS developer machine is where the reported failure lives (a Linux container's overlay is
# case-sensitive and cannot show it). Only fix_dir_case is extracted and run, and it does nothing
# but `ls` and `mv` on directories in a scratch folder. The installer itself is never run here;
# that happens in Docker (test-install-in-place.sh), per .agents/skills/edr-constraints/SKILL.md.
#
# On a case-sensitive file system (Linux CI) the cases that need case-insensitivity are skipped by
# name, and the case only a case-sensitive one can have, ~/Liferay beside ~/liferay, runs instead.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
INSTALLER="${REPO_ROOT}/pkg/server/static/install.sh"

PASS=0
FAIL=0
pass() { printf '  \033[32mPASS\033[0m  %s\n' "$1"; PASS=$((PASS + 1)); }
fail() { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; FAIL=$((FAIL + 1)); }
skip() { printf '  \033[33mSKIP\033[0m  %s\n' "$1"; }

echo "Testing that install.sh fixes the case of an existing install folder..."

FUNC="$(sed -n '/^# BEGIN fix_dir_case$/,/^# END fix_dir_case$/p' "$INSTALLER")"
if [ -z "$FUNC" ]; then
    fail "fix_dir_case is not in install.sh between its BEGIN/END markers"
    echo ""; echo "passed: $PASS  failed: $FAIL"; exit 1
fi
eval "$FUNC"

# The installer must apply it to both load-bearing folders, before it creates them.
# shellcheck disable=SC2016  # the literal call text is what is searched for
call_parent='fix_dir_case "$(dirname "$(dirname "$INSTALL_DIR")")" "$(basename "$(dirname "$INSTALL_DIR")")"'
call_dir='fix_dir_case "$(dirname "$INSTALL_DIR")" "$(basename "$INSTALL_DIR")"'
line_of() { grep -nF -- "$1" "$INSTALLER" | head -n 1 | cut -d: -f1; }
mkdir_line="$(grep -n '^  if mkdir -p "\$INSTALL_DIR"' "$INSTALLER" | head -n 1 | cut -d: -f1)"
for call in "$call_parent" "$call_dir"; do
    l="$(line_of "$call")"
    if [ -n "$l" ] && [ -n "$mkdir_line" ] && [ "$l" -lt "$mkdir_line" ]; then
        pass "install.sh calls ${call%% *} before creating the folder: ${call#fix_dir_case }"
    else
        fail "install.sh does not call, before mkdir: $call"
    fi
done

WORK="$(mktemp -d "${REPO_ROOT}/.install-case-test.XXXXXX")"
trap 'chmod -R u+w "$WORK" 2>/dev/null; rm -rf "$WORK"' EXIT

mkdir "$WORK/probe"
if [ -d "$WORK/PROBE" ]; then INSENSITIVE=1; else INSENSITIVE=0; fi
rmdir "$WORK/probe"
echo "  (scratch file system is case-$([ $INSENSITIVE = 1 ] && echo insensitive || echo sensitive))"

entries() { ls -1A "$1" | tr '\n' ' ' | sed 's/ $//'; }
fresh() { rm -rf "${WORK:?}/home"; mkdir -p "$WORK/home"; }

# 1. The reported case: ~/Liferay holds other things too; it becomes ~/liferay with them intact.
fresh
mkdir -p "$WORK/home/Liferay/bundles"
out="$(fix_dir_case "$WORK/home" liferay 2>&1)"
if [ $INSENSITIVE = 1 ]; then
    if [ "$(entries "$WORK/home")" = "liferay" ] && [ -d "$WORK/home/liferay/bundles" ]; then
        pass "home/Liferay is renamed to home/liferay, keeping its contents"
    else
        fail "home/Liferay was not renamed: home holds '$(entries "$WORK/home")'"
    fi
    case "$out" in *"Renamed"*"Liferay"*"liferay"*) pass "the rename is announced" ;;
        *) fail "the rename is not announced: '$out'" ;; esac
else
    if [ "$(entries "$WORK/home")" = "Liferay" ] && [ -z "$out" ]; then
        pass "case-sensitive: home/Liferay is a different folder and is left alone"
    else
        fail "case-sensitive: home/Liferay was touched ('$(entries "$WORK/home")', '$out')"
    fi
fi

# 2. The inner folder is load-bearing too.
fresh
mkdir -p "$WORK/home/liferay/LFR-Tunnel"
fix_dir_case "$WORK/home/liferay" lfr-tunnel >/dev/null 2>&1
if [ $INSENSITIVE = 1 ]; then
    [ "$(entries "$WORK/home/liferay")" = "lfr-tunnel" ] \
        && pass "home/liferay/LFR-Tunnel is renamed to lfr-tunnel" \
        || fail "home/liferay/LFR-Tunnel was not renamed: '$(entries "$WORK/home/liferay")'"
else
    skip "inner-folder rename needs a case-insensitive file system"
fi

# 3. Already right, or absent: nothing happens and nothing is said.
fresh
mkdir -p "$WORK/home/liferay"
out="$(fix_dir_case "$WORK/home" liferay 2>&1)"
[ "$(entries "$WORK/home")" = "liferay" ] && [ -z "$out" ] \
    && pass "an exact home/liferay is left alone, silently" \
    || fail "an exact home/liferay was touched: '$(entries "$WORK/home")', '$out'"
fresh
out="$(fix_dir_case "$WORK/home" liferay 2>&1)"
[ -z "$(entries "$WORK/home")" ] && [ -z "$out" ] \
    && pass "no folder at all: nothing is created or said" \
    || fail "with no folder: '$(entries "$WORK/home")', '$out'"

# 4. Case-sensitive only: ~/Liferay beside ~/liferay are two folders, and neither is renamed.
if [ $INSENSITIVE = 0 ]; then
    fresh
    mkdir -p "$WORK/home/Liferay" "$WORK/home/liferay"
    out="$(fix_dir_case "$WORK/home" liferay 2>&1)"
    [ "$(entries "$WORK/home")" = "Liferay liferay" ] && [ -z "$out" ] \
        && pass "case-sensitive: home/Liferay beside home/liferay is left alone" \
        || fail "case-sensitive: '$(entries "$WORK/home")', '$out'"
else
    skip "home/Liferay beside home/liferay can only exist on a case-sensitive file system"
fi

# 5. A rename that fails warns with the command to run, and does not stop the install.
if [ $INSENSITIVE = 1 ] && [ "$(id -u)" != 0 ]; then
    fresh
    mkdir -p "$WORK/home/Liferay"
    chmod a-w "$WORK/home"
    err="$(fix_dir_case "$WORK/home" liferay 2>&1 >/dev/null)"; rc=$?
    chmod u+w "$WORK/home"
    [ $rc -eq 0 ] && pass "a failed rename does not fail the install" || fail "a failed rename returned $rc"
    case "$err" in *WARNING*"mv "*Liferay*liferay*) pass "a failed rename names the mv to run" ;;
        *) fail "a failed rename does not say what to run: '$err'" ;; esac
else
    skip "a failed rename needs a case-insensitive file system and a non-root user"
fi

echo ""
echo "passed: $PASS  failed: $FAIL"
[ "$FAIL" -eq 0 ]
