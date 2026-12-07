#!/bin/sh
# Initializes the SoftHSM2 token on first start (an empty token volume), then runs the signer. The user PIN and the
# security officer PIN (needed only for that first start) come from the environment only.
set -eu
: "${DRIZZLE_HSM_PIN:?DRIZZLE_HSM_PIN is required}"
: "${DRIZZLE_HSM_TOKEN:=drizzle}"
: "${DRIZZLE_HSM_LIB:=$(find /usr/lib -name libsofthsm2.so | head -n 1)}"
export DRIZZLE_HSM_TOKEN DRIZZLE_HSM_LIB

if ! softhsm2-util --show-slots | grep -Eq "^[[:space:]]*Label:[[:space:]]+${DRIZZLE_HSM_TOKEN}[[:space:]]*$"; then
  : "${DRIZZLE_HSM_SO_PIN:?DRIZZLE_HSM_SO_PIN is required to initialize the token}"
  softhsm2-util --init-token --free --label "$DRIZZLE_HSM_TOKEN" --so-pin "$DRIZZLE_HSM_SO_PIN" --pin "$DRIZZLE_HSM_PIN"
fi
exec /signer
