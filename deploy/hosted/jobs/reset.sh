#!/bin/sh
# Usage: reset.sh stop|scale-down|databases|temporal|start
# The nightly demo reset (ADR 0103), one step per call, so each step runs in the image that has its tool. The reset
# CronJob runs them in this order, with the setup Job's migrate and connectors steps between temporal and start, and
# Ada's story (scripts/demo.sh) last:
#   stop        each outbox connector stopped, its offsets deleted, then removed, so its slot can be dropped and the
#               connector starts over on the new database (curl, Kafka Connect)
#   scale-down  the services that use the demo databases scaled to zero, and their pods gone (curl, Kubernetes API)
#   databases   the demo databases' replication slots dropped, then each demo database dropped and created again (psql)
#   temporal    every workflow deleted, so the seed's day close and settlement are new runs, not the old day's (temporal)
#   start       the connectors running, then the services scaled back up and ready (curl, Kubernetes API)
# Every step refuses unless DRIZZLE_DEMO_RESET_CONFIRM equals DRIZZLE_DEMO_RESET_EXPECT, the cluster's ConfigMap value.
# The demo databases are the ones the Postgres init script creates (DRIZZLE_DEMO_DATABASES_SQL); no other is touched.
# DRIZZLE_DEMO_PSQL is the psql command, so Compose can pass `docker compose exec -T postgres psql -U drizzle`.
# DRIZZLE_DEMO_COMPOSE, when set, is the docker compose command of the Compose fallback (deploy/hosted/compose): scale-down
# and start then stop and start the services with it instead of calling the Kubernetes API, and DRIZZLE_DEMO_TEMPORAL is
# the temporal command (its admin-tools image runs through Compose too). Unset, the script runs as the CronJob does.
set -eu

die() { printf 'reset: %s\n' "$*" >&2; exit 1; }

[ -n "${DRIZZLE_DEMO_RESET_EXPECT:-}" ] || die "DRIZZLE_DEMO_RESET_EXPECT is not set: this is not a demo, nothing was reset"
[ "${DRIZZLE_DEMO_RESET_CONFIRM:-}" = "$DRIZZLE_DEMO_RESET_EXPECT" ] ||
	die "DRIZZLE_DEMO_RESET_CONFIRM does not match this demo's value: nothing was reset"

connect=${CONNECT_URL:-http://connect:8083}
deployments=${DRIZZLE_DEMO_DEPLOYMENTS:-ledger policy accounts-api card-auth network-sim bank-sim pour signer treasury recon}
wait_tries=${DRIZZLE_DEMO_WAIT_TRIES:-300} # two seconds apart
compose=${DRIZZLE_DEMO_COMPOSE:-}

# until_ok WHAT CMD... reruns CMD every two seconds until it succeeds.
until_ok() {
	what=$1
	shift
	tries=0
	until "$@"; do
		tries=$((tries + 1))
		[ "$tries" -lt "$wait_tries" ] || die "gave up waiting for $what"
		sleep 2
	done
}

# connectors prints the outbox connectors' names, and fails when Connect does not answer.
connectors() {
	body=$(curl -fsS "$connect/connectors") || return 1
	printf '%s\n' "$body" | tr -d '[]" \n' | tr ',' '\n' | grep '^outbox-' || true
}
status_has() { curl -fsS "$connect/connectors/$1/status" | grep -Eq "$2"; }

# kube METHOD PATH [curl args] calls the Kubernetes API as the pod's service account; the token goes in on stdin, not
# argv. The API pretty-prints for a curl user agent, so the matches below allow a space after each colon.
sa=/var/run/secrets/kubernetes.io/serviceaccount
kube() {
	method=$1 path=$2
	shift 2
	printf 'header = "Authorization: Bearer %s"\n' "$(cat "$sa/token")" |
		curl -fsS -K - --cacert "$sa/ca.crt" -X "$method" "https://kubernetes.default.svc$path" "$@"
}
deployment() { echo "/apis/apps/v1/namespaces/$(cat "$sa/namespace")/deployments/$1"; }
scale() {
	kube PATCH "$(deployment "$1")/scale" -H 'Content-Type: application/merge-patch+json' \
		--data "{\"spec\":{\"replicas\":$2}}" >/dev/null
}
no_pods() { kube GET "/api/v1/namespaces/$(cat "$sa/namespace")/pods?labelSelector=app%3D$1" | grep -Eq '"items": ?\[\]'; }
ready() { kube GET "$(deployment "$1")" | grep -Eq '"readyReplicas": ?1([^0-9]|$)'; }

case ${1:-} in
stop)
	names=$(connectors)
	for c in $names; do
		curl -fsS -X PUT "$connect/connectors/$c/stop" >/dev/null
		until_ok "connector $c to stop" status_has "$c" '"connector": ?\{[^}]*"state": ?"STOPPED"'
		curl -fsS -X DELETE "$connect/connectors/$c/offsets" >/dev/null
		curl -fsS -X DELETE "$connect/connectors/$c" >/dev/null
		echo "reset: connector $c removed"
	done
	;;
scale-down)
	# Every demo service runs one replica (deploy/k8s), so start brings back one. Counts are not recorded: a retried pod
	# would record the zeros.
	if [ -n "$compose" ]; then
		# shellcheck disable=SC2086 # the command and the service names are words
		$compose stop $deployments
	else
		for d in $deployments; do scale "$d" 0; done
		for d in $deployments; do until_ok "$d to stop" no_pods "$d"; done
	fi
	echo "reset: scaled down $deployments"
	;;
databases)
	sql=${DRIZZLE_DEMO_DATABASES_SQL:-deploy/compose/postgres/init/01-databases.sql}
	dbs=$(sed -n 's/^CREATE DATABASE \([a-z_][a-z0-9_]*\);$/\1/p' "$sql")
	[ -n "$dbs" ] || die "no CREATE DATABASE line in $sql"
	# shellcheck disable=SC2086 # one quoted name per database
	list=$(printf "'%s'," $dbs)
	# A slot still in use fails the first statement, so nothing is dropped while a connector reads.
	{
		printf 'select pg_drop_replication_slot(slot_name) from pg_replication_slots where database in (%s);\n' "${list%,}"
		for db in $dbs; do printf 'drop database if exists %s with (force);\ncreate database %s;\n' "$db" "$db"; done
	} | ${DRIZZLE_DEMO_PSQL:-psql} -v ON_ERROR_STOP=1 -q >/dev/null
	echo "reset: dropped and created" $dbs
	;;
temporal)
	# One batch runs at a time per namespace, so a refused start is retried until the namespace is empty.
	at="--address ${TEMPORAL_ADDRESS:-temporal:7233} --namespace ${DRIZZLE_TEMPORAL_NAMESPACE:-default}"
	temporal=${DRIZZLE_DEMO_TEMPORAL:-temporal}
	empty() {
		# shellcheck disable=SC2086 # $at is two flags, $temporal a command
		[ "$($temporal workflow count $at)" = "Total: 0" ] && return 0
		# shellcheck disable=SC2086
		$temporal workflow delete $at --query "WorkflowId != ''" --yes --reason "demo reset" >/dev/null 2>&1 || true
		return 1
	}
	until_ok "Temporal to delete every workflow" empty
	echo "reset: no workflows left"
	;;
start)
	names=$(connectors)
	for c in $names; do
		until_ok "connector $c to run" status_has "$c" '"tasks": ?\[[^]]*"state": ?"RUNNING"'
	done
	if [ -n "$compose" ]; then
		# Not --no-deps: Compose starts the services in their depends_on order (treasury needs the signer up, and its
		# restart policy is "no"), and --wait returns when each is healthy.
		# shellcheck disable=SC2086
		$compose up -d --wait $deployments
	else
		for d in $deployments; do scale "$d" 1; done
		for d in $deployments; do until_ok "$d to be ready" ready "$d"; done
	fi
	echo "reset: $deployments ready"
	;;
*) die "unknown step '${1:-}': stop, scale-down, databases, temporal or start" ;;
esac
