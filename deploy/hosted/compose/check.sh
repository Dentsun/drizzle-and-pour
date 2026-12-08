#!/bin/sh
# Usage: check.sh   (make hosted-compose-check)
# The Compose fallback on this machine, behind Caddy, then taken down. Run it under the Docker lock after make hosted-secrets;
# it needs the ports below and the service ports free, so stop any other stack and k3d cluster first.
#   1. install.sh --no-cron: the whole stack comes up behind Caddy and is seeded
#   2. nightly.sh reset once: the demo databases are dropped and created again and the seed runs again, so Ada's customer
#      in the state file is a new one
#   3. the edge tests of test/k8s against Caddy: control paths answer 401 with a Basic challenge without the password, the
#      acquirer path answers, nothing routes to the ops gRPC, Grafana is read-only
# The stack is removed at the end, pass or fail.
set -eu
. "$(dirname "$0")/env.sh"
cd "$ROOT"

[ -f "$SECRETS/pg.env" ] && [ -f "$SECRETS/app.env" ] || die "no Secrets in $SECRETS: run make hosted-secrets first"
export DRIZZLE_DOMAIN=localhost
export DRIZZLE_CADDY_HTTP_PORT=${DRIZZLE_CADDY_HTTP_PORT:-28080} DRIZZLE_CADDY_HTTPS_PORT=${DRIZZLE_CADDY_HTTPS_PORT:-28443}

trap 'sh "$ROOT/deploy/hosted/compose/install.sh" --down --no-cron >/dev/null 2>&1 || true' EXIT
sh deploy/hosted/compose/install.sh --no-cron

state=${DRIZZLE_DEMO_STATE_DIR:-$SECRETS/demo-state}/ada.env
customer() { sed -n 's/^CUSTOMER=//p' "$state"; }
before=$(customer)
[ -n "$before" ] || die "the seed left no customer in $state"

DRIZZLE_DEMO_RESET_CONFIRM=drizzle-demo sh deploy/hosted/compose/nightly.sh reset
after=$(customer)
[ -n "$after" ] && [ "$after" != "$before" ] || die "the reset did not start the demo over: Ada's customer is unchanged"
echo "check: the reset ran once and Ada is a new customer"

DRIZZLE_HOSTED_HTTPS=127.0.0.1:$DRIZZLE_CADDY_HTTPS_PORT DRIZZLE_HOSTED_HTTP=127.0.0.1:$DRIZZLE_CADDY_HTTP_PORT \
	DRIZZLE_HOSTED_SECRETS="$SECRETS" \
	go test -tags compose -count=1 -timeout 10m \
	-run 'TestK3d_(PublicSurfaceAnswersAsListed|ControlPathsNeedBasicAuth|AcquirerPathStaysPublic|OpsGrpcHasNoRoute|TemporalUIRequiresBasicAuth|GrafanaAnonymousReadOnly)$' ./test/k8s/
