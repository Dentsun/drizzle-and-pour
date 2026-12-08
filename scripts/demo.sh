#!/bin/sh
# Ada's day, told through drizzlectl and nothing else (ADR 0093): sign up, a card, $100.00 by bank transfer, a coffee,
# three declines, the same tap three times, the day closed and settled on chain. `make demo` brings the stack up and runs
# this; Compose is not touched here.
#
# Re-running is safe. Sign-up replays by email, the bank transfer and the tap and capture carry keys derived from Ada's
# account and card, and the closed day is remembered, so a second run changes nothing. The API shows a card number once, so
# the card, the generated password and the closed day are kept in an owner-only file (DRIZZLE_DEMO_STATE). The file is
# checked against the customer sign-up returns (the account ID is derived from the email, so it survives `make down`; the
# customer ID is made by the database), so after `make down` the story starts over.
set -eu

CTL=${DRIZZLE_CTL:-drizzlectl}
EMAIL=${DRIZZLE_DEMO_EMAIL:-ada@example.test}
STATE=${DRIZZLE_DEMO_STATE:-${XDG_CONFIG_HOME:-${HOME:-.}/.config}/drizzlectl-demo/ada.env}
TREASURY_FLOOR=100000000 # base units ($100.00): below this treasury is topped up
CASINO=SIMCASINO000001   # network-sim's merchant in category 7995

say() { printf '==> %s\n' "$*"; }
die() { printf 'demo: %s\n' "$*" >&2; exit 1; }

# field NAME prints the value of the first "NAME value" line of drizzlectl output read from stdin.
field() { sed -n "s/^$1 //p" | sed -n 1p; }

save() {
	(umask 077 && mkdir -p "$(dirname "$STATE")")
	(umask 077 && printf 'PASSWORD=%s\nCUSTOMER=%s\nACCOUNT=%s\nCARD_ID=%s\nCARD_NUMBER=%s\nCARD_EXPIRY=%s\nCLOSED=%s\n' \
		"$PASSWORD" "$CUSTOMER" "$ACCOUNT" "$CARD_ID" "$CARD_NUMBER" "$CARD_EXPIRY" "$CLOSED" >"$STATE")
}

# tap AMOUNT [tap flags] taps Ada's card and prints drizzlectl's answer.
tap() { "$CTL" tap --card "$CARD_NUMBER" --expiry "$CARD_EXPIRY" --amount "$@"; }

# await_code WANT AMOUNT [tap flags] taps with a fresh key each time until the issuer answers WANT (one code, or several
# separated by spaces). policy hears of a new card
# or rule through Kafka, so the first answers can be 14 or the old rule's; a decline places no hold, and a stored reply would
# repeat the old answer, so these taps are never keyed.
await_code() {
	want=$1
	shift
	tries=0
	while :; do
		out=$(tap "$@")
		got=$(printf '%s\n' "$out" | field response_code)
		case " $want " in *" $got "*) return 0 ;; esac
		tries=$((tries + 1))
		[ "$tries" -lt 60 ] || die "the issuer answered '$got', not $want, after $tries taps: are the events flowing?"
		sleep 1
	done
}

PASSWORD='' CUSTOMER='' ACCOUNT='' CARD_ID='' CARD_NUMBER='' CARD_EXPIRY='' CLOSED=''
if [ -f "$STATE" ]; then
	# shellcheck disable=SC1090 # the file is written by save() above: names and hex or digits only
	. "$STATE"
fi
if [ -z "$PASSWORD" ]; then
	PASSWORD=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
	[ -n "$PASSWORD" ] || die "could not generate a password"
fi
save # before the sign-up, so a run that fails later still knows the password the account was made with

say "sign up Ada ($EMAIL), or find her again"
out=$("$CTL" signup --email "$EMAIL" --password "$PASSWORD") ||
	die "$EMAIL exists with another password and the saved one is gone: run make down for a clean run"
signed=$(printf '%s\n' "$out" | field account_id)
customer=$(printf '%s\n' "$out" | field customer_id)
[ -n "$signed" ] && [ -n "$customer" ] || die "sign-up returned no account"
if [ "$customer" != "$CUSTOMER" ]; then # a new database: nothing saved about the old one holds
	CUSTOMER=$customer ACCOUNT=$signed CARD_ID='' CARD_NUMBER='' CARD_EXPIRY='' CLOSED=''
fi
"$CTL" login --email "$EMAIL" --password "$PASSWORD" >/dev/null
fresh=''
if [ -z "$CARD_ID" ]; then
	say "issue Ada a card"
	out=$("$CTL" card issue --account "$ACCOUNT")
	CARD_ID=$(printf '%s\n' "$out" | field card_id)
	CARD_NUMBER=$(printf '%s\n' "$out" | field number)
	CARD_EXPIRY=$(printf '%s\n' "$out" | field expiry)
	[ -n "$CARD_ID" ] && [ -n "$CARD_NUMBER" ] && [ -n "$CARD_EXPIRY" ] || die "the card reply had no number"
	fresh=1
else
	say "Ada already has her card"
fi
save

if [ -n "$fresh" ]; then
	say "wait until the issuer knows the card (it answers 51, no funds yet)"
	await_code 51 4.50
fi

say "Ada's bank sends \$100.00 by ACH; wait until it is posted"
"$CTL" fund --via ach --account "$ACCOUNT" --amount 100.00 --key "ada-$ACCOUNT" >/dev/null

say "check that treasury can pay the day's settlement"
out=$("$CTL" treasury balances)
base=$(printf '%s\n' "$out" | field treasury_base)
if [ "${base:-0}" -lt "$TREASURY_FLOOR" ]; then
	"$CTL" treasury topup --amount 500.00 >/dev/null
	tries=0
	until [ "${base:-0}" -ge "$TREASURY_FLOOR" ]; do
		tries=$((tries + 1))
		[ "$tries" -le 90 ] || die "the top-up is not on chain after $tries tries"
		sleep 1
		out=$("$CTL" treasury balances)
		base=$(printf '%s\n' "$out" | field treasury_base)
	done
fi

say "Ada taps her card for a \$4.50 coffee"
out=$(tap 4.50 --key "coffee-$CARD_ID")
[ "$(printf '%s\n' "$out" | field response_code)" = 00 ] || die "the coffee was declined: $out"
lifecycle=$(printf '%s\n' "$out" | field lifecycle_id)
say "approved, lifecycle $lifecycle"

say "three declines: more than she has, a blocked category, over the daily limit"
await_code "51 61" 400.00 # a rerun already has the $50.00 daily limit, which answers 61 before funds are looked at
"$CTL" card update --card "$CARD_ID" --block-mcc 7995 --daily-limit 50.00 >/dev/null
await_code 57 9.00 --merchant "$CASINO"
await_code 61 50.01

say "the same coffee sent three more times is still one purchase"
for n in 1 2 3; do
	out=$(tap 4.50 --key "coffee-$CARD_ID")
	[ "$(printf '%s\n' "$out" | field response_code)" = 00 ] && [ "$(printf '%s\n' "$out" | field lifecycle_id)" = "$lifecycle" ] ||
		die "send $n of the coffee did not repeat the first answer: $out"
done

if [ -n "$CLOSED" ]; then
	say "the day is already closed and settled"
else
	say "the merchant clears the coffee at \$5.40 with the tip"
	"$CTL" capture --lifecycle "$lifecycle" --amount 5.40 --key "clear-$CARD_ID" >/dev/null
	say "close the day and settle it on chain"
	out=$("$CTL" close-day)
	printf '%s\n' "$out"
	case $out in
	*" status settled"*) ;;
	*) die "the day did not settle" ;;
	esac
	CLOSED=1
	save
fi

say "Ada's account"
"$CTL" login --email "$EMAIL" --password "$PASSWORD" >/dev/null
"$CTL" status --account "$ACCOUNT"

say "look around (sign in to the dashboard as $EMAIL; the password is in $STATE)"
printf '    dashboard      http://127.0.0.1:%s\n' "${DRIZZLE_DASHBOARD_PORT:-8092}"
printf '    ops view       http://127.0.0.1:%s/ops/days\n' "${DRIZZLE_DASHBOARD_PORT:-8092}"
printf '    grafana        http://127.0.0.1:%s\n' "${DRIZZLE_GRAFANA_PORT:-3000}"
printf '    temporal ui    http://127.0.0.1:%s\n' "${DRIZZLE_TEMPORAL_UI_PORT:-8080}"
