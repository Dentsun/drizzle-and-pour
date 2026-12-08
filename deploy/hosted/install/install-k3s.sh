#!/bin/sh
# Usage (on the VM, as root, started by deploy.sh): install-k3s.sh
# Takes a bare Ubuntu arm64 VM to the hosted stack (ADR 0103): k3s, Docker, the three checkouts, their images imported
# into containerd, then apply.sh. Settings come from the environment (DOMAIN and the three refs are required); DRY_RUN=1
# prints every step and changes nothing. Nothing here prints a secret: the secrets are files under $DEMO_HOME/secrets
# that only apply.sh reads. Run by Denton only; agents test it with DRY_RUN=1 and stubs.
set -eu

# Pinned versions. K3S_VERSION is the version last checked against k3d (make hosted-check); the binary's sha256 is the k3s-arm64 line of that
# release's sha256sum-arm64.txt, kept beside this script. Docker is the Ubuntu package (docker.io), not Docker's own
# repository: its version moves with the distro, and the build only needs the CLI, compose and buildx.
K3S_VERSION=${K3S_VERSION:-v1.35.5+k3s1}
K3S_RELEASES=${K3S_RELEASES:-https://github.com/k3s-io/k3s/releases/download}
K3S_ASSET=k3s-arm64
APT_PACKAGES="docker.io docker-compose-v2 docker-buildx make git curl openssl ca-certificates"
MIN_MEM_MB=${MIN_MEM_MB:-7500}
MIN_DISK_MB=${MIN_DISK_MB:-30000}
DRIZZLE_REPO_URL=${DRIZZLE_REPO_URL:-https://github.com/Dentsun/drizzle-and-pour.git}
ALLOWANCE_REPO_URL=${ALLOWANCE_REPO_URL:-https://github.com/Dentsun/allowance.git}
SHOP3_REPO_URL=${SHOP3_REPO_URL:-https://github.com/Dentsun/shop3.git}

DEMO_HOME=${DEMO_HOME:-/opt/drizzle-demo}
BIN_DIR=${BIN_DIR:-/usr/local/bin}
SYSTEMD_DIR=${SYSTEMD_DIR:-/etc/systemd/system}
OS_RELEASE=${OS_RELEASE:-/etc/os-release}
MEMINFO=${MEMINFO:-/proc/meminfo}
DISK_PATH=${DISK_PATH:-/var/lib}
here=$(cd "$(dirname "$0")" && pwd)
K3S_SHA256_FILE=${K3S_SHA256_FILE:-$here/k3s-sha256sum-arm64.txt}
DRIZZLE_DIR=$DEMO_HOME/repos/drizzle-and-pour
ALLOWANCE_DIR=$DEMO_HOME/repos/allowance
SHOP3_DIR=$DEMO_HOME/repos/shop3

die() { printf 'install-k3s: %s\n' "$*" >&2; exit 1; }

STEPS="preflight k3s-download k3s-verify k3s-install docker repos images import apply"
describe() {
	case $1 in
	preflight) echo "root, Ubuntu, arm64, at least $MIN_MEM_MB MB of memory and $MIN_DISK_MB MB of disk" ;;
	k3s-download) echo "download $K3S_ASSET $K3S_VERSION and nothing else from $K3S_RELEASES" ;;
	k3s-verify) echo "sha256 of the download against $K3S_SHA256_FILE; a mismatch stops here, before anything is installed" ;;
	k3s-install) echo "install the binary to $BIN_DIR, write $SYSTEMD_DIR/k3s.service, start k3s and wait for the node" ;;
	docker) echo "apt install $APT_PACKAGES (Docker is the distro package)" ;;
	repos) echo "check out drizzle-and-pour, allowance and shop3 under $DEMO_HOME/repos at their refs" ;;
	images) echo "build the images on the VM: make hosted-images (Drizzle), make images (Allowance), make image (Shop3)" ;;
	import) echo "docker save, then k3s ctr images import into containerd (no registry)" ;;
	apply) echo "apply.sh: Secrets from $DEMO_HOME/secrets, the Drizzle overlay, the app overlays, then wait for every pod" ;;
	esac
}

if [ "${DRY_RUN:-}" = 1 ]; then
	printf 'install-k3s dry run: nothing is changed, no command runs\n'
	printf '  k3s: %s from %s\n  domain: %s\n  refs: drizzle-and-pour %s, allowance %s, shop3 %s\n  secrets: %s/secrets (read by apply.sh only)\n' \
		"$K3S_VERSION" "$K3S_RELEASES" "${DOMAIN:-<unset>}" "${DRIZZLE_REF:-<unset>}" "${ALLOWANCE_REF:-<unset>}" "${SHOP3_REF:-<unset>}" "$DEMO_HOME"
	n=0
	total=$(set -- $STEPS && echo $#)
	for s in $STEPS; do
		n=$((n + 1))
		printf 'step %d/%d %s: %s\n' "$n" "$total" "$s" "$(describe "$s")"
	done
	exit 0
fi

: "${DOMAIN:?DOMAIN is not set}" "${DRIZZLE_REF:?DRIZZLE_REF is not set}" "${ALLOWANCE_REF:?ALLOWANCE_REF is not set}" "${SHOP3_REF:?SHOP3_REF is not set}"
case $DOMAIN in *[!a-z0-9.-]* | .* | *. | "") die "DOMAIN must be a lower-case host name" ;; esac

step_preflight() {
	[ "$(id -u)" = 0 ] || die "run as root (deploy.sh uses sudo)"
	[ -r "$OS_RELEASE" ] || die "no $OS_RELEASE: this is not Ubuntu"
	# shellcheck disable=SC1090
	id_value=$(. "$OS_RELEASE" && echo "${ID:-}")
	[ "$id_value" = ubuntu ] || die "the OS is '$id_value', want ubuntu"
	arch=$(uname -m)
	case $arch in aarch64 | arm64) ;; *) die "the CPU is $arch, want arm64: the pinned binary is $K3S_ASSET" ;; esac
	mem_mb=$(awk '/^MemTotal:/ { print int($2 / 1024) }' "$MEMINFO")
	[ "${mem_mb:-0}" -ge "$MIN_MEM_MB" ] || die "${mem_mb:-0} MB of memory, want at least $MIN_MEM_MB"
	disk_mb=$(df -Pk "$DISK_PATH" | awk 'NR == 2 { print int($4 / 1024) }')
	[ "${disk_mb:-0}" -ge "$MIN_DISK_MB" ] || die "${disk_mb:-0} MB free under $DISK_PATH, want at least $MIN_DISK_MB"
	for tool in curl sha256sum awk; do command -v "$tool" >/dev/null || die "$tool is not installed"; done
	[ -r "$K3S_SHA256_FILE" ] || die "no $K3S_SHA256_FILE: it ships beside this script"
}

step_k3s_download() {
	# Under $DEMO_HOME, not /tmp: the saved images (step import) are several GB.
	mkdir -p "$DEMO_HOME"
	work=$(mktemp -d "$DEMO_HOME/work.XXXXXX")
	trap 'rm -rf "$work"' EXIT
	tag=$(printf '%s' "$K3S_VERSION" | sed 's/+/%2B/')
	curl -fsSL -o "$work/$K3S_ASSET" "$K3S_RELEASES/$tag/$K3S_ASSET"
}

# The pinned hash is the one committed beside this script; a hash file fetched next to the binary would only show that
# the download is intact, not that it is the release we pinned.
step_k3s_verify() {
	want=$(awk -v f="$K3S_ASSET" '$2 == f { print $1 }' "$K3S_SHA256_FILE")
	[ -n "$want" ] || die "$K3S_SHA256_FILE has no line for $K3S_ASSET"
	got=$(sha256sum "$work/$K3S_ASSET" | awk '{ print $1 }')
	[ "$got" = "$want" ] || die "the downloaded $K3S_ASSET has sha256 $got, want $want: refusing to install it"
}

step_k3s_install() {
	install -d "$BIN_DIR" "$SYSTEMD_DIR"
	install -m 0755 "$work/$K3S_ASSET" "$BIN_DIR/k3s"
	ln -sf k3s "$BIN_DIR/kubectl"
	# Modelled on the unit k3s's own installer writes (get.k3s.io), which is not run: it is not pinned.
	cat >"$SYSTEMD_DIR/k3s.service" <<EOF
[Unit]
Description=Lightweight Kubernetes (k3s $K3S_VERSION)
Documentation=https://k3s.io
Wants=network-online.target
After=network-online.target

[Service]
Type=notify
KillMode=process
Delegate=yes
LimitNOFILE=1048576
LimitNPROC=infinity
LimitCORE=infinity
TasksMax=infinity
TimeoutStartSec=0
Restart=always
RestartSec=5s
ExecStartPre=-/sbin/modprobe br_netfilter
ExecStartPre=-/sbin/modprobe overlay
ExecStart=$BIN_DIR/k3s server

[Install]
WantedBy=multi-user.target
EOF
	systemctl daemon-reload
	# enable --now leaves a running k3s on its old binary; KillMode=process keeps the pods up through the restart.
	systemctl enable k3s
	systemctl restart k3s
	tries=0
	until "$BIN_DIR/k3s" kubectl wait --for=condition=Ready node --all --timeout=10s >/dev/null 2>&1; do
		tries=$((tries + 1))
		[ "$tries" -lt 60 ] || die "the k3s node is not Ready after ten minutes: journalctl -u k3s"
		sleep 5
	done
}

step_docker() {
	# A fresh cloud VM runs unattended-upgrades for the first minutes and holds the dpkg lock; wait for it.
	DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 update -qq </dev/null
	# shellcheck disable=SC2086
	DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 install -y -qq $APT_PACKAGES </dev/null
	systemctl enable --now docker
	docker compose version >/dev/null || die "docker compose is missing: the package docker-compose-v2 did not give it"
	docker buildx version >/dev/null || die "docker buildx is missing: the package docker-buildx did not give it"
}

# checkout DIR URL REF fetches one ref (a branch, a tag or a commit) and detaches onto it.
checkout() {
	dir=$1 url=$2 ref=$3
	if [ ! -d "$dir/.git" ]; then
		mkdir -p "$dir"
		git init -q "$dir"
		git -C "$dir" remote add origin "$url"
	fi
	git -C "$dir" remote set-url origin "$url"
	git -C "$dir" fetch -q --depth 1 origin "$ref"
	git -C "$dir" checkout -q --detach --force FETCH_HEAD
}

step_repos() {
	checkout "$DRIZZLE_DIR" "$DRIZZLE_REPO_URL" "$DRIZZLE_REF"
	checkout "$ALLOWANCE_DIR" "$ALLOWANCE_REPO_URL" "$ALLOWANCE_REF"
	checkout "$SHOP3_DIR" "$SHOP3_REPO_URL" "$SHOP3_REF"
}

# The VM is arm64 and builds natively. IMAGE_PLATFORM is given so Allowance's Makefile never needs Go on the VM.
step_images() {
	# This script comes from the operator's tree and the Makefile from DRIZZLE_REF; a ref older than this change lacks the targets.
	make -n -C "$DRIZZLE_DIR" hosted-image-names >/dev/null 2>&1 ||
		die "drizzle-and-pour $DRIZZLE_REF has no hosted-image-names target: use a ref that contains the hosted install (ADR 0103)"
	make -C "$DRIZZLE_DIR" hosted-images
	make -C "$ALLOWANCE_DIR" images IMAGE_TAG=latest IMAGE_PLATFORM=linux/arm64
	make -C "$SHOP3_DIR" image
}

step_import() {
	# Names come from Drizzle's Makefile, so the import cannot drift from what the manifests run.
	images="$(make -s -C "$DRIZZLE_DIR" hosted-image-names) allowance-gateway:latest shop3:latest"
	# A file, not a pipe: a failed docker save must stop the script, and sh has no pipefail.
	# shellcheck disable=SC2086
	docker save -o "$work/images.tar" $images
	"$BIN_DIR/k3s" ctr -n k8s.io images import "$work/images.tar"
}

step_apply() {
	KUBECTL="$BIN_DIR/k3s kubectl" HOSTED_DOMAIN=$DOMAIN SECRETS_DIR=$DEMO_HOME/secrets CERTS_DIR=$DEMO_HOME/secrets/certs \
		APPS="allowance shop3" ALLOWANCE_DIR=$ALLOWANCE_DIR SHOP3_DIR=$SHOP3_DIR \
		sh "$DRIZZLE_DIR/deploy/hosted/install/apply.sh"
}

n=0
total=$(set -- $STEPS && echo $#)
for s in $STEPS; do
	n=$((n + 1))
	printf 'step %d/%d %s\n' "$n" "$total" "$s"
	"step_$(printf '%s' "$s" | tr - _)"
done
printf 'install-k3s: done\n'
