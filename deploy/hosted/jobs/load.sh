#!/bin/sh
# The nightly load (ADR 0103): taps through network-sim's load generator (POST /v1/load) with Ada's card, which the
# reset's seed (scripts/demo.sh) keeps in DRIZZLE_DEMO_STATE. It prints the run's summary.
#   DRIZZLE_NETWORK_SIM_URL     network-sim's control API (default http://network-sim:8091, inside the cluster)
#   DRIZZLE_LOAD_AUTH           user:password for the control paths' basic auth, when the URL is behind the edge
#   DRIZZLE_LOAD_RATE, DRIZZLE_LOAD_SECONDS, DRIZZLE_LOAD_AMOUNT_MINOR   taps a second, for how long, and each one's amount
#   DRIZZLE_LOAD_KEY            the Idempotency-Key, so a retried run is not a second run (default: today's UTC date)
# The password and the card number go to curl on stdin, never in argv.
set -eu

die() { printf 'load: %s\n' "$*" >&2; exit 1; }

state=${DRIZZLE_DEMO_STATE:-}
[ -n "$state" ] || die "DRIZZLE_DEMO_STATE is not set"
[ -r "$state" ] || die "no $state: the reset's seed has not run"
card=$(sed -n 's/^CARD_NUMBER=//p' "$state")
expiry=$(sed -n 's/^CARD_EXPIRY=//p' "$state")
case "$card$expiry" in '' | *[!0-9]*) die "$state holds no card number and expiry" ;; esac

url=${DRIZZLE_NETWORK_SIM_URL:-http://network-sim:8091}
rate=${DRIZZLE_LOAD_RATE:-5}
seconds=${DRIZZLE_LOAD_SECONDS:-60}
amount=${DRIZZLE_LOAD_AMOUNT_MINOR:-1}
key=${DRIZZLE_LOAD_KEY:-nightly-load-$(date -u +%Y-%m-%d)}
case "$rate$seconds$amount" in *[!0-9]*) die "DRIZZLE_LOAD_RATE, DRIZZLE_LOAD_SECONDS and DRIZZLE_LOAD_AMOUNT_MINOR are whole numbers" ;; esac
case $key in *[!A-Za-z0-9._:-]*) die "DRIZZLE_LOAD_KEY may hold only letters, digits and . _ : -" ;; esac

# curl's config syntax: a double-quoted value escapes backslash and double quote.
quote() { printf '%s' "$1" | sed 's/[\\"]/\\&/g'; }
{
	printf 'header = "Content-Type: application/json"\nheader = "Idempotency-Key: %s"\n' "$key"
	printf 'data = "{\\"cards\\":[{\\"pan\\":\\"%s\\",\\"expiry\\":\\"%s\\"}],' "$card" "$expiry"
	printf '\\"rate_per_second\\":%s,\\"duration_seconds\\":%s,\\"amount_minor\\":%s}"\n' "$rate" "$seconds" "$amount"
	[ -z "${DRIZZLE_LOAD_AUTH:-}" ] || printf 'user = "%s"\n' "$(quote "$DRIZZLE_LOAD_AUTH")"
} | curl -fsS -K - --max-time $((seconds + 300)) -X POST "$url/v1/load"
echo
