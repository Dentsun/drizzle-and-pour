#!/usr/bin/env bash
# Usage: ach-smoke.sh
# Checks the bank webhook against the running services stack (make up STACKS="postgres kafka temporal obs services"):
# a signed deposit posted twice credits a new customer once, a forged one is refused, and bank-sim's own transfer and
# return reach the account through the shared secret. Needs curl and openssl. Leaves the stack running.
set -euo pipefail

accounts=${DRIZZLE_ACCOUNTS_URL:-http://127.0.0.1:8090}
banksim=http://127.0.0.1:${DRIZZLE_BANK_SIM_PORT:-9161}
# The Compose placeholder, unless the stack was started with its own (read from the environment, never printed).
secret=${DRIZZLE_BANK_SIM_WEBHOOK_SECRET:-dev-bank-webhook-secret-not-a-secret}
run=$(date +%s)-$$

fail() { echo "ach-smoke: $*" >&2; exit 1; }
field() { sed -n "s/.*\"$1\":\"\{0,1\}\([^\",}]*\).*/\1/p" <<<"$2"; }
sign() { printf 'sha256=%s' "$(printf '%s' "$1" | openssl dgst -sha256 -hmac "$secret" | sed 's/^.* //')"; }

# post URL BODY [HEADER...]: prints the status code, a space and the reply body.
post() {
  local url=$1 body=$2
  shift 2
  local headers=()
  for h in "$@"; do headers+=(-H "$h"); done
  curl -sS -X POST "$url" -H 'Content-Type: application/json' "${headers[@]}" --data-binary "$body" -w ' %{http_code}' |
    sed 's/^\(.*\) \([0-9]\{3\}\)$/\2 \1/'
}

webhook() { post "$accounts/v1/webhooks/bank" "$1" "X-Drizzle-Signature: $(sign "$1")"; }

expect() {
  case "$2" in $1) ;; *) fail "$3: got $2, want $1" ;; esac
}

email="ach-smoke-$run@example.com"
creds="{\"email\":\"$email\",\"password\":\"ach smoke password\"}"
reply=$(post "$accounts/v1/customers" "$creds" "Idempotency-Key: ach-smoke-$run")
expect '201 *' "$reply" "sign-up"
account=$(field account_id "$reply")
token=$(field access_token "$(post "$accounts/v1/sessions" "$creds")")
[ -n "$account" ] && [ -n "$token" ] || fail "no account or token from sign-up and login"

posted() {
  field posted_minor "$(curl -sS "$accounts/v1/accounts/$account" -H "Authorization: Bearer $token")"
}

wait_posted() {
  for _ in $(seq 1 60); do
    [ "$(posted)" = "$1" ] && return 0
    sleep 0.5
  done
  fail "$2: posted_minor is $(posted), want $1"
}

deposit="{\"type\":\"deposit\",\"bank_transfer_id\":\"bt_smoke_$run\",\"account_id\":\"$account\",\"amount_minor\":10000}"
expect '200 *"applied"*' "$(webhook "$deposit")" "first delivery"
expect '200 *"duplicate"*' "$(webhook "$deposit")" "second delivery"
expect '401 *"invalid_signature"*' "$(post "$accounts/v1/webhooks/bank" "$deposit" "X-Drizzle-Signature: sha256=00")" "forged delivery"
wait_posted 10000 "after one deposit sent twice"

# bank-sim signs with its own copy of the secret: this proves Compose gives both sides the same one.
transfer=$(post "$banksim/v1/transfers" "{\"account_id\":\"$account\",\"amount_minor\":2500}" "Idempotency-Key: ach-smoke-$run")
expect '201 *' "$transfer" "bank-sim transfer"
wait_posted 12500 "after bank-sim's transfer"
returned=$(post "$banksim/v1/returns" "{\"transfer_id\":\"$(field id "$transfer")\",\"return_id\":\"ret_smoke_$run\"}")
expect '201 *' "$returned" "bank-sim return"
wait_posted 10000 "after bank-sim's return"

echo "ach-smoke: ok (account $account)"
