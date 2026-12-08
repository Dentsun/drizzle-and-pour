#!/bin/sh
# Usage: apply.sh
# The apply step of the hosted deploy (ADR 0103), shared by the VM install and `make hosted-check` on k3d: the Secrets,
# the Drizzle overlay, each app's overlay, then every pod ready. Settings come from the environment; DRY_RUN=1 lists the
# steps and calls nothing.
#   KUBECTL         the command, default `k3s kubectl`; k3d passes `kubectl --context k3d-<cluster>`
#   OVERLAY         the Drizzle overlay, default deploy/hosted; k3d passes deploy/hosted/k3d
#   SECRETS_DIR     pg.env, app.env and edge.env (chain.env on the VM), as `make hosted-secrets` writes them, and
#                   optionally allowance.env, the whole of Allowance's Secret
#   CERTS_DIR       the five files `make certs` writes (Secret mtls-certs)
#   HOSTED_DOMAIN   replaces the placeholder suffix .localhost in every host name; unset on k3d, where it stays
#   APPS            `allowance`, `shop3`, both or neither, with ALLOWANCE_DIR and SHOP3_DIR their checkouts; needs HOSTED_DOMAIN
# No secret is printed or put in a command line: Secrets go in as env files through `create --dry-run=client | apply`.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
KUBECTL=${KUBECTL:-k3s kubectl}
OVERLAY=${OVERLAY:-$root/deploy/hosted}
SECRETS_DIR=${SECRETS_DIR:-$root/deploy/hosted/.secrets}
CERTS_DIR=${CERTS_DIR:-$root/deploy/certs/dev}
HOSTED_DOMAIN=${HOSTED_DOMAIN:-}
APPS=${APPS:-}
NS=drizzle
TIMEOUT=${APPLY_TIMEOUT:-600s}

die() { printf 'apply: %s\n' "$*" >&2; exit 1; }
k() { $KUBECTL "$@"; }

STEPS="crds secrets drizzle"
for app in $APPS; do
	case $app in allowance | shop3) STEPS="$STEPS $app" ;; *) die "unknown app '$app': allowance or shop3" ;; esac
done
STEPS="$STEPS ready"

describe() {
	case $1 in
	crds) echo "wait for Traefik's CRDs, which k3s installs a little after it starts" ;;
	secrets) echo "namespace $NS and Secrets drizzle-pg, drizzle-app, drizzle-edge-auth, drizzle-chain (if chain.env exists) and mtls-certs, from $SECRETS_DIR and $CERTS_DIR" ;;
	drizzle) echo "$OVERLAY: render, replace the host suffix, server dry run, delete the old Jobs, apply, then every Job complete and every pod Ready" ;;
	allowance) echo "allowance-secrets (the file, or generated once), the base from \$ALLOWANCE_DIR, the TLS annotations on its Ingress, a restart, then its Postgres and gateway rolled out" ;;
	shop3) echo "database and role shop3 on the platform Postgres, shop3-app (generated once), the base from \$SHOP3_DIR with its URLs, its Ingress, a restart, then its rollout" ;;
	ready) echo "no pod in the cluster crash-looping or failing to pull its image" ;;
	esac
}

if [ "${DRY_RUN:-}" = 1 ]; then
	printf 'apply dry run: nothing is changed, no command runs\n  kubectl: %s\n  overlay: %s\n  domain: %s\n' "$KUBECTL" "$OVERLAY" "${HOSTED_DOMAIN:-<placeholder kept>}"
	n=0
	total=$(set -- $STEPS && echo $#)
	for s in $STEPS; do
		n=$((n + 1))
		printf 'step %d/%d %s: %s\n' "$n" "$total" "$s" "$(describe "$s")"
	done
	exit 0
fi

[ -z "$APPS" ] || [ -n "$HOSTED_DOMAIN" ] || die "APPS needs HOSTED_DOMAIN: the apps' host names are placeholders until it is set"
case $HOSTED_DOMAIN in *[!a-z0-9.-]* | .* | *.) die "HOSTED_DOMAIN must be a lower-case host name" ;; esac

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
umask 077

# secret NAMESPACE NAME ENVFILE creates or updates a Secret from an env file; no value reaches argv or the terminal.
secret() { k -n "$1" create secret generic "$2" "--from-env-file=$3" --dry-run=client -o yaml | k apply -f - >/dev/null; }
need() { [ -f "$1" ] || die "no $1: run make hosted-secrets (and make certs) first"; }
# A kubectl error stops the script (set -e is off inside `if !`, so the die is explicit); only an empty answer means missing.
exists() { found=$(k -n "$1" get secret "$2" -o name --ignore-not-found) || die "cannot ask the cluster whether Secret $2 exists"; [ -n "$found" ]; }

# render DIR prints the kustomization with the host suffix replaced. Only `.localhost` changes, never a bare
# `localhost`, which the base uses for Kafka's quorum and the probes. A placeholder that survives stops the apply.
render() {
	k kustomize "$1" >"$work/render.yaml"
	if [ -n "$HOSTED_DOMAIN" ]; then
		sed "s/\\.localhost/.$HOSTED_DOMAIN/g" "$work/render.yaml" >"$work/rendered.yaml"
		! grep -q '\.localhost' "$work/rendered.yaml" || die "$1 still has a .localhost host after the replacement"
		cat "$work/rendered.yaml"
	else
		cat "$work/render.yaml"
	fi
}
# apply_file FILE applies a rendered manifest; it refuses one that still has a REPLACE_ME. Files, not pipes, so a failed
# render stops the script (sh has no pipefail).
apply_file() {
	! grep -q 'REPLACE_ME' "$1" || die "a REPLACE_ME is left in $1: a value the overlay must set"
	k apply -f - <"$1"
}
rand() { openssl rand -hex 32; }

step_crds() {
	k wait --for=create --timeout=180s crd/ingressroutes.traefik.io crd/middlewares.traefik.io crd/helmchartconfigs.helm.cattle.io
	k wait --for=condition=established --timeout=180s crd/ingressroutes.traefik.io crd/middlewares.traefik.io crd/helmchartconfigs.helm.cattle.io
}

# check_inputs stops before the first cluster call when a file the steps read is missing.
check_inputs() {
	for f in pg app edge; do need "$SECRETS_DIR/$f.env"; done
	for f in ca signer signer-key treasury treasury-key; do need "$CERTS_DIR/$f.pem"; done
	# The hosted overlay's patch reads Secret drizzle-chain; k3d's overlay uses Anvil and has none.
	[ -z "$HOSTED_DOMAIN" ] || [ -f "$SECRETS_DIR/chain.env" ] ||
		die "no $SECRETS_DIR/chain.env: make hosted-secrets with the DRIZZLE_CHAIN_* variables set, then again"
}

step_secrets() {
	k create namespace "$NS" --dry-run=client -o yaml | k apply -f -
	secret "$NS" drizzle-pg "$SECRETS_DIR/pg.env"
	secret "$NS" drizzle-app "$SECRETS_DIR/app.env"
	secret "$NS" drizzle-edge-auth "$SECRETS_DIR/edge.env"
	if [ -f "$SECRETS_DIR/chain.env" ]; then secret "$NS" drizzle-chain "$SECRETS_DIR/chain.env"; fi
	k -n "$NS" create secret generic mtls-certs \
		"--from-file=$CERTS_DIR/ca.pem" "--from-file=$CERTS_DIR/signer.pem" "--from-file=$CERTS_DIR/signer-key.pem" \
		"--from-file=$CERTS_DIR/treasury.pem" "--from-file=$CERTS_DIR/treasury-key.pem" --dry-run=client -o yaml | k apply -f - >/dev/null
}

step_drizzle() {
	render "$OVERLAY" >"$work/drizzle.yaml"
	k apply --dry-run=server -f - <"$work/drizzle.yaml"
	# A Job's pod template cannot change in place, and every Job here is safe to run again.
	k -n "$NS" delete job --all --ignore-not-found
	k apply -f - <"$work/drizzle.yaml"
	# Before any app is applied, so the apps' restarts never overlap this wait. A Job's pod completes and is never Ready,
	# so the Jobs are waited for separately and their pods left out.
	k -n "$NS" wait --for=condition=complete job --all --timeout="$TIMEOUT"
	k -n "$NS" wait --for=condition=Ready pod -l '!job-name,!batch.kubernetes.io/job-name' --timeout="$TIMEOUT"
}

step_allowance() {
	k create namespace allowance --dry-run=client -o yaml | k apply -f -
	if [ -f "$SECRETS_DIR/allowance.env" ]; then
		secret allowance allowance-secrets "$SECRETS_DIR/allowance.env"
	elif ! exists allowance allowance-secrets; then
		# The keys of deploy/k8s/allowance/secrets.example.env. Its own `make hosted-secrets` refuses any context but k3d.
		pg=$(rand) jwt=$(rand) master=$(rand)
		printf 'ALLOWANCE_JWT_KEY=%s\nALLOWANCE_MASTER_KEY=%s\nALLOWANCE_PG_PASSWORD=%s\nALLOWANCE_DATABASE_URL=postgres://allowance:%s@postgres:5432/allowance_demo?sslmode=disable\n' \
			"$jwt" "$master" "$pg" "$pg" >"$work/allowance.env"
		secret allowance allowance-secrets "$work/allowance.env"
	fi
	render "$ALLOWANCE_DIR/deploy/k8s/allowance" >"$work/allowance.yaml"
	apply_file "$work/allowance.yaml"
	# TLS comes from Drizzle's Traefik resolver (docs/hosting.md); Allowance's Ingress carries no annotations of its own.
	k -n allowance annotate ingress gateway --overwrite \
		traefik.ingress.kubernetes.io/router.entrypoints=websecure \
		traefik.ingress.kubernetes.io/router.tls=true \
		traefik.ingress.kubernetes.io/router.tls.certresolver=le
	# The gateway reads its Secret and ConfigMap only at start.
	k -n allowance rollout restart deployment/gateway
	k -n allowance rollout status statefulset/postgres --timeout="$TIMEOUT"
	k -n allowance rollout status deployment/gateway --timeout="$TIMEOUT"
}

step_shop3() {
	k -n "$NS" rollout status deployment/postgres --timeout="$TIMEOUT"
	if ! exists "$NS" shop3-app; then
		pw=$(rand) api=$(rand) admin=$(rand) page=$(rand)
		need "$SECRETS_DIR/app.env"
		sim_key=$(sed -n 's/^DRIZZLE_NETWORK_SIM_MERCHANT_KEYS=SHOP30000000001=//p' "$SECRETS_DIR/app.env")
		[ -n "$sim_key" ] || die "no SHOP30000000001 key in DRIZZLE_NETWORK_SIM_MERCHANT_KEYS of $SECRETS_DIR/app.env"
		# The shop creates its own tables at start; the role owns the database, so it owns its public schema too.
		# The password goes in on stdin, not in a command line. The init script that makes Drizzle's databases runs only
		# once and does not know shop3.
		k -n "$NS" exec -i deploy/postgres -- psql -U drizzle -d postgres -v ON_ERROR_STOP=1 -q <<SQL
select 'create role shop3 login' where not exists (select 1 from pg_roles where rolname = 'shop3') \\gexec
alter role shop3 with password '$pw';
select 'create database shop3 owner shop3' where not exists (select 1 from pg_database where datname = 'shop3') \\gexec
SQL
		printf 'SHOP3_DATABASE_URL=postgres://shop3:%s@postgres:5432/shop3?sslmode=disable\nSHOP3_API_KEYS=%s\nSHOP3_ADMIN_KEY=%s\nSHOP3_PAGE_KEY=%s\nSHOP3_ACQUIRER_API_KEY=%s\n' \
			"$pw" "$api" "$admin" "$page" "$sim_key" >"$work/shop3.env"
		secret "$NS" shop3-app "$work/shop3.env"
	fi
	url="https://shop.$HOSTED_DOMAIN"
	net="https://network.drizzle.$HOSTED_DOMAIN"
	render "$SHOP3_DIR/deploy/k8s/shop3" >"$work/shop3-base.yaml"
	sed -e "s|^\\( *SHOP3_PUBLIC_URL:\\).*|\\1 $url|" \
		-e "s|^\\( *SHOP3_ACQUIRER_URL:\\).*|\\1 $net|" \
		-e "s|^\\( *SHOP3_ACQUIRER_BROWSER_URL:\\).*|\\1 $net|" "$work/shop3-base.yaml" >"$work/shop3.yaml"
	apply_file "$work/shop3.yaml"
	# The shop has no Ingress of its own (docs/hosting.md): a plain one, with the same TLS annotations as Allowance's.
	cat >"$work/shop3-ingress.yaml" <<YAML
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: shop3
  namespace: $NS
  annotations:
    traefik.ingress.kubernetes.io/router.entrypoints: websecure
    traefik.ingress.kubernetes.io/router.tls: "true"
    traefik.ingress.kubernetes.io/router.tls.certresolver: le
spec:
  ingressClassName: traefik
  rules:
    - host: shop.$HOSTED_DOMAIN
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: shop3
                port:
                  number: 8082
YAML
	apply_file "$work/shop3-ingress.yaml"
	# A changed ConfigMap or Secret does not restart the pod.
	k -n "$NS" rollout restart deployment/shop3
	k -n "$NS" rollout status deployment/shop3 --timeout="$TIMEOUT"
}

step_ready() {
	# A file, not a pipe: a failed pod list must stop the script, and sh has no pipefail.
	k get pods -A --no-headers >"$work/pods"
	if grep -E 'CrashLoopBackOff|ImagePullBackOff|ErrImagePull|CreateContainerConfigError|Error' "$work/pods"; then die "pods above are failing"; fi
}

check_inputs
n=0
total=$(set -- $STEPS && echo $#)
for s in $STEPS; do
	n=$((n + 1))
	printf 'step %d/%d %s\n' "$n" "$total" "$s"
	"step_$s"
done
printf 'apply: done\n'
