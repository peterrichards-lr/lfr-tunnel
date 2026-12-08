#!/usr/bin/env bash
# test-install-dir-case.sh — install.sh gives an existing folder the case the EDR exclusion names (#2653)
#
# The exclusion was /Users/*/liferay/lfr-tunnel/lfr-tunnel and the EDR matches it case-sensitively.
# Since #2655 the macOS rule is /Users/*/?iferay/..., so on macOS the outer folder may keep any
# first letter (~/Liferay stays), while ~/LIFERAY and an inner LFR-Tunnel are still renamed.
# APFS is case-insensitive by default, so with ~/Liferay already present the installer reused it
# and the client was stored, and quarantined, as ~/Liferay/lfr-tunnel/lfr-tunnel.
#
# What the fix does depends on the file system, not the OS, so the same cases run on three:
#   host        the machine's own disk: case-insensitive on a Mac, case-sensitive on Linux CI
#   fat         a FAT image loop-mounted in a privileged container: case-insensitive everywhere,
#               so CI exercises the rename too. FAT on Linux also refuses a rename that changes
#               only the case (EINVAL), which is why fix_dir_case renames through a temporary name.
#   container   the container's own disk: case-sensitive everywhere, so a Mac exercises the
#               ~/Liferay-beside-~/liferay case too
# Every call runs under `set -e`, as install.sh does: a failed rename must warn, not abort.
#
# Only fix_dir_case is extracted and run; it does nothing but list and rename directories in a
# scratch folder. The installer itself never runs on the host; that happens in Docker
# (test-install-in-place.sh), per .agents/skills/edr-constraints/SKILL.md.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
INSTALLER="${REPO_ROOT}/pkg/server/static/install.sh"
IMAGE="${INSTALL_TEST_IMAGE:-bash:5}"

PASS=0
FAIL=0
pass() { printf '  \033[32mPASS\033[0m  %s\n' "$1"; PASS=$((PASS + 1)); }
fail() { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; FAIL=$((FAIL + 1)); }
skip() { printf '  \033[33mSKIP\033[0m  %s\n' "$1"; }
# Turns a leg's OK/BAD/SKIP/FS lines into results. Fed by a here-string, not a pipe, so the
# counters it updates survive.
report() {
    local leg=$1 seen=0
    while IFS= read -r line; do
        case "$line" in
            OK*) pass "$leg: ${line#OK }"; seen=1 ;;
            BAD*) fail "$leg: ${line#BAD }"; seen=1 ;;
            SKIP*) skip "$leg: ${line#SKIP }" ;;
            FS*) echo "  ($leg: ${line#FS })" ;;
        esac
    done <<< "$2"
    [ "$seen" = 1 ] || fail "$leg: no case ran: $2"
}

echo "Testing that install.sh fixes the case of an existing install folder..."

WORK="$(mktemp -d "${REPO_ROOT}/.install-case-test.XXXXXX")"
trap 'chmod -R u+w "$WORK" 2>/dev/null; rm -rf "$WORK"' EXIT

sed -n -e '/^# BEGIN fix_dir_case$/,/^# END fix_dir_case$/p' \
       -e '/^# BEGIN disk_name$/,/^# END disk_name$/p' "$INSTALLER" > "$WORK/func.sh"
if ! grep -q '^fix_dir_case()' "$WORK/func.sh" || ! grep -q '^disk_name()' "$WORK/func.sh"; then
    fail "fix_dir_case and disk_name must be in install.sh between their BEGIN/END markers"
    echo ""; echo "passed: $PASS  failed: $FAIL"; exit 1
fi

# The path it reports is the one stored on disk (#2657), built with disk_name for both folders.
# shellcheck disable=SC2016  # the literal text is what is searched for
if grep -qxF 'echo "lfr-tunnel installed to ${_shown}"' "$INSTALLER" \
   && [ "$(grep -c 'disk_name "\$_' "$INSTALLER")" -eq 2 ]; then
    pass "install.sh reports the install path with both folders spelled as stored"
else
    fail "install.sh must report the path built by disk_name for both folders (#2657)"
fi

# The installer must apply it to both load-bearing folders, before it creates them.
# shellcheck disable=SC2016  # the literal call text is what is searched for
call_parent='fix_dir_case "$(dirname "$(dirname "$INSTALL_DIR")")" "$(basename "$(dirname "$INSTALL_DIR")")" "$_outer_any_first"'
# shellcheck disable=SC2016
call_dir='fix_dir_case "$(dirname "$INSTALL_DIR")" "$(basename "$INSTALL_DIR")"'
line_of() { grep -nF -- "$1" "$INSTALLER" | head -n 1 | cut -d: -f1; }
# shellcheck disable=SC2016
mkdir_line="$(grep -n '^  if mkdir -p "\$INSTALL_DIR"' "$INSTALLER" | head -n 1 | cut -d: -f1)"
for call in "$call_parent" "$call_dir"; do
    l="$(line_of "$call")"
    if [ -n "$l" ] && [ -n "$mkdir_line" ] && [ "$l" -lt "$mkdir_line" ]; then
        pass "install.sh calls ${call%% *} before creating the folder: ${call#fix_dir_case }"
    else
        fail "install.sh does not call, before mkdir: $call"
    fi
done
# Any first letter only where the rule allows it: macOS, and the outer folder named liferay (#2655).
any_first_on="$(grep -n '^  darwin/liferay) _outer_any_first=1 ;;$' "$INSTALLER" | cut -d: -f1)"
any_first_set="$(grep -n '_outer_any_first=1' "$INSTALLER" | cut -d: -f1 | tr '\n' ' ')"
if [ -n "$any_first_on" ] && [ "$any_first_set" = "$any_first_on " ]; then
    pass "install.sh accepts any first letter only for darwin/liferay"
else
    fail "install.sh must set _outer_any_first=1 for darwin/liferay alone; found it on line(s): ${any_first_set:-none}"
fi

# The cases, as a POSIX sh script, so it runs unchanged on the host and in the container.
# Usage: cases.sh <scratch dir>. To provoke a failed rename it runs $MAKE_RO / $MAKE_RW, which
# each environment defines (chmod on the host; a read-only remount for root in the container).
cat > "$WORK/cases.sh" <<'CASES'
#!/bin/sh
. "$(dirname "$0")/func.sh"
D=$1
mkdir "$D/probe"; if [ -d "$D/PROBE" ]; then INSENSITIVE=1; else INSENSITIVE=0; fi; rmdir "$D/probe"
echo "FS case-$([ $INSENSITIVE = 1 ] && echo insensitive || echo sensitive)"
entries() { (cd "$1" && for e in * .[!.]*; do [ -e "$e" ] && printf '%s ' "$e"; done) | sed 's/ $//'; }
fresh() { rm -rf "${D:?}/home"; mkdir -p "$D/home"; }
# Runs fix_dir_case as install.sh does, under set -e, in a subshell; sets OUT and RC. RC is 99
# when set -e cut the function short, since the marker after it then never prints.
call() {
  OUT=$( (set -e; fix_dir_case "$@"; echo "__done__") 2>&1 )
  case "$OUT" in
    *__done__) RC=0; OUT=${OUT%__done__}; OUT=$(printf '%s' "$OUT") ;;
    *) RC=99 ;;
  esac
}

# 1. The reported case: home/Liferay holds other things too; it becomes home/liferay with them intact.
fresh; mkdir -p "$D/home/Liferay/bundles"
call "$D/home" liferay
if [ $INSENSITIVE = 1 ]; then
  if [ "$(entries "$D/home")" = "liferay" ] && [ -d "$D/home/liferay/bundles" ] && [ $RC = 0 ]; then
    echo "OK home/Liferay is renamed to home/liferay, keeping its contents"
  else
    echo "BAD home/Liferay was not renamed: home holds '$(entries "$D/home")', rc $RC, '$OUT'"
  fi
  case "$OUT" in *Renamed*Liferay*liferay*) echo "OK the rename is announced" ;;
    *) echo "BAD the rename is not announced: '$OUT'" ;; esac
else
  if [ "$(entries "$D/home")" = "Liferay" ] && [ -z "$OUT" ] && [ $RC = 0 ]; then
    echo "OK home/Liferay is a different folder here, and is left alone"
  else
    echo "BAD home/Liferay was touched: '$(entries "$D/home")', rc $RC, '$OUT'"
  fi
fi

# 2. The inner folder is load-bearing too.
fresh; mkdir -p "$D/home/liferay/LFR-Tunnel"
call "$D/home/liferay" lfr-tunnel
if [ $INSENSITIVE = 1 ]; then
  if [ "$(entries "$D/home/liferay")" = "lfr-tunnel" ] && [ $RC = 0 ]; then
    echo "OK home/liferay/LFR-Tunnel is renamed to lfr-tunnel"
  else
    echo "BAD home/liferay/LFR-Tunnel was not renamed: '$(entries "$D/home/liferay")', rc $RC, '$OUT'"
  fi
else
  echo "SKIP the inner-folder rename needs a case-insensitive file system"
fi

# 3. Already right, or absent: nothing happens and nothing is said.
fresh; mkdir -p "$D/home/liferay"
call "$D/home" liferay
if [ "$(entries "$D/home")" = "liferay" ] && [ -z "$OUT" ] && [ $RC = 0 ]; then
  echo "OK an exact home/liferay is left alone, silently"
else
  echo "BAD an exact home/liferay was touched: '$(entries "$D/home")', rc $RC, '$OUT'"
fi
fresh
call "$D/home" liferay
if [ -z "$(entries "$D/home")" ] && [ -z "$OUT" ] && [ $RC = 0 ]; then
  echo "OK with no folder at all, nothing is created or said"
else
  echo "BAD with no folder: '$(entries "$D/home")', rc $RC, '$OUT'"
fi

# 4. Only a case-sensitive file system can hold both; neither is renamed.
if [ $INSENSITIVE = 0 ]; then
  fresh; mkdir -p "$D/home/Liferay" "$D/home/liferay"
  call "$D/home" liferay
  if [ "$(entries "$D/home")" = "Liferay liferay" ] && [ -z "$OUT" ] && [ $RC = 0 ]; then
    echo "OK home/Liferay beside home/liferay is left alone"
  else
    echo "BAD home/Liferay beside home/liferay: '$(entries "$D/home")', rc $RC, '$OUT'"
  fi
else
  echo "SKIP home/Liferay beside home/liferay can only exist on a case-sensitive file system"
fi

# 5. A rename that fails warns with the command to run, leaves the folder as it was, and does not
#    stop an installer running under set -e.
if [ $INSENSITIVE = 1 ] && [ -n "${MAKE_RO:-}" ]; then
  fresh; mkdir -p "$D/home/Liferay"
  eval "$MAKE_RO"
  call "$D/home" liferay
  eval "$MAKE_RW"
  if [ $RC = 0 ]; then echo "OK a failed rename does not stop the installer"
  else echo "BAD a failed rename stopped a set -e installer"; fi
  case "$OUT" in *WARNING*"mv "*Liferay*liferay*) echo "OK a failed rename names the mv to run" ;;
    *) echo "BAD a failed rename does not say what to run: '$OUT'" ;; esac
  if [ "$(entries "$D/home")" = "Liferay" ]; then echo "OK a failed rename leaves the folder as it was"
  else echo "BAD a failed rename left home holding '$(entries "$D/home")'"; fi
else
  echo "SKIP a failed rename needs a case-insensitive file system and a way to make it read-only"
fi

# 6. Any first letter (the macOS ?iferay rule, #2655): home/Liferay is covered as stored and left
#    alone, silently; home/LIFERAY differs beyond the first letter and is still renamed.
fresh; mkdir -p "$D/home/Liferay/bundles"
call "$D/home" liferay 1
if [ "$(entries "$D/home")" = "Liferay" ] && [ -d "$D/home/Liferay/bundles" ] && [ -z "$OUT" ] && [ $RC = 0 ]; then
  echo "OK with any first letter allowed, home/Liferay is left alone, silently"
else
  echo "BAD with any first letter allowed, home/Liferay was touched: '$(entries "$D/home")', rc $RC, '$OUT'"
fi
if [ $INSENSITIVE = 1 ]; then
  fresh; mkdir -p "$D/home/LIFERAY"
  call "$D/home" liferay 1
  if [ "$(entries "$D/home")" = "liferay" ] && [ $RC = 0 ]; then
    echo "OK with any first letter allowed, home/LIFERAY is still renamed to home/liferay"
  else
    echo "BAD with any first letter allowed, home/LIFERAY was not renamed: '$(entries "$D/home")', rc $RC, '$OUT'"
  fi
else
  echo "SKIP renaming home/LIFERAY needs a case-insensitive file system"
fi

# 7. disk_name gives the stored spelling, for the installed-to line (#2657). Run under set -e, as
#    install.sh runs it inside $( ).
fresh; mkdir -p "$D/home/Liferay"
got=$( (set -e; disk_name "$D/home" liferay) 2>&1 ) || got="ABORTED: $got"
want=liferay; [ $INSENSITIVE = 1 ] && want=Liferay
if [ "$got" = "$want" ]; then echo "OK disk_name reports home/liferay as stored: $want"
else echo "BAD disk_name gave '$got' for a folder stored as Liferay, want '$want'"; fi
got=$( (set -e; disk_name "$D/home" missing) 2>&1 ) || got="ABORTED: $got"
if [ "$got" = "missing" ]; then echo "OK disk_name gives the name as asked when nothing matches"
else echo "BAD disk_name gave '$got' for a folder that is not there"; fi
if [ $INSENSITIVE = 0 ]; then
  mkdir -p "$D/home/liferay"
  got=$( (set -e; disk_name "$D/home" liferay) 2>&1 ) || got="ABORTED: $got"
  if [ "$got" = "liferay" ]; then echo "OK disk_name prefers the exact name beside another case"
  else echo "BAD disk_name gave '$got' with Liferay beside liferay, want the exact liferay"; fi
fi
CASES

# --- host ---
mkdir -p "$WORK/host"
if [ "$(id -u)" != 0 ]; then
    host_ro="chmod a-w '$WORK/host/home'"; host_rw="chmod u+w '$WORK/host/home'"
else
    host_ro=""; host_rw=""   # root ignores permissions; the FAT leg covers a failed rename
fi
report host "$(MAKE_RO="$host_ro" MAKE_RW="$host_rw" sh "$WORK/cases.sh" "$WORK/host" 2>&1)"

# --- fat and container ---
if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
    if [ "${LFT_HOOK_TEST_ALLOW_SKIP:-0}" = "1" ]; then
        skip "Docker unavailable, skip explicitly allowed: the FAT and container legs did not run"
    else
        fail "Docker unavailable. Without it a Linux run never exercises the rename and a Mac never
    exercises a case-sensitive file system. Set LFT_HOOK_TEST_ALLOW_SKIP=1 to allow it deliberately."
    fi
else
    cat > "$WORK/legs.sh" <<'LEGS'
#!/bin/sh
if ! { dd if=/dev/zero of=/tmp/fat.img bs=1M count=8 2>/dev/null && mkfs.vfat /tmp/fat.img >/dev/null \
       && mkdir -p /mnt/fat && mount -o loop /tmp/fat.img /mnt/fat; }; then
  echo "MOUNTFAIL"; exit 0
fi
echo "LEG fat"
MAKE_RO="mount -o remount,ro /mnt/fat" MAKE_RW="mount -o remount,rw /mnt/fat" sh /work/cases.sh /mnt/fat
umount /mnt/fat
mkdir -p /tmp/plain
echo "LEG container"
sh /work/cases.sh /tmp/plain
LEGS
    out="$(docker run --rm --privileged -v "$WORK":/work "$IMAGE" sh /work/legs.sh 2>&1)"
    if grep -q '^MOUNTFAIL' <<<"$out"; then
        fail "fat: could not loop-mount a FAT image in a privileged container: $out"
    elif ! grep -q '^LEG fat' <<<"$out"; then
        fail "the container did not run: $out"
    else
        report fat "$(awk '/^LEG fat/{f=1;next} /^LEG container/{f=0} f' <<<"$out")"
        report container "$(awk '/^LEG container/{f=1;next} f' <<<"$out")"
    fi
fi

echo ""
echo "passed: $PASS  failed: $FAIL"
[ "$FAIL" -eq 0 ]
