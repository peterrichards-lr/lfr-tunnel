#!/usr/bin/env bash
# test-gateway-units.sh -- one committed systemd unit per gateway role (#2683)
#
# The gateway's unit used to exist in three versions: the repo file, a heredoc in
# setup-central-vps.sh and another in setup-edge-vps.sh. They disagreed, and the one that reached
# a freshly provisioned central had no ExecReload (so the documented `systemctl reload` failed with
# "Job type reload is not applicable") and no EnvironmentFile (so every secrets.env setting was
# silently absent). Production only had them because someone added them by hand.
#
# So this checks three things, none of which needs systemd:
#   1. neither provisioning script carries a unit of its own -- it installs the committed file;
#   2. each committed unit has the settings production depends on;
#   3. the two units differ only where the role does, so a setting added to one is not quietly
#      missing from the other.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

CENTRAL_UNIT="resources/server/lfr-tunneld.service"
EDGE_UNIT="resources/server/lfr-tunneld-edge.service"
CENTRAL_SETUP="scripts/common/setup-central-vps.sh"
EDGE_SETUP="scripts/common/setup-edge-vps.sh"

PASS=0
FAIL=0
pass() { printf '  \033[32mPASS\033[0m  %s\n' "$1"; PASS=$((PASS + 1)); }
fail() { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; FAIL=$((FAIL + 1)); }

for f in "$CENTRAL_UNIT" "$EDGE_UNIT" "$CENTRAL_SETUP" "$EDGE_SETUP"; do
    [ -f "$REPO_ROOT/$f" ] || { echo "FATAL: $f is missing"; exit 1; }
done

# has_line FILE REGEX: an uncommented line matching REGEX (anchored by the caller). A here-string,
# not a pipe: under pipefail, grep -q exiting early can SIGPIPE the producer and invert the answer
# (#2290).
has_line() {
    local body
    body="$(grep -vE '^[[:space:]]*#' "$REPO_ROOT/$1")"
    grep -qE "$2" <<<"$body"
}

echo "-- provisioning installs the committed unit, and carries none of its own"
check_setup() {
    local script="$1" unit="$2"
    # The give-away of an inline copy is the unit's ExecStart: no other line in a provisioning
    # script has a reason to contain it.
    if has_line "$script" '^[[:space:]]*ExecStart=/usr/local/bin/lfr-tunneld'; then
        fail "$script writes a gateway unit of its own (an ExecStart= line); install $unit instead"
    else
        pass "$script carries no gateway unit of its own"
    fi
    if has_line "$script" "scp .*$unit "; then
        pass "$script uploads $unit"
    else
        fail "$script does not upload $unit"
    fi
    if has_line "$script" 'install .*/etc/systemd/system/lfr-tunneld\.service'; then
        pass "$script installs it as lfr-tunneld.service"
    else
        fail "$script does not install the uploaded unit as /etc/systemd/system/lfr-tunneld.service"
    fi
}
check_setup "$CENTRAL_SETUP" "$CENTRAL_UNIT"
check_setup "$EDGE_SETUP" "$EDGE_UNIT"

# The setup guide printed a fourth copy for readers to paste, and it had drifted too.
for doc in "$REPO_ROOT"/docs/server/*.md; do
    rel="${doc#"$REPO_ROOT"/}"
    if grep -qE '^[[:space:]]*ExecStart=/usr/local/bin/lfr-tunneld' "$doc"; then
        fail "$rel prints a gateway unit to paste; point at the committed file instead"
    else
        pass "$rel prints no gateway unit of its own"
    fi
done

echo "-- each unit has what production depends on"
require() {
    local unit="$1" regex="$2" why="$3"
    if has_line "$unit" "$regex"; then pass "$unit: $why"; else fail "$unit lacks $why"; fi
}
for unit in "$CENTRAL_UNIT" "$EDGE_UNIT"; do
    require "$unit" '^ExecReload=/bin/kill -HUP \$MAINPID$' 'ExecReload (systemctl reload sends SIGHUP)'
    require "$unit" '^EnvironmentFile=-/etc/lfr-tunneld/secrets\.env$' 'an optional EnvironmentFile for secrets.env'
    require "$unit" '^User=lfr-tunnel$' 'User=lfr-tunnel (check-config reads the owner from here)'
    require "$unit" '^ProtectSystem=strict$' 'ProtectSystem=strict'
done
require "$CENTRAL_UNIT" '^ReadWritePaths=.*/etc/nginx/conf\.d' 'write access to /etc/nginx/conf.d for the Vanity Domain Hook'
require "$CENTRAL_UNIT" '^ReadWritePaths=.*/var/www/lfr-tunnel-vanity' 'write access to the vanity webroot'
if has_line "$EDGE_UNIT" '^ReadWritePaths=.*(nginx|vanity)'; then
    fail "$EDGE_UNIT grants vanity paths; an edge runs no Vanity Domain Hook"
else
    pass "$EDGE_UNIT grants no vanity paths"
fi

echo "-- the two units differ only where the role does"
# Everything but comments, blank lines, Description= and ReadWritePaths= must match line for line.
directives() {
    grep -vE '^[[:space:]]*(#|$)' "$REPO_ROOT/$1" | grep -vE '^(Description|ReadWritePaths)='
}
if diff <(directives "$CENTRAL_UNIT") <(directives "$EDGE_UNIT") >"${TMPDIR:-/tmp}/gateway-units.$$" 2>&1; then
    pass "identical apart from Description= and ReadWritePaths="
else
    fail "the units differ beyond Description= and ReadWritePaths=:"
    sed 's/^/        /' "${TMPDIR:-/tmp}/gateway-units.$$"
fi
rm -f "${TMPDIR:-/tmp}/gateway-units.$$"

echo
echo "  $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
