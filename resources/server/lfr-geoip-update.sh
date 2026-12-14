#!/usr/bin/env bash
# lfr-geoip-update.sh -- keep the anonymous geographic distribution database current (#2679).
#
#   lfr-geoip-update.sh update [--force]   fetch this month's DB-IP Country Lite; install it if it differs
#   lfr-geoip-update.sh verify             check the live file still matches the digest recorded at install
#
# Run by lfr-geoip-update.timer (monthly) and lfr-geoip-verify.timer (daily), as root, on the
# control plane only: edges forward the client address to central, which does every lookup.
#
# The contract, because each step exists for a failure that would otherwise be silent:
#
#   * Content, not dates, decides whether anything changed. The download is hashed and compared
#     with the digest recorded at the last install; identical bytes touch nothing and send no signal.
#   * The live file is never written in place. The gateway memory-maps it, so rewriting its bytes
#     would change lookups mid-flight. A new file is staged beside it and renamed over it; the
#     daemon's mapping of the old inode stays valid until it reopens.
#   * "It ran" is not "it worked". After signalling, this waits for the gateway's own [Geo] log
#     line naming the new digest. A refusal, or no answer, restores the previous file and fails the
#     unit, so the problem shows in `systemctl --failed` rather than nowhere.
#   * verify catches a file that no longer matches what was installed -- damaged, or changed by
#     hand -- and repairs it by reinstalling the current release. It cannot catch someone with root
#     who rewrites the file AND its digest; the logger line written at install is the harder record.
#
# Every external effect is overridable, which is how tests/hooks/test-geoip-update.sh exercises
# it without root, systemd or the network.
set -euo pipefail

CONFIG="${LFT_GEOIP_CONFIG:-/etc/lfr-tunneld/server-config.yaml}"
BASE_URL="${LFT_GEOIP_BASE_URL:-https://download.db-ip.com/free}"
EDITION="${LFT_GEOIP_EDITION:-dbip-country-lite}"
# Who owns the installed file. Empty skips the chown (tests; a non-root run).
OWNER="${LFT_GEOIP_OWNER-lfr-tunnel}"
# A Country Lite file is ~10 MB. Anything far smaller is an error page or a truncated download.
MIN_BYTES="${LFT_GEOIP_MIN_BYTES:-1000000}"
CONFIRM_TIMEOUT="${LFT_GEOIP_CONFIRM_TIMEOUT:-60}"
LOGGER_CMD="${LFT_GEOIP_LOGGER_CMD:-logger -t lfr-geoip-update}"
DB=""
SUM=""
PREV=""
GEOIP_DIR=""
TMP=""
trap '[ -n "$TMP" ] && rm -f "$TMP" "${TMP}.gz"' EXIT

# Messages go to stderr: stdout is how fetch hands back the month, and a message there would be
# captured as data.
log() {
    echo "$*" >&2
    $LOGGER_CMD -- "$*" 2>/dev/null || true
}

# reload_gateway sends the gateway SIGHUP, which re-reads the country database (#1998, #2679).
#
# Straight to the main PID, not `systemctl reload`: that needs ExecReload in the unit, and a gateway
# provisioned before the unit gained one -- central, as found on the first production run (#2681) --
# answers "Job type reload is not applicable" and never sees the signal.
reload_gateway() {
    if [ -n "${LFT_GEOIP_RELOAD_CMD:-}" ]; then
        $LFT_GEOIP_RELOAD_CMD
        return
    fi
    local pid
    pid=$(systemctl show -p MainPID --value lfr-tunneld 2>/dev/null || true)
    if [ -z "$pid" ] || [ "$pid" = 0 ]; then
        log "ERROR: lfr-tunneld is not running (no main PID); it cannot be told to reload."
        return 1
    fi
    kill -HUP "$pid"
}

# gateway_log prints the gateway's log since the epoch second $1.
gateway_log() {
    if [ -n "${LFT_GEOIP_JOURNAL_CMD:-}" ]; then
        $LFT_GEOIP_JOURNAL_CMD "$1"
    else
        journalctl -u lfr-tunneld -o cat --no-pager --since "@$1"
    fi
}
die() {
    log "ERROR: $*"
    exit 1
}

sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | cut -d' ' -f1
    else
        shasum -a 256 "$1" | cut -d' ' -f1
    fi
}

recorded_digest() {
    if [ -f "$SUM" ]; then cut -d' ' -f1 "$SUM"; fi
}

# months prints this month and the previous one, newest first. DB-IP publishes early in the month,
# so on the 1st the current file may not exist yet. Arithmetic rather than `date -d`, which is
# GNU-only.
months() {
    if [ -n "${LFT_GEOIP_MONTHS:-}" ]; then
        echo "$LFT_GEOIP_MONTHS"
        return
    fi
    local y m py pm
    y=$(date -u +%Y)
    m=$((10#$(date -u +%m)))
    if [ "$m" -eq 1 ]; then py=$((y - 1)); pm=12; else py=$y; pm=$((m - 1)); fi
    printf '%04d-%02d %04d-%02d\n' "$y" "$m" "$py" "$pm"
}

# fetch downloads and decompresses the newest available release into $1, and prints its month.
fetch() {
    local out=$1 month gz
    gz="${out}.gz"
    for month in $(months); do
        if curl -fsSL --max-time 600 -o "$gz" "${BASE_URL}/${EDITION}-${month}.mmdb.gz" 2>/dev/null; then
            gzip -t "$gz" 2>/dev/null || { rm -f "$gz"; die "the ${month} download is not a valid gzip"; }
            gzip -dc "$gz" > "$out"
            rm -f "$gz"
            local size
            size=$(wc -c < "$out" | tr -d ' ')
            [ "$size" -ge "$MIN_BYTES" ] || die "the ${month} file is only ${size} bytes; refusing it"
            echo "$month"
            return 0
        fi
        rm -f "$gz"
    done
    die "no ${EDITION} release found for: $(months | tr '\n' ' ')"
}

# reload_and_confirm signals the gateway and waits for its [Geo] line about digest $1.
# Returns 0 when it is serving that digest, 1 when it refused it or never said.
reload_and_confirm() {
    local want=$1 since out waited=0
    since=$(date -u +%s)
    reload_gateway || return 1
    while [ "$waited" -lt "$CONFIRM_TIMEOUT" ]; do
        out=$(gateway_log "$since" 2>/dev/null || true)
        if echo "$out" | grep -F "sha256=${want}" | grep -q "could not be opened"; then
            return 1
        fi
        if echo "$out" | grep -F "[Geo]" | grep -qF "sha256=${want}"; then
            return 0
        fi
        sleep 1
        waited=$((waited + 1))
    done
    return 1
}

install_file() {
    local src=$1 digest=$2 month=$3 staged="${DB}.new"
    mkdir -p "$GEOIP_DIR"
    if [ -f "$DB" ]; then
        cp -p "$DB" "$PREV"
        if [ -f "$SUM" ]; then cp -p "$SUM" "${PREV}.sha256"; else rm -f "${PREV}.sha256"; fi
    fi
    cp "$src" "$staged"
    chmod 640 "$staged"
    if [ -n "$OWNER" ]; then chown "${OWNER}:${OWNER}" "$staged"; fi
    mv -f "$staged" "$DB"
    echo "${digest}  $(basename "$DB")" > "$SUM"

    if reload_and_confirm "$digest"; then
        log "Installed ${EDITION}-${month}: sha256=${digest}; the gateway is serving it."
        return 0
    fi

    log "ERROR: the gateway did not confirm serving sha256=${digest}; restoring the previous file."
    if [ -f "$PREV" ]; then
        mv -f "$PREV" "$DB"
        if [ -f "${PREV}.sha256" ]; then mv -f "${PREV}.sha256" "$SUM"; else rm -f "$SUM"; fi
        reload_gateway || true
    else
        rm -f "$DB" "$SUM"
    fi
    return 1
}

cmd_update() {
    local force=${1:-} month digest
    TMP=$(mktemp "${TMPDIR:-/tmp}/lfr-geoip.XXXXXX")
    month=$(fetch "$TMP")
    digest=$(sha256_of "$TMP")
    if [ "$force" != "--force" ] && [ -f "$DB" ] && [ "$digest" = "$(recorded_digest)" ]; then
        log "No change: ${EDITION}-${month} is the release already installed (sha256=${digest})."
        return 0
    fi
    install_file "$TMP" "$digest" "$month"
}

cmd_verify() {
    local recorded actual
    if [ ! -f "$DB" ]; then
        log "No database at ${DB}; nothing to verify."
        return 0
    fi
    recorded=$(recorded_digest)
    actual=$(sha256_of "$DB")
    if [ -z "$recorded" ]; then
        # An install made before this script existed. Adopt it rather than reinstall: the file
        # may be perfectly good, and the next monthly run replaces it anyway.
        echo "${actual}  $(basename "$DB")" > "$SUM"
        log "No recorded digest; recorded the current file's (sha256=${actual})."
        return 0
    fi
    if [ "$recorded" = "$actual" ]; then
        log "Verified: ${DB} matches its recorded digest (sha256=${actual})."
        return 0
    fi
    log "ERROR: ${DB} does not match its recorded digest (recorded ${recorded}, found ${actual}): damaged or changed by hand. Reinstalling the current release."
    cmd_update --force
}

# yaml_value prints a top-level scalar from the gateway config, unquoted, comment stripped.
yaml_value() {
    [ -f "$CONFIG" ] || return 0
    sed -n "s/^$1:[[:space:]]*//p" "$CONFIG" | head -1 \
        | sed -e 's/[[:space:]]#.*$//' -e 's/[[:space:]]*$//' -e "s/^[\"']//" -e "s/[\"']\$//"
}

# resolve_target decides which file this run manages, or exits 0 when it should manage none.
#
# The path is the gateway's own country_db_path (or its geolite2_db_path alias), never a guess:
# managing a different file than the one the gateway opens would verify and refresh nothing it
# uses. And only a DB-IP declaration is acted on. Each vendor's licence demands a DIFFERENT visible
# credit (#1964), so dropping DB-IP data into a path declared as MaxMind's would have the panel
# credit the wrong vendor -- a licence breach, not a cosmetic one.
resolve_target() {
    local path provider
    path=$(yaml_value country_db_path)
    [ -n "$path" ] || path=$(yaml_value geolite2_db_path)
    if [ -z "$path" ]; then
        log "Geographic distribution is not configured (no country_db_path in ${CONFIG}); nothing to do."
        exit 0
    fi
    provider=$(yaml_value country_db_provider)
    if [ "$provider" != "dbip" ]; then
        log "country_db_provider is '${provider:-unset}' in ${CONFIG}, not 'dbip'; this script only manages DB-IP files. Nothing to do."
        exit 0
    fi
    DB="$path"
    SUM="${DB}.sha256"
    PREV="${DB}.prev"
    GEOIP_DIR=$(dirname "$DB")
}

case "${1:-}" in
    update) resolve_target; cmd_update "${2:-}" ;;
    verify) resolve_target; cmd_verify ;;
    *) echo "usage: $0 update [--force] | verify" >&2; exit 2 ;;
esac
