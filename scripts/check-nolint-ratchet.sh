#!/usr/bin/env bash
# Ceiling on suppressed errcheck findings, so the count can fall but not rise (#1331).
set -euo pipefail

# There are 752 //nolint:errcheck suppressions in the tree. #613 ("Strict Error Handling: Audit
# and Resolve Suppressed I/O Errors") was closed as completed, so either it did not cover these
# or the pattern came back -- and a linter that is enabled and then suppressed 752 times is not
# really enabled.
#
# Fixing them all is not this script's job. Stopping the number from growing is: that turns a
# large debt into a fixed one, which can then be paid down opportunistically. Lower the ceiling
# whenever the real count drops, and the ratchet tightens on its own.
#
# Wired into CI as of #1498. It was not, originally -- the comment on the make target explained
# that ci.yml belonged to another agent under #1328 -- and a gate nobody runs does not gate: the
# count reached 757 against a ceiling of 752 without anything failing.
# Raised 748 -> 752 by #1152, deliberately and with the four named here, because the script
# asks for exactly that rather than a silent bump. All four are deferred cleanup in the new
# location-stats code where the error is unactionable or already reported elsewhere, and each
# carries a comment beside it saying which:
#
#   pkg/db/location_stats.go       tx.Rollback   -- returns sql.ErrTxDone after a good Commit
#   pkg/db/location_stats.go       stmt.Close    -- driver resource release, after the writes
#   pkg/db/location_stats.go       rows.Close    -- same failure rows.Err() already reports
#   pkg/db/location_stats_test.go  rows.Close    -- test read-back
#
# Three further suppressions this feature originally had were removed rather than counted: a
# failed stats write, a failed periodic flush and a failed flush on shutdown now log, because
# each of those silently loses a whole period of counts.
# Lowered 744 -> 742 by #2020: extracting the client version/OS bookkeeping out of both
# registration handlers left one UpdateUser call where there had been two, and its error is now
# logged rather than suppressed -- errcheck runs with check-blank, so `_ =` never satisfied it.
#
# 742 -> 741 by #2032, the same way: the access-control stamping loop became one
# resolveAccessControls, and the edge copy's discarded UpdateSubdomainReservation error is now
# logged. Worth knowing for the next person who lowers this: the count above is a grep, so it
# counts the suppression's spelling in COMMENTS too. #2032's first draft explained the removal in
# a doc comment that quoted the literal, and the total did not move -- a real removal cancelled by
# prose about it. Describe a suppression, do not quote it.
# 741 -> 739 by #2038, both in tests whose sleeps were being made to prove something. The edge
# keepalive test now checks that its Ping writes actually succeeded, and the maintenance-mode
# test checks that the lease it terminates was really registered -- in both cases the
# suppressed error was the difference between the assertion meaning something and meaning
# nothing.
# 725 -> 723 by #2552: the upgrade migration discarded both autostart re-registrations, which is
# how a gateway-driven move left autostart pointing at the binary it had just removed. Both
# errors are now reported, with the child's output.
# 723 -> 722 by #2553: the migration removed the old binary first and discarded the result. It
# is now removed last, only once nothing names it, and a failure to remove it is reported.
# 722 -> 721 by #2560: -preserve-host's LFT_PRESERVE_HOST export moved out of main.go and now
# logs a failure instead of discarding it.
# 721 -> 714 by #2708: seven tests recovered a deliberate nil-pointer fault, which is what trips
# golang/go#81238 on Windows/Intel CI hosts. They asserted nothing and are gone.
CEILING="${LFT_NOLINT_CEILING:-713}"

count() {
    grep -rho 'nolint:[a-z,]*' --include='*.go' pkg/ cmd/ 2>/dev/null \
        | grep -c 'errcheck' || true
}

# How many Go files the count above actually looked at.
#
# Without this the ratchet passes on a scan of NOTHING (#1779). `2>/dev/null` hides a missing
# pkg/ or cmd/, the count comes back 0, 0 is under any ceiling, and the gate reports success --
# then helpfully suggests LOWERING the ceiling to 0, which would permanently disarm it. Measured:
# run from an empty directory it exits 0 with "The count has fallen".
#
# A wrong working directory, a rename, or a future change to the --include set all produce that
# shape, and none of them look like a failure.
corpus_size() {
    find pkg cmd -name '*.go' -type f 2>/dev/null | wc -l | tr -d ' '
}

# A floor, not an exact figure: the point is to tell "hundreds of files" from "none", not to
# encode a number that needs maintaining. The tree holds several hundred.
MIN_GO_FILES="${LFT_NOLINT_MIN_FILES:-100}"
CORPUS="$(corpus_size)"
if [ "$CORPUS" -lt "$MIN_GO_FILES" ]; then
    echo "FAILED: only $CORPUS Go files found under pkg/ and cmd/ (expected at least $MIN_GO_FILES)."
    echo "The suppression count is therefore meaningless -- a scan of nothing counts zero and"
    echo "would pass. Run this from the repository root."
    exit 1
fi

ACTUAL="$(count)"

echo "//nolint:errcheck suppressions: $ACTUAL (ceiling $CEILING)"

if [ "$ACTUAL" -gt "$CEILING" ]; then
    echo
    echo "FAILED: $((ACTUAL - CEILING)) more suppression(s) than the ceiling allows."
    echo "Handle the error, or if it genuinely cannot be acted on, say why in a comment"
    echo "beside the nolint and raise the ceiling in this script deliberately."
    exit 1
fi

if [ "$ACTUAL" -lt "$CEILING" ]; then
    echo "The count has fallen. Lower LFT_NOLINT_CEILING in this script to $ACTUAL to keep the ratchet tight."
fi
