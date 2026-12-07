#!/bin/sh
# Deploys MockUSDC to Anvil once, then tops the local mock ramp provider (RAMP_PROVIDER, optional) up to RAMP_FLOAT base
# units. ETH_RPC_URL comes from the environment.
set -eu

DEPLOYER=0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266
# The deployer's first transaction on a fresh Anvil always creates the contract here.
MOCK_USDC=0x5FbDB2315678afecb367f032d93F642f64180aa3

# Mints the provider only the difference, from the deployer, so a rerun mints nothing and the provider's own nonce is
# untouched. Treasury's scanner sees no log for this mint: it is not to treasury.
top_up_provider() {
  [ -n "${RAMP_PROVIDER:-}" ] || return 0
  have=$(cast call "$MOCK_USDC" "balanceOf(address)(uint256)" "$RAMP_PROVIDER" | cut -d' ' -f1)
  if [ "$have" -ge "$RAMP_FLOAT" ]; then
    echo "ramp provider $RAMP_PROVIDER holds $have base units"
    return 0
  fi
  cast send "$MOCK_USDC" "mint(address,uint256)" "$RAMP_PROVIDER" "$((RAMP_FLOAT - have))" --unlocked --from "$DEPLOYER" >/dev/null
  echo "ramp provider $RAMP_PROVIDER topped up to $RAMP_FLOAT base units"
}

if [ "$(cast code "$MOCK_USDC")" != "0x" ]; then
  # No immutables, so the runtime code at the address matches the built contract byte for byte.
  if [ "$(cast code "$MOCK_USDC")" != "$(forge inspect src/MockUSDC.sol:MockUSDC deployedBytecode)" ]; then
    echo "code at $MOCK_USDC differs from the built MockUSDC: run make down, then make up" >&2
    exit 1
  fi
  echo "MockUSDC already deployed at $MOCK_USDC"
  top_up_provider
  exit 0
fi

forge script script/DeployMockUSDC.s.sol:DeployMockUSDC --rpc-url "$ETH_RPC_URL" --unlocked --sender "$DEPLOYER" --broadcast

if [ "$(cast code "$MOCK_USDC")" = "0x" ]; then
  echo "no contract at $MOCK_USDC after deploying: the deployer had already sent a transaction, so the address differs. Run make down, then make up" >&2
  exit 1
fi
echo "MockUSDC deployed at $MOCK_USDC"
top_up_provider
