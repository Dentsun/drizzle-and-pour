# The Kubernetes manifests (deploy/k8s, ADR 0094) checked on a local k3d cluster (ADR 0085), in this order:
#   make k3d-up       the cluster `drizzle`, then the Compose-built images imported into it
#   make k8s-secrets  the Secrets, from the environment, two generated env files and the dev certificates
#   make k8s-apply    the local overlay
#   make k8s-check    every Job complete and every other pod Ready
#   make k3d-down     removes the cluster and its volumes
# Every kubectl call names the k3d context: the guard hook allows kubectl only that way (or kubectl kustomize). k3d must
# be on PATH, or set K3D to its path.
K3D ?= k3d
# Extra `k3d cluster create` flags, such as the host ports hosted-check maps to the cluster's load balancer.
K3D_CREATE_ARGS ?=
K8S_CLUSTER := drizzle
K8S_NS := drizzle
KUBECTL := kubectl --context k3d-$(K8S_CLUSTER)

# The manifests name these images as drizzle-and-pour-<service>:latest, so the build pins Compose's project name.
K8S_BUILD_FILES := $(addprefix -f deploy/compose/compose.,$(addsuffix .yml,postgres kafka temporal obs chain services))
K8S_IMAGES := $(addprefix drizzle-and-pour-,$(addsuffix :latest,migrate ledger policy accounts-api card-auth network-sim bank-sim pour signer treasury recon dashboard token-deploy))

# The Secret values, written once to two files Git ignores: each from the environment when it is set there, else random.
# Later runs reuse the files, since the values must match the cluster's Postgres volume and token; to change one, delete
# the files and run make k3d-down first.
K8S_PG_ENV := deploy/k8s/.env.pg
K8S_APP_ENV := deploy/k8s/.env.app
K8S_PG_KEYS := DRIZZLE_PG_PASSWORD $(foreach s,LEDGER ACCOUNTS POLICY CARD_AUTH NETWORK_SIM POUR SIGNER TREASURY RECON BANK_SIM RECON_METRICS,DRIZZLE_$(s)_PG_PASSWORD)
K8S_APP_KEYS := DRIZZLE_PAN_HMAC_KEY DRIZZLE_ACCOUNTS_JWT_KEY DRIZZLE_BANK_SIM_WEBHOOK_SECRET DRIZZLE_HSM_PIN DRIZZLE_HSM_SO_PIN DRIZZLE_GRAFANA_ADMIN_PASSWORD
$(K8S_PG_ENV): K8S_KEYS := $(K8S_PG_KEYS)
$(K8S_APP_ENV): K8S_KEYS := $(K8S_APP_KEYS)
# Never generated: the dashboard's ops pages stay open unless it is set (ADR 0095).
$(K8S_APP_ENV): K8S_OPTIONAL_KEYS := DRIZZLE_DASHBOARD_OPS_AUTH

# $(call k8s-env-values,KEYS,OPTIONAL_KEYS) is a shell command printing KEY=value for each of KEYS (from the environment,
# else random), then for each of OPTIONAL_KEYS the environment sets. hosted.mk calls it too.
k8s-env-values = { \
	for k in $(1); do v=$${!k:-}; [ -n "$$v" ] || v=$$(openssl rand -hex 32); [ -n "$$v" ]; printf '%s=%s\n' "$$k" "$$v"; done; \
	for k in $(2); do [ -z "$${!k:-}" ] || printf '%s=%s\n' "$$k" "$${!k}"; done; }

$(K8S_PG_ENV) $(K8S_APP_ENV):
	@umask 077; $(call k8s-env-values,$(K8S_KEYS),$(K8S_OPTIONAL_KEYS)) > $@.tmp; mv $@.tmp $@

.PHONY: k3d-up k3d-down k8s-secrets k8s-apply k8s-check
# services.mk writes the key file Compose needs to read the services file; it is named here because that file is read
# after this one.
k3d-up: deploy/compose/.env.services
	docker compose -p drizzle-and-pour --env-file $(SERVICE_KEYS) $(K8S_BUILD_FILES) build
	$(K3D) cluster get $(K8S_CLUSTER) >/dev/null 2>&1 || $(K3D) cluster create $(K8S_CLUSTER) --wait $(K3D_CREATE_ARGS)
	$(K3D) image import -c $(K8S_CLUSTER) $(K8S_IMAGES)

k3d-down:
	$(K3D) cluster delete $(K8S_CLUSTER)

# Each Secret is rendered client-side and piped to apply, so a re-run updates it and no value reaches the terminal.
k8s-secrets: $(K8S_PG_ENV) $(K8S_APP_ENV) certs
	$(KUBECTL) create namespace $(K8S_NS) --dry-run=client -o yaml | $(KUBECTL) apply -f -
	$(KUBECTL) -n $(K8S_NS) create secret generic drizzle-pg --from-env-file=$(K8S_PG_ENV) --dry-run=client -o yaml | $(KUBECTL) apply -f -
	$(KUBECTL) -n $(K8S_NS) create secret generic drizzle-app --from-env-file=$(K8S_APP_ENV) --dry-run=client -o yaml | $(KUBECTL) apply -f -
	$(KUBECTL) -n $(K8S_NS) create secret generic mtls-certs $(foreach f,ca signer signer-key treasury treasury-key,--from-file=$(CERTS_DIR)/$(f).pem) --dry-run=client -o yaml | $(KUBECTL) apply -f -

# A Job's pod template cannot change in place, and every Job here is safe to re-run, so apply re-creates them.
k8s-apply:
	$(KUBECTL) -n $(K8S_NS) delete job --all --ignore-not-found
	$(KUBECTL) apply -k deploy/k8s/overlays/local

# A Job's pod completes and is never Ready, so the Jobs are waited for separately and their pods left out (both the
# legacy and the current Job label). Then no pod in the cluster may be stuck in a crash or image pull loop.
k8s-check:
	$(KUBECTL) -n $(K8S_NS) wait --for=condition=complete job --all --timeout=600s
	$(KUBECTL) -n $(K8S_NS) wait --for=condition=Ready pod -l '!job-name,!batch.kubernetes.io/job-name' --timeout=600s
	@if $(KUBECTL) get pods -A --no-headers | grep -E 'CrashLoopBackOff|ImagePullBackOff|ErrImagePull'; then echo "k8s-check: pods above are failing"; exit 1; fi
