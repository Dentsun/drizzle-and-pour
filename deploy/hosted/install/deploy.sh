#!/bin/sh
# Usage: deploy.sh [--dry-run] [--domain NAME] --drizzle-ref REF --allowance-ref REF --shop3-ref REF
#                  [--secrets-dir DIR] [--allowance-env FILE] SSH_HOST
# One command from the operator's machine (ADR 0103): checks the secrets `make hosted-secrets` wrote, makes the mTLS
# certificates, copies both to the VM with mode 0600, copies install-k3s.sh over, and runs it as root over SSH. SSH_HOST
# is `user@address`, a name in ~/.ssh/config, or either; SSH_OPTS adds ssh options (a key: SSH_OPTS="-i path"). The
# domain defaults to <ip>.sslip.io when SSH_HOST ends in an IPv4 address. --dry-run prints every step and runs nothing.
# Only Denton runs this against a host; agents use --dry-run. No secret is printed or put in a command line: each file
# goes over ssh on stdin.
set -eu

DEMO_HOME=/opt/drizzle-demo
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)

die() { printf 'deploy: %s\n' "$*" >&2; exit 1; }
usage() { sed -n '2,5p' "$0" >&2; exit 2; }

dry=0 domain= secrets_dir=$root/deploy/hosted/.secrets allowance_env= host= drizzle_ref= allowance_ref= shop3_ref=
while [ $# -gt 0 ]; do
	case $1 in
	--dry-run) dry=1 ;;
	--domain) domain=${2:?--domain needs a value}; shift ;;
	--drizzle-ref) drizzle_ref=${2:?--drizzle-ref needs a value}; shift ;;
	--allowance-ref) allowance_ref=${2:?--allowance-ref needs a value}; shift ;;
	--shop3-ref) shop3_ref=${2:?--shop3-ref needs a value}; shift ;;
	--secrets-dir) secrets_dir=${2:?--secrets-dir needs a value}; shift ;;
	--allowance-env) allowance_env=${2:?--allowance-env needs a value}; shift ;;
	-*) usage ;;
	*) [ -z "$host" ] || usage; host=$1 ;;
	esac
	shift
done
[ -n "$host" ] && [ -n "$drizzle_ref" ] && [ -n "$allowance_ref" ] && [ -n "$shop3_ref" ] || usage

if [ -z "$domain" ]; then
	ip=$(printf '%s' "${host#*@}" | sed -n 's/^\([0-9]\{1,3\}\(\.[0-9]\{1,3\}\)\{3\}\)$/\1/p')
	[ -n "$ip" ] || die "give --domain: $host is not an IPv4 address to make <ip>.sslip.io from"
	domain=$ip.sslip.io
fi
case $domain in *[!a-z0-9.-]* | .* | *. | "") die "--domain must be a lower-case host name" ;; esac
# The refs go into a remote command line, so they are limited to what a branch, tag or commit holds.
for ref in "$drizzle_ref" "$allowance_ref" "$shop3_ref"; do
	case $ref in *[!A-Za-z0-9._/-]* | -*) die "a ref may hold only letters, digits and . _ / -, and not start with -" ;; esac
done

ssh_cmd() { ssh ${SSH_OPTS:-} "$host" "$@"; }
# put SRC DEST MODE writes a local file to the VM through ssh stdin, as root, with the given mode from the start.
put() { ssh_cmd "sudo sh -c 'umask 077; cat > $2 && chmod $3 $2'" <"$1"; }

STEPS="secrets certs prepare copy-secrets copy-installer install"
describe() {
	case $1 in
	secrets) echo "check pg.env, app.env, edge.env and chain.env in $secrets_dir (names only, never their content)" ;;
	certs) echo "make certs: the mTLS CA and the signer and treasury certificates, on this machine" ;;
	prepare) echo "ssh $host: create $DEMO_HOME with mode 0700 for the secrets" ;;
	copy-secrets) echo "copy the secret files, the certificates and any allowance.env to $DEMO_HOME/secrets, each with mode 0600" ;;
	copy-installer) echo "copy install-k3s.sh and k3s-sha256sum-arm64.txt to $DEMO_HOME/bootstrap" ;;
	install) echo "ssh $host: sudo install-k3s.sh for $domain at drizzle-and-pour $drizzle_ref, allowance $allowance_ref, shop3 $shop3_ref" ;;
	esac
}

if [ "$dry" = 1 ]; then
	printf 'deploy dry run: nothing is copied, no command runs\n  host: %s\n  domain: %s\n' "$host" "$domain"
	n=0
	total=$(set -- $STEPS && echo $#)
	for s in $STEPS; do
		n=$((n + 1))
		printf 'step %d/%d %s: %s\n' "$n" "$total" "$s" "$(describe "$s")"
	done
	exit 0
fi

certs=${CERTS_DIR:-$root/deploy/certs/dev}
secret_files="pg.env app.env edge.env chain.env"
cert_files="ca.pem signer.pem signer-key.pem treasury.pem treasury-key.pem"

printf 'step 1/6 secrets\n'
for f in $secret_files; do [ -f "$secrets_dir/$f" ] || die "no $secrets_dir/$f: run make hosted-secrets (chain.env needs the DRIZZLE_CHAIN_* variables set)"; done
[ -z "$allowance_env" ] || [ -f "$allowance_env" ] || die "no $allowance_env"

printf 'step 2/6 certs\n'
if [ -n "${CERTS_DIR:-}" ]; then make -C "$root" certs CERTS_DIR="$CERTS_DIR"; else make -C "$root" certs; fi
for f in $cert_files; do [ -f "$certs/$f" ] || die "no $certs/$f after make certs"; done

printf 'step 3/6 prepare\n'
ssh_cmd "sudo install -d -m 0700 $DEMO_HOME $DEMO_HOME/secrets $DEMO_HOME/secrets/certs $DEMO_HOME/bootstrap" </dev/null

printf 'step 4/6 copy-secrets\n'
for f in $secret_files; do put "$secrets_dir/$f" "$DEMO_HOME/secrets/$f" 0600; done
for f in $cert_files; do put "$certs/$f" "$DEMO_HOME/secrets/certs/$f" 0600; done
[ -z "$allowance_env" ] || put "$allowance_env" "$DEMO_HOME/secrets/allowance.env" 0600

printf 'step 5/6 copy-installer\n'
put "$here/install-k3s.sh" "$DEMO_HOME/bootstrap/install-k3s.sh" 0700
put "$here/k3s-sha256sum-arm64.txt" "$DEMO_HOME/bootstrap/k3s-sha256sum-arm64.txt" 0644

printf 'step 6/6 install\n'
# A systemd unit, so a dropped connection leaves the install running; --pipe --wait still stream its output here.
ssh_cmd "sudo systemd-run --quiet --collect --wait --pipe --unit drizzle-install env DEMO_HOME=$DEMO_HOME DOMAIN=$domain DRIZZLE_REF=$drizzle_ref ALLOWANCE_REF=$allowance_ref SHOP3_REF=$shop3_ref sh $DEMO_HOME/bootstrap/install-k3s.sh" </dev/null
printf 'deploy: done. Public hosts: https://drizzle.%s, https://allowance.%s, https://shop.%s\n' "$domain" "$domain" "$domain"
