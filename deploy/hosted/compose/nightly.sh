#!/bin/sh
# Usage: nightly.sh seed|reset|load
# The Compose fallback's nightly jobs, the ones install.sh puts in cron. They are the cluster's CronJobs (deploy/hosted/jobs)
# on a host: the same scripts, with Compose in place of the Kubernetes API.
#   seed   Ada's story (scripts/demo.sh) in the seed container; her card and password stay in
#          $DRIZZLE_DEMO_STATE_DIR/ada.env (default .secrets/demo-state, owner-only)
#   reset  the demo put back to the seed: connectors out, services stopped, the demo databases dropped and created again,
#          Temporal emptied, migrations and connectors re-run, services back, then the seed. Refuses unless
#          DRIZZLE_DEMO_RESET_CONFIRM matches (the cron line sets it); the jobs/reset.sh guard checks it before any step
#   load   the nightly load: taps on Ada's card through network-sim's loopback port, which the hosted host serves only
#          to itself
set -eu
. "$(dirname "$0")/env.sh"
cd "$ROOT"

state=${DRIZZLE_DEMO_STATE_DIR:-$SECRETS/demo-state}
seed() {
	(umask 077 && mkdir -p "$state")
	DRIZZLE_SEED_USER="$(id -u):$(id -g)" DRIZZLE_DEMO_STATE_DIR=$state $COMPOSE --profile seed run --rm -T --no-deps seed
}

case ${1:-} in
seed) seed ;;
reset)
	# The same value as the cluster's demo-reset ConfigMap. The guard compares it with the confirm value of the caller.
	export DRIZZLE_DEMO_RESET_EXPECT=drizzle-demo
	export DRIZZLE_DEMO_COMPOSE="$COMPOSE"
	export DRIZZLE_DEMO_PSQL="$COMPOSE exec -T postgres psql -U drizzle -d postgres"
	export DRIZZLE_DEMO_TEMPORAL="$COMPOSE run --rm -T --no-deps --entrypoint temporal temporal-namespace"
	export CONNECT_URL=http://127.0.0.1:${DRIZZLE_CONNECT_PORT:-19083}
	reset() { sh deploy/hosted/jobs/reset.sh "$1"; }
	reset stop
	reset scale-down
	reset databases
	reset temporal
	# The setup Job's two steps: every service's migrations, then the connectors. They are run, not brought up, because
	# `up` leaves a one-shot that already exited alone.
	$COMPOSE run --rm -T --no-deps migrate
	$COMPOSE run --rm -T --no-deps connectors
	reset start
	seed
	;;
load)
	DRIZZLE_DEMO_STATE=$state/ada.env DRIZZLE_NETWORK_SIM_URL=http://127.0.0.1:${DRIZZLE_NETWORK_SIM_PORT:-8091} \
		sh deploy/hosted/jobs/load.sh
	;;
*) die "usage: nightly.sh seed|reset|load" ;;
esac
