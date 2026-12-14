#!/usr/bin/env bash
# test-geoip-update.sh -- tests for resources/server/lfr-geoip-update.sh (#2679)
#
# The script runs as root on central from two systemd timers, so every case that matters is one a
# person would not see: a release that did not change, a gateway that refused the new file, a
# truncated download, a live file that no longer matches what was installed. Each is driven here
# through the script's override variables -- a file:// mirror instead of DB-IP, a stub that plays
# the gateway's [Geo] log line instead of journalctl, no chown -- so no root, systemd or network.
#
# Content of the fixture "databases" is arbitrary: the script never parses one. Whether a file is a
# usable database is the gateway's verdict, which the stub supplies.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
TARGET="${REPO_ROOT}/resources/server/lfr-geoip-update.sh"

[ -x "$TARGET" ] || { echo "FATAL: $TARGET is missing or not executable"; exit 1; }

PASS=0
FAIL=0
pass() { printf '  \033[32mPASS\033[0m  %s\n' "$1"; PASS=$((PASS + 1)); }
fail() { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; FAIL=$((FAIL + 1)); }

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT INT TERM

sha() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }

# The gateway stub: on "reload" it appends to $WORK/journal the [Geo] line the real gateway writes
# for the file now at the live path -- or, while $WORK/gateway_mode says "refuse", the refusal it
# writes for a file it cannot open. reloads counts the signals.
cat > "$WORK/gateway" <<'STUB'
#!/usr/bin/env bash
case "$1" in
    reload)
        echo x >> "$STUB_WORK/reloads"
        d=$( (sha256sum "$STUB_DB" 2>/dev/null || shasum -a 256 "$STUB_DB") | cut -d' ' -f1)
        if [ "$(cat "$STUB_WORK/gateway_mode" 2>/dev/null)" = refuse ]; then
            echo "WARN [Geo] The country database file changed but the new file could not be opened; still serving the previous one. sha256=$d" >> "$STUB_WORK/journal"
            # Only the first signal is refused; the rollback's own signal is accepted.
            echo accept > "$STUB_WORK/gateway_mode"
        else
            echo "INFO [Geo] Country database file changed on disk; now serving it. sha256=$d" >> "$STUB_WORK/journal"
        fi ;;
    journal) cat "$STUB_WORK/journal" 2>/dev/null ;;
esac
STUB
chmod +x "$WORK/gateway"

# release writes a gzipped fixture for month $1 with content $2 into the mirror.
release() {
    mkdir -p "$WORK/mirror"
    { printf '%s' "$2"; head -c 4096 /dev/zero; } > "$WORK/mirror/raw"
    gzip -c "$WORK/mirror/raw" > "$WORK/mirror/dbip-country-lite-$1.mmdb.gz"
    rm -f "$WORK/mirror/raw"
}

# run invokes the script against a fresh-or-existing geoip dir with every effect stubbed.
# The gateway config the script reads its target from. PROVIDER/DBPATH vary per case.
write_config() {
    mkdir -p "$WORK/etc"
    printf 'domains:\n  - example.com\ncountry_db_path: "%s" # the live file\ncountry_db_provider: "%s"\n' \
        "${DBPATH-$WORK/geoip/country.mmdb}" "${PROVIDER-dbip}" > "$WORK/etc/server-config.yaml"
}

run() {
    write_config
    STUB_WORK="$WORK" STUB_DB="$WORK/geoip/country.mmdb" \
    LFT_GEOIP_CONFIG="$WORK/etc/server-config.yaml" \
    LFT_GEOIP_BASE_URL="file://$WORK/mirror" \
    LFT_GEOIP_MONTHS="${MONTHS:-2026-12 2026-11}" \
    LFT_GEOIP_OWNER="" \
    LFT_GEOIP_MIN_BYTES=1000 \
    LFT_GEOIP_CONFIRM_TIMEOUT=3 \
    LFT_GEOIP_RELOAD_CMD="$WORK/gateway reload" \
    LFT_GEOIP_JOURNAL_CMD="$WORK/gateway journal" \
    LFT_GEOIP_LOGGER_CMD="true" \
    STUB_WORK="$WORK" \
    "$TARGET" "$@" > "$WORK/out" 2>&1
}
# run_raw is run with the reload command left to the caller's environment.
run_raw() {
    write_config
    STUB_WORK="$WORK" STUB_DB="$WORK/geoip/country.mmdb" \
    LFT_GEOIP_CONFIG="$WORK/etc/server-config.yaml" \
    LFT_GEOIP_BASE_URL="file://$WORK/mirror" \
    LFT_GEOIP_MONTHS="${MONTHS:-2026-12 2026-11}" \
    LFT_GEOIP_OWNER="" \
    LFT_GEOIP_MIN_BYTES=1000 \
    LFT_GEOIP_CONFIRM_TIMEOUT=3 \
    LFT_GEOIP_JOURNAL_CMD="$WORK/gateway journal" \
    LFT_GEOIP_LOGGER_CMD="true" \
    "$TARGET" "$@" > "$WORK/out" 2>&1
}
reloads() { [ -f "$WORK/reloads" ] && wc -l < "$WORK/reloads" | tr -d ' ' || echo 0; }
reset() { rm -rf "$WORK/geoip" "$WORK/mirror" "$WORK/journal" "$WORK/reloads" "$WORK/gateway_mode"; }

echo "lfr-geoip-update.sh"

# 1. First install: no database yet.
reset; release 2026-12 "december"
if run update && [ -f "$WORK/geoip/country.mmdb" ] \
   && [ "$(cut -d' ' -f1 "$WORK/geoip/country.mmdb.sha256")" = "$(sha "$WORK/geoip/country.mmdb")" ] \
   && [ "$(reloads)" = 1 ]; then
    pass "a first install writes the file and its digest, and signals the gateway once"
else fail "first install: $(cat "$WORK/out")"; fi

# 2. Same release again: nothing touched, no signal.
before=$(sha "$WORK/geoip/country.mmdb")
if run update && [ "$(reloads)" = 1 ] && [ "$(sha "$WORK/geoip/country.mmdb")" = "$before" ] \
   && grep -q "No change" "$WORK/out"; then
    pass "an unchanged release touches nothing and sends no signal"
else fail "unchanged release: reloads=$(reloads) $(cat "$WORK/out")"; fi

# 3. A new release: installed, previous kept as .prev.
old=$(sha "$WORK/geoip/country.mmdb")
MONTHS="2027-01 2026-12"; release 2027-01 "january"
if run update && [ "$(sha "$WORK/geoip/country.mmdb.prev")" = "$old" ] \
   && [ "$(sha "$WORK/geoip/country.mmdb")" != "$old" ] && [ "$(reloads)" = 2 ]; then
    pass "a new release is installed and the previous one kept as .prev"
else fail "new release: $(cat "$WORK/out")"; fi
unset MONTHS

# 4. The gateway refuses the new file: the previous one is restored and the run fails.
reset; release 2026-12 "december"; run update
good=$(sha "$WORK/geoip/country.mmdb"); good_sum=$(cat "$WORK/geoip/country.mmdb.sha256")
MONTHS="2027-01"; release 2027-01 "january-broken"; echo refuse > "$WORK/gateway_mode"
if ! run update && [ "$(sha "$WORK/geoip/country.mmdb")" = "$good" ] \
   && [ "$(cat "$WORK/geoip/country.mmdb.sha256")" = "$good_sum" ] && [ "$(reloads)" = 3 ]; then
    pass "a refused file is rolled back to the previous one, re-signalled, and the run fails"
else fail "refused file: rc ok? reloads=$(reloads) $(cat "$WORK/out")"; fi
unset MONTHS; rm -f "$WORK/gateway_mode"

# 4b. The reload itself fails -- what happened on central, whose unit had no ExecReload (#2681).
# The gateway never hears about the file, so it must be rolled back and the run must fail.
reset; release 2026-12 "december"; run update
good=$(sha "$WORK/geoip/country.mmdb")
MONTHS="2027-01"; release 2027-01 "january"
if ! LFT_GEOIP_RELOAD_CMD="false" run_raw update && [ "$(sha "$WORK/geoip/country.mmdb")" = "$good" ]; then
    pass "a reload that fails rolls back to the previous file and fails the run"
else fail "failed reload: $(cat "$WORK/out")"; fi
unset MONTHS

# 4c. The DEFAULT reload path: no override, so the script must find the gateway's main PID through
# systemctl and SIGHUP it directly -- never `systemctl reload`, which needs ExecReload (#2681). The
# fake systemctl answers only `show -p MainPID`; anything else (a `reload`) fails, as on central.
# The stand-in gateway traps HUP and writes the [Geo] line the real one does.
reset; release 2026-12 "december"
mkdir -p "$WORK/fakebin"
cat > "$WORK/fakegw" <<'GW'
#!/usr/bin/env bash
on_hup() {
    d=$( (sha256sum "$STUB_DB" 2>/dev/null || shasum -a 256 "$STUB_DB") | cut -d' ' -f1)
    echo "INFO [Geo] Country database file changed on disk; now serving it. sha256=$d" >> "$STUB_WORK/journal"
}
trap on_hup HUP
while :; do sleep 0.1; done
GW
chmod +x "$WORK/fakegw"
STUB_WORK="$WORK" STUB_DB="$WORK/geoip/country.mmdb" "$WORK/fakegw" &
GW_PID=$!
cat > "$WORK/fakebin/systemctl" <<SYSTEMCTL
#!/usr/bin/env bash
if [ "\$1 \$2 \$3" = "show -p MainPID" ]; then echo $GW_PID; exit 0; fi
echo "Job type reload is not applicable" >&2
exit 1
SYSTEMCTL
chmod +x "$WORK/fakebin/systemctl"
sleep 0.3
if PATH="$WORK/fakebin:$PATH" run_raw update && [ -f "$WORK/geoip/country.mmdb.sha256" ] \
   && grep -q "sha256=$(sha "$WORK/geoip/country.mmdb")" "$WORK/journal"; then
    pass "the default reload signals the gateway's main PID directly, with no ExecReload needed"
else fail "default reload: $(cat "$WORK/out")"; fi
kill "$GW_PID" 2>/dev/null; wait "$GW_PID" 2>/dev/null

# 5. This month not published yet: falls back to last month.
reset; release 2026-11 "november"
if MONTHS="2026-12 2026-11" run update && grep -q "dbip-country-lite-2026-11" "$WORK/out"; then
    pass "a month not yet published falls back to the previous one"
else fail "fallback month: $(cat "$WORK/out")"; fi

# 6. A truncated download is refused before anything is installed.
reset; release 2026-12 "december"; run update
live=$(sha "$WORK/geoip/country.mmdb")
MONTHS="2027-01"; mkdir -p "$WORK/mirror"; printf 'not gzip' > "$WORK/mirror/dbip-country-lite-2027-01.mmdb.gz"
if ! run update && [ "$(sha "$WORK/geoip/country.mmdb")" = "$live" ] && [ "$(reloads)" = 1 ]; then
    pass "a corrupt download is refused and the live file is untouched"
else fail "corrupt download: $(cat "$WORK/out")"; fi
unset MONTHS

# 7. Too small to be a database (an error page that happens to be valid gzip).
MONTHS="2027-01"; printf 'tiny' | gzip -c > "$WORK/mirror/dbip-country-lite-2027-01.mmdb.gz"
if ! run update && [ "$(sha "$WORK/geoip/country.mmdb")" = "$live" ] && grep -q "refusing it" "$WORK/out"; then
    pass "a file far too small to be a database is refused"
else fail "tiny file: $(cat "$WORK/out")"; fi
unset MONTHS

# 8. verify: a matching file passes and sends no signal.
reset; release 2026-12 "december"; run update
if run verify && grep -q "Verified" "$WORK/out" && [ "$(reloads)" = 1 ]; then
    pass "verify passes a file that matches its recorded digest, without signalling"
else fail "verify ok: $(cat "$WORK/out")"; fi

# 9. verify: a file changed by hand is detected and repaired from the current release.
printf 'edited by hand' >> "$WORK/geoip/country.mmdb"
if run verify && grep -q "does not match its recorded digest" "$WORK/out" \
   && [ "$(sha "$WORK/geoip/country.mmdb")" = "$(cut -d' ' -f1 "$WORK/geoip/country.mmdb.sha256")" ]; then
    pass "verify detects a changed file and reinstalls the current release"
else fail "verify tampered: $(cat "$WORK/out")"; fi

# 10. verify on an install made before this script: adopts the digest instead of reinstalling.
reset; mkdir -p "$WORK/geoip"; printf 'legacy file' > "$WORK/geoip/country.mmdb"
if run verify && [ "$(cut -d' ' -f1 "$WORK/geoip/country.mmdb.sha256")" = "$(sha "$WORK/geoip/country.mmdb")" ] \
   && [ "$(reloads)" = 0 ]; then
    pass "verify adopts the digest of a pre-existing file rather than reinstalling it"
else fail "verify adopt: $(cat "$WORK/out")"; fi

# 11. CONTROL: the tamper check must be able to fail. With the recorded digest rewritten to match
# the edited file -- what root could do -- verify passes, which is the documented limit. If it did
# NOT pass, case 9 above could be passing for some reason other than the digest comparison.
reset; release 2026-12 "december"; run update
printf 'edited by hand' >> "$WORK/geoip/country.mmdb"
echo "$(sha "$WORK/geoip/country.mmdb")  country.mmdb" > "$WORK/geoip/country.mmdb.sha256"
if run verify && grep -q "Verified" "$WORK/out"; then
    pass "CONTROL: verify trusts the recorded digest, so case 9 is decided by the comparison"
else fail "control: $(cat "$WORK/out")"; fi

# 12. Another vendor declared: refuse to touch it. Dropping DB-IP data under a MaxMind declaration
# would credit the wrong vendor on the panel (#1964).
reset; release 2026-12 "december"; mkdir -p "$WORK/geoip"; printf 'maxmind file' > "$WORK/geoip/country.mmdb"
mm=$(sha "$WORK/geoip/country.mmdb")
if PROVIDER=maxmind run update && [ "$(sha "$WORK/geoip/country.mmdb")" = "$mm" ] \
   && [ "$(reloads)" = 0 ] && grep -q "only manages DB-IP" "$WORK/out"; then
    pass "a database declared as another vendor's is left alone"
else fail "other vendor: $(cat "$WORK/out")"; fi

# 13. Geographic distribution not configured: nothing downloaded, nothing installed.
reset; release 2026-12 "december"
if DBPATH="" run update && [ ! -e "$WORK/geoip/country.mmdb" ] && grep -q "not configured" "$WORK/out"; then
    pass "with no country_db_path configured, nothing is downloaded or installed"
else fail "unconfigured: $(cat "$WORK/out")"; fi

echo
echo "  $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
