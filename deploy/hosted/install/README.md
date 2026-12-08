# VM install

One command takes a bare Ubuntu arm64 VM to the stack that `make hosted-check` runs on k3d: Drizzle, Allowance and Shop3 on one k3s node (ADR 0103). Only Denton runs it against a host. Everything before the VM is tested without one, with stubs; **the install itself is untested on the VM** (see the end).

## The commands

On your machine, in the Drizzle checkout:

```sh
make hosted-secrets          # once; prints the basic-auth password once, so store it. Set the DRIZZLE_CHAIN_* variables first
deploy/hosted/install/deploy.sh --dry-run --drizzle-ref <ref> --allowance-ref <ref> --shop3-ref <ref> ubuntu@<ip>
deploy/hosted/install/deploy.sh           --drizzle-ref <ref> --allowance-ref <ref> --shop3-ref <ref> ubuntu@<ip>
```

- The refs are a branch, a tag or a commit of each repo. All three are required, so nothing deploys from a moving default.
- The domain is `<ip>.sslip.io` when the host ends in an IPv4 address. For a domain you own, add `--domain example.com` (the hosts are `drizzle.`, `accounts.drizzle.`, `network.drizzle.`, `temporal.drizzle.`, `grafana.drizzle.`, `allowance.` and `shop.` under it).
- `SSH_OPTS` adds ssh options, for example `SSH_OPTS="-i ~/.ssh/vm_key"`. The user needs passwordless `sudo`.
- `--secrets-dir DIR` reads another secrets directory. `--allowance-env FILE` supplies the whole of Allowance's Secret (the format of its `deploy/k8s/allowance/.env.hosted`), which is how the faucet and relayer keys are added; without it the VM generates the Secret once and keeps it.
- The VM must be able to clone the three repos. `install-k3s.sh` takes `https://github.com/Dentsun/<repo>.git` by default (`DRIZZLE_REPO_URL`, `ALLOWANCE_REPO_URL`, `SHOP3_REPO_URL` change that). No token is in any script: for a private repo, give a URL the VM can already read, such as an SSH deploy key set up by hand.
- A re-run is safe. It rebuilds the images, applies the manifests again and restarts the two apps. It keeps every existing Secret, so it never changes a password, a master key or a database.

## What each step does

`deploy.sh` (on your machine; `--dry-run` lists these and runs none):

1. `secrets`: checks that `pg.env`, `app.env`, `edge.env` and `chain.env` exist. It never reads or prints them.
2. `certs`: `make certs`, the mTLS CA and the signer and treasury certificates (the signer needs Go, so it is made here, not on the VM).
3. `prepare`: creates `/opt/drizzle-demo` on the VM, mode 0700.
4. `copy-secrets`: each secret file and certificate goes over ssh on stdin into `/opt/drizzle-demo/secrets`, written with `umask 077` and then `chmod 0600`. No value is in a command line.
5. `copy-installer`: `install-k3s.sh` and `k3s-sha256sum-arm64.txt`.
6. `install`: `sudo sh install-k3s.sh` on the VM, with the domain and the refs.

`install-k3s.sh` (on the VM as root; `DRY_RUN=1` lists these and runs none):

1. `preflight`: root, Ubuntu, arm64, at least 7500 MB of memory and 30000 MB of free disk (`MIN_MEM_MB`, `MIN_DISK_MB`).
2. `k3s-download`: the `k3s-arm64` binary of the pinned release, and nothing else from the network at this point.
3. `k3s-verify`: its sha256 against `k3s-sha256sum-arm64.txt`. A mismatch stops the script here, before anything is installed.
4. `k3s-install`: the binary to `/usr/local/bin`, a systemd unit written by the script, k3s started, and a wait until the node is Ready.
5. `docker`: `apt install docker.io docker-compose-v2 docker-buildx make git curl openssl ca-certificates`. Docker is the distro package, not Docker's own repository, and the build needs only its CLI, Compose and buildx.
6. `repos`: each repo under `/opt/drizzle-demo/repos` at its ref (`git fetch --depth 1 origin <ref>`, then a detached checkout).
7. `images`: built on the VM, natively on arm64: `make hosted-images` (Drizzle's images, the ones `make k3d-up` builds, less the Anvil-only `token-deploy`), `make images` (Allowance) and `make image` (Shop3).
8. `import`: `docker save` to one file, then `k3s ctr -n k8s.io images import`. There is no registry and no registry token.
9. `apply`: `apply.sh`, below.

`apply.sh` is the step `make hosted-check` runs on k3d too, so what k3d proves about the manifests and this script is what the VM runs. The install runs as the systemd unit `drizzle-install`, so a dropped SSH connection does not stop it: `journalctl -u drizzle-install` shows its output, and a re-run starts it again. `DRIZZLE_REF` must contain the `hosted-images` and `hosted-image-names` targets; the images step stops with a message if it does not. A kubectl error while `apply.sh` checks for an existing Secret stops it; it never reads that as "missing". `DRY_RUN=1 sh apply.sh` lists its steps. On the VM it gets `HOSTED_DOMAIN` and both apps; on k3d it gets neither.

1. `crds`: waits for Traefik's CRDs, which k3s installs a little after it starts.
2. `secrets`: Secrets `drizzle-pg`, `drizzle-app`, `drizzle-edge-auth`, `drizzle-chain` and `mtls-certs`, each created from its file with `create --dry-run=client | apply`.
3. `drizzle`: `kubectl kustomize deploy/hosted`, the placeholder suffix replaced, a server dry run, the old Jobs deleted, the apply, then every Job complete and every other pod Ready. The apps come after this wait, so their restarts never overlap it.
4. `allowance`: Secret `allowance-secrets` (the file if given, else generated once), the base from the Allowance checkout, the TLS annotations on its Ingress, a restart of the gateway, then `rollout status` of its Postgres and gateway.
5. `shop3`: database and role `shop3` on the platform Postgres (the password goes in on stdin), Secret `shop3-app` (generated once, with the merchant key copied from `drizzle-app`), the base from the Shop3 checkout with its three URLs set, an Ingress for `shop.<domain>`, a restart, then `rollout status`.
6. `ready`: no pod in the cluster crash-looping or failing to pull its image.

The host names in every manifest end in the placeholder suffix `.localhost`. `apply.sh` replaces that suffix, and only that: a bare `localhost` (Kafka's quorum vote, the probes) stays. It refuses to apply a manifest that still has a `.localhost` host or a `REPLACE_ME`.

## The pin

`K3S_VERSION` at the top of `install-k3s.sh` is `v1.35.5+k3s1`, the version last checked against k3d (`make hosted-check` runs the k3s that k3d defaults to, so k3d proves the manifests and `apply.sh`, not the k3s version). `k3s-sha256sum-arm64.txt` is the `k3s-arm64` line of that release's `sha256sum-arm64.txt`, copied, not typed. To check it, download that file from the release page and compare the line. To change the pin, change both together. The script never runs `get.k3s.io`, whose installer is not pinned, so it writes the systemd unit itself, modelled on the one that installer writes.

## Tests

`test/k8s/hosted_install_test.go` runs all three scripts with stub tools on `PATH`: the dry runs list every step, a binary with the wrong checksum stops the install before anything changes, nothing prints or passes a secret in a command line, and the apply order, the Secrets, the host replacement and the shop's database are checked from the stubs' logs. `make lint` runs `sh -n` on every tracked script.

## Untested on the VM

- The whole install. Nothing here has run on an Ubuntu arm64 host.
- The package names `docker-compose-v2` and `docker-buildx` on the Ubuntu release the VM runs. Without them the `docker` step stops with a message.
- The systemd unit, and `k3s ctr -n k8s.io images import` seeing the images the pods ask for (their pull policy is `IfNotPresent`).
- Building Drizzle's images on the VM: the time, and the memory next to a running node.
- Oracle's Ubuntu images ship iptables rules that reject traffic the security list allows. If 80 and 443 do not answer, check `iptables -L INPUT` first.
- `git fetch --depth 1 origin <commit>` against GitHub for a commit that is not a branch or tag tip.
- Let's Encrypt issuance, and the other items in `docs/hosting.md`.
- Allowance's nightly reset expects its gateway to be scaled to zero first (its ADR 0060 leaves who does that open), so until that is settled its CronJob exits without resetting.
