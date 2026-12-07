# contracts

Foundry project for `MockUSDC`: a 6-decimal test token with open minting and EIP-3009 `transferWithAuthorization`. It is used on Anvil for development and CI. Hosted demos and the by-hand testnet session use Circle's USDC on Base Sepolia instead (ADR 0069). Milestone M4.

`src/MockUSDC.sol` and `test/MockUSDC.t.sol` are copied unchanged from Allowance (the git blob ids match), so the same token runs in Compose, in every chain test and in Allowance. Only the deploy path differs. Open mint means anyone can create tokens: never deploy it to a public chain.

| Path | What |
| --- | --- |
| `foundry.toml` | solc `0.8.39` |
| `src/MockUSDC.sol` | the token, one file with no imports |
| `script/DeployMockUSDC.s.sol` | the `forge script` that deploys it; declares its own two cheatcodes, so it builds without forge-std |
| `test/MockUSDC.t.sol` | Foundry tests of the token |
| `lib/forge-std` | git submodule at `f3dae6e` (v1.17.0, Allowance's pin); only `test/` needs it |
| `Dockerfile`, `deploy-token.sh` | the `deploy` stage Compose runs and the Go chain tests build; the `test` stage adds `test/` and forge-std |

## Interface

| Member | Behaviour |
| --- | --- |
| `name()`, `symbol()`, `version()`, `decimals()` | `USDC`, `USDC`, `2`, `6` |
| `totalSupply()`, `balanceOf`, `allowance`, `transfer`, `approve`, `transferFrom` | standard ERC-20 |
| `mint(address,uint256)` | anyone may call |
| `DOMAIN_SEPARATOR()` | EIP-712 domain `USDC` / `2`, from the current chain ID and the contract address |
| `transferWithAuthorization(from,to,value,validAfter,validBefore,nonce,v,r,s)` | valid only when `validAfter < now < validBefore`; anyone may submit it; `s` must be in the lower half |
| `authorizationState(authorizer,nonce)` | `true` once the nonce is used |

Real USDC differs: it has an owner, roles, a blacklist and a pause, is upgradeable, and rejects `mint` to the zero address. See Allowance's `contracts/README.md` for the full list.

## Tests

```bash
make test-contracts   # builds the test image, then runs forge fmt --check and forge test inside it
```

The sources are copied into the image, not bind-mounted, so there is no path conversion on Windows and no root-owned files on Linux. The make target checks the forge-std submodule out on a fresh clone (`git submodule update --init contracts/lib/forge-std`). CI does not run it: it checks out no submodules, which is why the deploy needs no forge-std. `make test-int` does not include it either.

## Where the token runs

- **Compose** (`make up STACKS=chain`): Anvil mines a block every second, and `token-deploy` builds the `deploy` stage and runs `forge script` from Anvil's first account. A fresh Anvil's first deployment lands at `0x5FbDB2315678afecb367f032d93F642f64180aa3`, the default `DRIZZLE_USDC_ADDRESS`. `deploy-token.sh` skips when the code is already there, so `make up` twice is safe; it fails loudly if the bytecode differs or the address moved (`make down`, then `make up`). The container stays up, healthy, so `up --wait` also passes on a stack that is already running. Check it:

  ```bash
  docker compose -f deploy/compose/compose.chain.yml exec -T anvil cast call 0x5FbDB2315678afecb367f032d93F642f64180aa3 "name()(string)"   # "USDC"
  ```

- **Go chain tests** (`platform/anviltest`): a private Anvil per test. The token is built once per test binary from the same `deploy` stage (`forge inspect` prints the creation bytecode), then deployed by transaction into each Anvil. Docker caches the layer that downloads solc, so only the first build is slow.
- **Go callers** use the hand-written ABI in `platform/usdc` (no abigen). Adding a token call means adding it to `abi.json` and its test.

## `platform/anviltest`

```go
a := anviltest.Start(t)            // private Anvil, removed with the test; a.Client is an ethclient, a.RPC the raw client
token := a.DeployToken()           // from a.Deployer (Anvil account 0); also stored in a.Token
a.Mint(addr, usdc.BaseFromCents(500))
a.SetAutomine(false)               // transactions now wait in the pool
hash := a.Send(ethereum.CallMsg{From: a.Deployer, To: &to, Value: big.NewInt(1)})
a.Mine(1)                          // or leave it pending for a reorg or stuck-transaction test
a.Reorg(1)                         // the newest block is replaced by an empty one; its transactions are gone, not replayed
```

Also `Snapshot`/`Revert`, `SetNextBaseFee`, `Impersonate`, `SetBalance`, `DropTx`, `WaitReceipt` (fails on a revert) and `WaitMined`. Call `DeployToken` and `Mint` before `SetAutomine(false)`: they wait for a receipt. `anviltest.Image` must equal the image in `deploy/compose/compose.chain.yml` and `contracts/Dockerfile`; a unit test checks it. Chain tests carry the `integration` tag and need Docker.

`anviltest.Attach(t, url, token)` controls a chain that is already running instead, the Compose Anvil in the end-to-end scenarios (`url` is `http://127.0.0.1:8545` by default, `token` the default address above). It has the same helpers, starts and stops nothing, and fills `a.Accounts` with the node's unlocked accounts, `a.Deployer` first. Mint and Send work on a stack whose blocks come every second, but every transaction waits for its receipt, so do not call `SetAutomine` or `Reorg` on a shared stack.
