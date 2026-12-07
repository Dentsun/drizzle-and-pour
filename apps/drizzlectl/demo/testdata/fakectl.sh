#!/bin/sh
# A stand-in for drizzlectl that answers the way the stack does and logs every call to $FAKE_DIR/log.
D=${FAKE_DIR:?}
echo "$*" >>"$D/log"
case $1 in
signup)
	[ -z "${FAKE_REFUSE_SIGNUP:-}" ] || { echo "drizzlectl: idempotency_conflict (HTTP 409)" >&2; exit 1; }
	printf 'customer_id %s\naccount_id acct-1\n' "${FAKE_CUSTOMER:-c1}" ;;
login) echo "logged in" ;;
card)
	case $2 in
	issue)
		n=$(cat "$D/cards" 2>/dev/null || echo 0)
		n=$((n + 1))
		echo "$n" >"$D/cards"
		printf 'card_id card-%s\nnumber 400000000000000%s\nexpiry 2912\n' "$n" "$n" ;;
	update) printf 'card_id x\nupdated\n' ;;
	esac ;;
tap)
	shift
	amt='' mer='' key=''
	while [ $# -gt 0 ]; do
		case $1 in --amount) amt=$2; shift ;; --merchant) mer=$2; shift ;; --key) key=$2; shift ;; esac
		shift
	done
	if [ "$amt" = 400.00 ]; then c=51
	elif [ -n "$mer" ]; then c=57
	elif [ "$amt" = 50.01 ]; then c=61
	elif [ -n "$key" ]; then c=00
	else c=51; fi
	printf 'response_code %s\napproval_code A1\nlifecycle_id 000000000000001\n' "$c" ;;
fund) echo "status delivered" ;;
treasury)
	case $2 in
	balances)
		if [ -f "$D/topped" ]; then b=500000000; else b=0; fi
		printf 'treasury_address 0x1\nblock_number 1\ntreasury_base %s\n' "$b" ;;
	topup) : >"$D/topped" ;;
	esac ;;
capture) echo "capture_id cap-1" ;;
close-day) echo "business_date 2026-12-06 status ${FAKE_DAY_STATUS:-settled} records 1 net 540" ;;
status) printf 'posted 9460\nheld 0\navailable 9460\nholds 0\n' ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
