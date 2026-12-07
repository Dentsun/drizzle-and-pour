# Dev mTLS certificates for the treasury-to-signer link (ADR 0083): a CA and the signer and treasury leaves, written by
# tools/devca to a Git-ignored directory. A file target, so an existing CA is kept; to rotate, delete the directory.
CERTS_DIR := deploy/certs/dev

.PHONY: certs
certs: $(CERTS_DIR)/ca.pem

$(CERTS_DIR)/ca.pem:
	go run ./tools/devca -out $(CERTS_DIR)
