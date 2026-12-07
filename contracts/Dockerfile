# Build context: this directory. `deploy` needs no submodule, so Compose and the Go chain tests build it on a fresh clone;
# `test` adds forge-std (make test-contracts checks the submodule out first).
FROM ghcr.io/foundry-rs/foundry:v1.10.1 AS deploy
COPY --chown=foundry:foundry foundry.toml /home/foundry/contracts/foundry.toml
COPY --chown=foundry:foundry src /home/foundry/contracts/src
COPY --chown=foundry:foundry script /home/foundry/contracts/script
WORKDIR /home/foundry/contracts
RUN forge build
COPY --chown=foundry:foundry deploy-token.sh /home/foundry/deploy-token.sh
ENTRYPOINT ["/bin/sh", "/home/foundry/deploy-token.sh"]

FROM deploy AS test
COPY --chown=foundry:foundry test /home/foundry/contracts/test
COPY --chown=foundry:foundry lib /home/foundry/contracts/lib
RUN forge build
ENTRYPOINT ["/bin/sh", "-c", "forge fmt --check && forge test"]
