# The hosted overlay (deploy/hosted, ADRs 0103 and 0104), in this order:
#   make hosted-secrets  the Secret values, written once into deploy/hosted/.secrets/ (Git ignores it); prints the
#                        basic-auth password once, in the run that generates it
#   make hosted-render   the VM overlay, rendered offline
#   make hosted-check    the edge on a k3d cluster: apply.sh (Secrets, a server dry run, the real apply), then every pod ready
#   make hosted-down     removes that cluster
#   make hosted-images   the images the VM install builds (deploy/hosted/install)
# The Compose fallback behind Caddy (deploy/hosted/compose, ADR 0105), which needs the same Secrets:
#   make hosted-compose-check  brings it up locally, runs the reset once, runs the edge tests through Caddy, takes it down
#   make hosted-compose-down   removes a stack that install.sh started, with its volumes
# Read before k8s.mk (the Makefile includes make/*.mk in order), so k8s.mk's variables appear here only inside recipes
# and recursive (=) variables. No recipe prints a value: lines that touch one start with @.
HOSTED_SECRETS_DIR ?= deploy/hosted/.secrets
HOSTED_CLUSTER := drizzle-hosted
HOSTED_HTTP_PORT ?= 18080
HOSTED_HTTPS_PORT ?= 18443
HOSTED_KUBECTL = kubectl --context k3d-$(HOSTED_CLUSTER)
HOSTED_CHAIN_KEYS := DRIZZLE_CHAIN_RPC_URL DRIZZLE_CHAIN_ID DRIZZLE_USDC_ADDRESS DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS

.PHONY: hosted-secrets hosted-render hosted-check hosted-down hosted-compose-check hosted-compose-down

# pg.env and chain.env stand alone. app.env and edge.env hold the same basic-auth password (the dashboard's ops pages
# and Traefik's hash of it), so they are written together and never one without the other. The ops gRPC password is a
# separate value and is never printed. A re-run keeps every file and prints nothing.
hosted-secrets:
	@umask 077; d='$(HOSTED_SECRETS_DIR)'; mkdir -p "$$d"; \
	if [ ! -f "$$d/pg.env" ]; then $(call k8s-env-values,$(K8S_PG_KEYS)) > "$$d/pg.env.tmp"; mv "$$d/pg.env.tmp" "$$d/pg.env"; fi; \
	chain_set=1; for k in $(HOSTED_CHAIN_KEYS); do [ -n "$${!k:-}" ] || chain_set=; done; \
	if [ ! -f "$$d/chain.env" ] && [ -n "$$chain_set" ]; then \
	  $(call k8s-env-values,$(HOSTED_CHAIN_KEYS)) > "$$d/chain.env.tmp"; mv "$$d/chain.env.tmp" "$$d/chain.env"; \
	fi; \
	if [ -f "$$d/app.env" ] && [ -f "$$d/edge.env" ]; then exit 0; fi; \
	if [ -f "$$d/app.env" ] || [ -f "$$d/edge.env" ]; then \
	  echo "hosted-secrets: $$d/app.env and $$d/edge.env must exist together; only one does. Delete it and run again." >&2; exit 1; \
	fi; \
	pw=$$(openssl rand -hex 16); ops=$$(openssl rand -hex 32); merchant=$$(openssl rand -hex 24); \
	[ -n "$$pw" ] && [ -n "$$ops" ] && [ -n "$$merchant" ]; \
	hash=$$(printf '%s' "$$pw" | openssl passwd -apr1 -stdin); [ -n "$$hash" ]; \
	{ $(call k8s-env-values,$(K8S_APP_KEYS)); \
	  printf 'DRIZZLE_OPS_USER=ops\nDRIZZLE_OPS_PASSWORD=%s\nDRIZZLE_DASHBOARD_OPS_AUTH=ops:%s\n' "$$ops" "$$pw"; \
	  printf 'DRIZZLE_NETWORK_SIM_MERCHANT_KEYS=SHOP30000000001=%s\n' "$$merchant"; } > "$$d/app.env.tmp"; \
	printf 'users=ops:%s\n' "$$hash" > "$$d/edge.env.tmp"; \
	mv "$$d/app.env.tmp" "$$d/app.env"; mv "$$d/edge.env.tmp" "$$d/edge.env"; \
	echo "hosted-secrets: wrote $$d. Basic auth for the control paths, Temporal UI and the dashboard's /ops is user ops, password:"; \
	echo "  $$pw"; \
	echo "It is shown only this once; it stays in $$d/app.env (mode 0600)."; \
	[ -f "$$d/chain.env" ] || echo "hosted-secrets: Secret drizzle-chain still needs $(HOSTED_CHAIN_KEYS) set in the environment, then make hosted-secrets again, before the VM install."

hosted-render:
	kubectl kustomize deploy/hosted

# One k3d cluster at a time: stop the local `drizzle` cluster (make k3d-down) and any Compose stack first. The Secrets,
# the apply and the wait for every pod are deploy/hosted/install/apply.sh, the script the VM install runs too. It waits
# for Traefik's CRDs, which appear a little after the cluster, from a k3s Helm job. Applying the HelmChartConfig
# redeploys Traefik, so its rollout is checked last.
hosted-check:
	@for f in pg app edge; do [ -f "$(HOSTED_SECRETS_DIR)/$$f.env" ] || { echo "hosted-check: no $(HOSTED_SECRETS_DIR)/$$f.env; run make hosted-secrets first" >&2; exit 1; }; done
	$(MAKE) k3d-up K8S_CLUSTER=$(HOSTED_CLUSTER) K3D_CREATE_ARGS='-p 127.0.0.1:$(HOSTED_HTTP_PORT):80@loadbalancer -p 127.0.0.1:$(HOSTED_HTTPS_PORT):443@loadbalancer'
	$(MAKE) certs
	KUBECTL='$(HOSTED_KUBECTL)' OVERLAY=deploy/hosted/k3d SECRETS_DIR=$(HOSTED_SECRETS_DIR) CERTS_DIR=$(CERTS_DIR) sh deploy/hosted/install/apply.sh
	$(HOSTED_KUBECTL) -n kube-system rollout status deploy/traefik --timeout=300s

# What the VM install builds and imports (deploy/hosted/install/install-k3s.sh): the images k3d-up builds, less
# token-deploy, which is Anvil's and has no place in the hosted overlay. Compose only needs the two keys set to read
# its files, so they are placeholders, as in `make down`; the images hold no key.
HOSTED_IMAGES = $(filter-out %-token-deploy:latest,$(K8S_IMAGES))
.PHONY: hosted-images hosted-image-names
hosted-images:
	DRIZZLE_PAN_HMAC_KEY=unused DRIZZLE_ACCOUNTS_JWT_KEY=unused docker compose -p drizzle-and-pour $(K8S_BUILD_FILES) build $(patsubst drizzle-and-pour-%:latest,%,$(HOSTED_IMAGES))

hosted-image-names:
	@echo $(HOSTED_IMAGES)

hosted-down:
	$(MAKE) k3d-down K8S_CLUSTER=$(HOSTED_CLUSTER)

# One stack at a time: stop any other Compose stack and k3d cluster first. Heavy: run it under the Docker lock.
hosted-compose-check:
	sh deploy/hosted/compose/check.sh

hosted-compose-down:
	sh deploy/hosted/compose/install.sh --down --no-cron
