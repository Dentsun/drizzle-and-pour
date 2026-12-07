# drizzlectl

Operator CLI. v0 came in sprint 2 (M2 close-out), more commands arrive with each milestone, and it is polished in M7.

## Job

A thin client over the public API, the simulators' control APIs and the ledger's funding posting. It holds no logic of its own, so a person can sign up, issue a card, fund it, tap it and read the balance by hand. `close-day` is `pour`'s ops gRPC (`CloseDay`, then `GetBatch` until the batch is settled, receivable or blocked). The treasury and operator commands are thin clients over the services' ops gRPC: `treasury` for deposit addresses and balances, `pour`'s `ResumeDay`, and `recon`'s `ListExceptions` and `ResolveException`. The one exception is `treasury topup`, which talks to the local chain.

## Interfaces

- **Serves:** a command line. Run `drizzlectl` with no arguments for the usage.

  | Command | Does |
  | --- | --- |
  | `signup --email --password` | `POST /v1/customers`; prints the account ID. A retry with the same email replays the stored reply |
  | `login --email --password` | `POST /v1/sessions`; saves the 15-minute JWT to `session.json` under the user's config directory (`os.UserConfigDir()/drizzlectl`), owner-only. It is never printed |
  | `card issue --account` | Issues a card and prints the number and expiry once; the API never shows the number again |
  | `sub-account create --account --name --ref [--allocate 20.00]` | Creates a sub-account, keyed by `--ref` (sent as `reference`; the route ignores `Idempotency-Key`), with an optional opening allocation, and prints `subaccount_id` |
  | `fund --account --amount 100.00 --key [--reason] [--authorized-by]` | Operator funding: a ledger `adjustment` debiting `bank_cash` and crediting `customer:<account>` (ADR 0056) |
  | `tap --card --expiry --amount 4.50 [--merchant]` | One authorization through network-sim. The merchant sets the category (default `SIMCOFFEE000001`, MCC 5814; `SIMCASINO000001` is 7995), so there is no `--mcc` flag |
  | `status --account` | Posted, held and available in minor units, and the active holds |
  | `scenario <name>` | Signs up a throwaway customer, issues and funds the cards, waits until `policy` knows them, plays the network-sim scenario and checks it: each step's expected code, plus, for `race-last-funds`, exactly one approval and `51` for the rest (INV-4), and for `duplicate-request`, the same code `00`, approval code and lifecycle on every reply (INV-5). Exits non-zero on any miss. The scenarios are `approved-tap`, `decline-matrix`, `duplicate-request`, `race-last-funds`, `reversal` |
  | `capture --lifecycle --amount 5.40 [--final=false]` | Queues a purchase clearing record on network-sim's open business date (`POST /v1/captures`), as a scripted merchant. It is not capped at the authorized amount, so `capture --amount 5.40` on a $4.50 tap clears the tip. `--final=false` leaves the rest of the hold for a later capture |
  | `close-day [--days N]` | For each of N days (1 to 31, default 1): `POST /v1/days/close` on network-sim, then `pour`'s `CloseDay` for the date it returns, then waits (up to two minutes a day) through `computed` and `settling` until the batch is `settled` (paid on chain and posted, or a zero net) or `receivable` (a negative net), and prints `business_date D status S records R net N`. A `blocked` batch is printed with ` block_reason R` appended (`bad_file`, `unknown_card`, `advice_mismatch`, `liquidity_shortfall`, `transfer_failed`, `transfer_cancelled`, `transfer_unverified`) and ends the run with exit 1. A positive net pays on chain first, so treasury needs the net plus its buffer in USDC (`treasury topup`) |
  | `deposit-address --account` | `treasury`'s `GetDepositAddress` (the account ID is its key, so a repeat prints the same address); prints `address` and `ledger_account_code`. The public deposit-address endpoint waits for M6 |
  | `treasury balances` | `GetOnChainBalances` at treasury's newest block with 10 confirmations; prints `treasury_address`, `block_number`, `treasury_base` (and `treasury_usdc`), `deposit_addresses_base`, `dust_base` and one `pending kind ref amount` line per in-flight item. Chain amounts are base units, six decimals |
  | `treasury topup --amount 500.00` | Mints that many `MockUSDC` to treasury's address (read from `GetOnChainBalances`) through the ABI in `platform/usdc`, sent from the node's first unlocked account, and waits for the receipt. It also sets treasury's gas to 100 ether with `anvil_setBalance` unless it already holds 1 ether. Only chain 31337 is accepted: any other chain is refused before anything is sent, with "send from a capital-source wallet". drizzlectl only mints; the mint is a `Transfer` from the zero address and treasury's scanner posts the `capital` once (ADR 0072) |
  | `resume-day --date YYYY-MM-DD` | `pour`'s `ResumeDay`: wakes a blocked day close, which re-runs the blocked step's checks and goes on or stays blocked. It never forces a payment. Prints `business_date D status S block_reason R` as the batch stands, without waiting for the run |
  | `retry-settlement --date --note` | `pour`'s `RetrySettlement`, after the day's transfer failed (`transfer_failed`) or was cancelled (`transfer_cancelled`): reads the batch with `GetBatch` and asks for the next intent, key `retry:<date>:<n>` with n one above the batch's current intent (`settlement:<date>` is 1, `settlement:<date>:<k>` is k, parsed by `platform/settlementkey`). The run pays the same net to the same address under `settlement:<date>:<n>`. The note is required. Prints `business_date D status S transfer_intent_key K` |
  | `resolve-unverified --date --note` | `pour`'s `ResolveUnverified`, after `transfer_unverified`: treasury re-checks the transfer and confirms it, or spends its nonce with a cancel; after a cancel the day blocks with `transfer_cancelled` and `retry-settlement` pays it. The key is `resolve-unverified:<date>:<sha256 of the note>`, and the note is required. Prints `business_date D status S block_reason R transfer_status T cancel_intent_key C` |
  | `exceptions [--date D] [--open]` | `recon`'s `ListExceptions`: one `id date type status ref detail` line per exception, then `exceptions N`. `--open` lists only open ones, no `--date` lists every date |
  | `resolve --id --note` | `recon`'s `ResolveException`. The note is required and says what was done. The key is `resolve:<id>:<sha256 of the note>`, so a repeat with the same input is one resolution and another note on a resolved exception fails (recon's FailedPrecondition) instead of overwriting it |

  Amounts are text parsed into integer cents (`ParseAmount`): `100.00` is 10000, `4.5` is 450, and `1.005`, a sign or an exponent is refused. No float is involved.

- **Calls:** `accounts-api` (`DRIZZLE_ACCOUNTS_URL`, default `http://127.0.0.1:8090`), `network-sim` (`DRIZZLE_NETWORK_SIM_URL`, default `http://127.0.0.1:8091`), the ledger's gRPC (`DRIZZLE_LEDGER_TARGET`, default `127.0.0.1:9101`, plaintext), `pour`'s gRPC (`DRIZZLE_POUR_TARGET`, default `127.0.0.1:9121`, plaintext), `treasury`'s gRPC (`DRIZZLE_TREASURY_TARGET`, default `127.0.0.1:9131`) and `recon`'s gRPC (`DRIZZLE_RECON_TARGET`, default `127.0.0.1:9151`), both plaintext. `treasury topup` also calls the chain node's JSON-RPC (`DRIZZLE_CHAIN_RPC_URL`, default `http://127.0.0.1:8545`) and the token at `DRIZZLE_USDC_ADDRESS` (default `0x5FbDB2315678afecb367f032d93F642f64180aa3`, the first deployment from Anvil's first account). Later: `bank-sim` ops (behind basic auth when hosted).
- **Events:** None.

## Data

One file: `session.json` in the user's config directory, holding the JWT. Delete it to log out.

## Operator funding

`fund` is the only way to put money on an account until `treasury` (M4) and `bank-sim` (M6) exist. The ledger idempotency key is `fund:<--key>`, and `--key` is required: the same key funds once. The ledger returns the stored posting for a repeated key without comparing bodies, so `fund` compares the returned entries itself: a repeat with the same amount and account prints the stored transaction, and a repeat with a different `--amount` or `--account` fails with "key already posted a different credit" and exits non-zero. Nothing is posted twice either way. `--reason` (default "operator funding") and `--authorized-by` (default the OS user) go into the posting's reference.

Anyone who can reach the ledger's gRPC port can fund an account: the local and demo stacks publish it on `127.0.0.1` only, which is why this is acceptable there and wrong for a hosted setup. The posting code is in `fund/`, an exported package the end-to-end harness uses too.

## Failure modes

- A tap right after `card issue` can answer `14` until `policy` has seen the card through Kafka. `scenario` waits for that (up to 240 taps, a minute); `tap` by hand does not, so repeat it.
- The session lasts 15 minutes. A `401` prints "run drizzlectl login again".
- `card issue`, `scenario` and `capture` use a fresh `Idempotency-Key` per run, so a retry after a lost reply issues a second card or queues a second clearing record, which `pour` then posts as a second purchase.
- Every acceptance scenario is meant to be a `drizzlectl scenario <name>` command; the five card scenarios are there, the rest arrive with their milestones.
- `close-day` closes whichever date network-sim has open and takes no date: within one run each cut after the first names the day after the last, but running the command again after a lost network-sim reply closes the next day, so check `GET /v1/clearing-files/{date}` first. The command checks that `pour` answers before the first cut, but a `pour` failure after a cut still leaves that date cut and never closed, and the command cannot go back to it: close it with `pour`'s `CloseDay` directly. A blocked day is not retried by the command: a `liquidity_shortfall` clears by itself once a `treasury topup` is confirmed, and the others wait for `resume-day` after the cause is fixed. Either way, `GetBatch` (or `exceptions --date`) shows how it ends. `settled` comes before the network's confirmation and recon, which pour runs after the command returns. Running `pour`'s `CloseDay` again for a date whose file was rejected is not exposed by the command yet (the end-to-end harness does it directly, `ReSettle`).
- Against the Compose stack: `treasury` and `signer` are in the services stack, and `make up STACKS=chain` and then `make up STACKS="postgres kafka temporal chain services"` (chain first, because treasury's boot exits when no token is deployed) start them with the defaults these commands use: treasury at `127.0.0.1:9131`, the chain at `http://127.0.0.1:8545`. `treasury topup` needs only treasury and Anvil; the capital then appears in the ledger about 10 blocks later (10 seconds), once. The end-to-end scenario `TestScenario_TopUpPostsCapitalOnce` runs the built binary this way. A top-up does not post anything itself.
- `treasury topup` is not idempotent: a mint twice is twice the USDC, and treasury posts each as `capital`. If the command fails after sending, check `treasury balances` before running it again. It needs a node whose first account is unlocked and funded (Anvil); on any other chain it refuses.
- `retry-settlement` reads the batch's key each time, so running it again after a success asks for the retry after that one, and pour refuses it (FailedPrecondition): a day is never paid twice by repeating the command. It is refused too while the transfer is unverified, still in flight, or settled.
- `resolve-unverified` shows treasury's reason first when it refuses: `still_pending` (a hash is mined but not final; try later), `nonce_used` (another transaction used the nonce), `bad_receipt`, `not_unverified`, or `cancel_unverified` (the cancel itself ended unverified: a hand check of the chain).
- `resume-day` and `resolve` show the service's own reason when it refuses (a batch that is not blocked, a `bad_file` block, an unknown exception ID). `treasury` and `recon` must be running for their commands; each call gives up after 30 seconds.
- Errors never repeat the request body, which could hold a password or a card number.

## Layout

- `cmd/drizzlectl/`: the binary's entry point; wires the real HTTP client, ledger connection and config directory.
- `fund/`: the funding posting (`Funder.Credit`), exported.
- `closeday/`: the day close (`CutDay` on network-sim, `Settle` on pour), exported; the end-to-end harness uses it too. `closeday/closedaytest` is a fake of pour's two calls for tests.
- `internal/cli/`: the commands, `ParseAmount` and the scenario setup. `ops.go` holds the pour, treasury and recon commands and the small client interfaces they use; `topup.go` is the mint. Nothing outside this folder can import it.
