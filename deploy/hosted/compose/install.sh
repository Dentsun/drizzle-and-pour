#!/bin/sh
# Usage: install.sh [--dry-run] [--no-cron]
#        install.sh --down [--dry-run]
# The Compose fallback (ADR 0105), one command: the stack behind Caddy, seeded, with the nightly reset and load in the
# host's cron. Run it from a checkout, as the user who should own the cron lines and the demo state. Safe to run again: it
# keeps the Secrets and the password hash, and replaces its own cron block.
#   --dry-run   print every step and the commands, run none. No secret value is printed, dry or not
#   --no-cron   leave the crontab alone, on install and on --down (the local check uses it)
#   --down      remove the cron block, then the containers and volumes (the data goes with them)
# Environment: DRIZZLE_DOMAIN (the hosted name's suffix, default localhost), HOSTED_SECRETS_DIR, DRIZZLE_CADDY_HTTP_PORT and
# DRIZZLE_CADDY_HTTPS_PORT (default 80 and 443), DRIZZLE_COMPOSE_SUBNET (default 172.29.250.0/24, the trusted proxies).
set -eu
. "$(dirname "$0")/env.sh"
cd "$ROOT"

dry='' cron=1 down=''
for a in "$@"; do
	case $a in
	--dry-run) dry=1 ;;
	--no-cron) cron='' ;;
	--down) down=1 ;;
	*) die "unknown option $a: usage is install.sh [--dry-run] [--no-cron] or install.sh --down" ;;
	esac
done

n=0
step() {
	n=$((n + 1))
	printf 'step %s: %s\n' "$n" "$*"
}
# run CMD... prints the command, and runs it unless --dry-run. The commands name files, never values.
run() {
	printf '  %s\n' "$*"
	[ -n "$dry" ] || "$@"
}

nightly="$ROOT/deploy/hosted/compose/nightly.sh"
# The cron environment is bare, so the block carries every setting that shapes the Compose configuration: the three
# below always, and each of the others when the installer set it (a nightly run that computes another configuration makes
# `up` recreate containers). All are paths and names, no secret.
vars="COMPOSE_PROJECT_NAME=$COMPOSE_PROJECT_NAME
DRIZZLE_DOMAIN=$DRIZZLE_DOMAIN
HOSTED_SECRETS_DIR=$SECRETS"
for v in DRIZZLE_COMPOSE_SUBNET DRIZZLE_DEMO_STATE_DIR DRIZZLE_CADDY_HTTP_PORT DRIZZLE_CADDY_HTTPS_PORT DRIZZLE_CONNECT_PORT DRIZZLE_NETWORK_SIM_PORT; do
	eval "val=\${$v:-}"
	[ -z "$val" ] || vars="$vars
$v=$val"
done
block="# BEGIN drizzle-demo
CRON_TZ=UTC
$vars
0 2 * * * DRIZZLE_DEMO_RESET_CONFIRM=drizzle-demo flock -n /tmp/drizzle-demo.lock sh $nightly reset >>$ROOT/deploy/hosted/compose/nightly.log 2>&1
0 4 * * * flock -n /tmp/drizzle-demo.lock sh $nightly load >>$ROOT/deploy/hosted/compose/nightly.log 2>&1
# END drizzle-demo"
without_block() { crontab -l 2>/dev/null | sed '/^# BEGIN drizzle-demo$/,/^# END drizzle-demo$/d' || true; }

if [ -n "$down" ]; then
	if [ -n "$cron" ]; then
		step "remove the cron lines"
		if [ -n "$dry" ]; then echo "  crontab: delete the drizzle-demo block"; else without_block | crontab -; fi
	fi
	step "remove the containers and volumes"
	run $COMPOSE --profile seed down -v --remove-orphans
	exit 0
fi

step "check the host tools"
need="docker make openssl curl go"
[ -z "$cron" ] || need="$need flock crontab"
if [ -n "$dry" ]; then
	echo "  needs on PATH: $need, and docker compose"
else
	for t in $need; do command -v "$t" >/dev/null || die "$t is not on PATH"; done
	docker compose version >/dev/null || die "docker compose is not installed"
fi

step "write the Secrets"
if [ -f "$SECRETS/pg.env" ] && [ -f "$SECRETS/app.env" ]; then
	echo "  keeping the files in $SECRETS"
else
	# Prints the basic-auth password once, to this terminal.
	run make hosted-secrets HOSTED_SECRETS_DIR="$SECRETS"
fi

step "write the dev certificates"
run make certs

step "hash the basic-auth password for Caddy"
users="$SECRETS/caddy-users"
image=$(sed -n 's/^ *image: *\(caddy:[^ ]*\)$/\1/p' "$ROOT/deploy/hosted/compose/compose.hosted.yml")
[ -n "$image" ] || die "no caddy image in compose.hosted.yml"
if [ -f "$users" ]; then
	echo "  keeping $users"
else
	echo "  docker run --rm -i $image caddy hash-password   (the password from app.env on stdin; the hash goes to $users)"
	if [ -z "$dry" ]; then
		pw=$(sed -n 's/^DRIZZLE_DASHBOARD_OPS_AUTH=ops://p' "$SECRETS/app.env")
		[ -n "$pw" ] || die "app.env has no DRIZZLE_DASHBOARD_OPS_AUTH=ops:<password>"
		# caddy reads one line from a pipe, so the newline matters.
		hash=$(printf '%s\n' "$pw" | docker run --rm -i "$image" caddy hash-password)
		[ -n "$hash" ] || die "caddy hash-password printed nothing"
		(umask 077 && printf 'ops %s\n' "$hash" >"$users")
	fi
fi

# Treasury exits at start when no token is deployed, so the chain stack comes first (make demo does the same).
step "start the chain stack"
run $COMPOSE up -d --wait --build anvil token-deploy

step "build and start the stack behind Caddy"
run $COMPOSE --profile seed build seed
run $COMPOSE up -d --wait --build

step "seed Ada's story"
run sh "$nightly" seed

if [ -n "$cron" ]; then
	step "install the cron lines"
	if [ -n "$dry" ]; then
		echo "  crontab: replace the drizzle-demo block with:"
		printf '%s\n' "$block"
	else
		{ without_block; printf '%s\n' "$block"; } | crontab -
		echo "  installed; the host's cron runs them at 02:00 and 04:00 UTC"
	fi
else
	step "skip the cron lines (--no-cron)"
fi

printf 'done. Point these names at this host (A records), then open them:\n'
for h in drizzle accounts.drizzle network.drizzle temporal.drizzle grafana.drizzle; do
	printf '  https://%s.%s\n' "$h" "$DRIZZLE_DOMAIN"
done
echo "The control paths and the Temporal UI ask for user ops; the password is the one make hosted-secrets printed."
