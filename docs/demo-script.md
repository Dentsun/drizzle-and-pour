# Demo script

The three-minute story: what to click, what to say, and the test that proves each step. `make demo` plays steps 1 to 6 and prints the links for steps 7 and 8 (`scripts/demo.sh`, ADR 0093). The rest is read off the dashboard, Grafana and one chaos run. Everything runs on a local chain and a simulated bank; say so in the first sentence.

Before you start: `make demo` on a fresh stack (`make down STACKS="postgres kafka temporal obs chain services"` first when a run already used it). Sign in to the dashboard as `ada@example.test`; the generated password is in the state file the script names. Hosted, the same pages are at `https://drizzle.<domain>` and `https://grafana.drizzle.<domain>`; the ops pages and the Temporal UI ask for the basic-auth password that `make hosted-secrets` printed once (`docs/hosting.md`).

| Step | Do | Say | Proved by |
| --- | --- | --- | --- |
| 1. Sign up | `drizzlectl signup --email ada@example.test --password <password>`, then `drizzlectl login --email ada@example.test --password <password>`, then `drizzlectl card issue --account <id>` | "Ada gets a dollar account and a normal card. She never sees crypto." | `TestSignup_PrintsTheAccountAndNeverThePassword`, `TestCardIssue_PrintsTheNumberAndSendsTheSession` |
| 2. Fund | `drizzlectl fund --via ach --account <id> --amount 100.00 --key ada-<account id>` | "Her bank sends $100.00. The ledger credits it once, even when the bank sends the same transfer twice." | `TestScenario_BankTransferSentTwice_CreditsOnce` |
| 3. Tap | `drizzlectl tap --card <number> --expiry <expiry> --amount 4.50 --key coffee` | "A coffee. The answer comes back in under 100 ms and the issuer holds $4.50: posted stays $100.00, available is $95.50." | `TestScenario_ApprovedTap_HoldsTheAmount` |
| 4. Declines | Tap $400.00; `drizzlectl card update --card <id> --block-mcc 7995 --daily-limit 50.00`, then tap $9.00 with `--merchant SIMCASINO000001` (network-sim's casino) and $50.01 anywhere | "Three declines, each with its own code: not enough money (51), a blocked category (57), over the daily limit (61). None leaves a hold." | `TestScenario_DeclineMatrix_CodesInOrderAndNoHold` |
| 5. The duplicate tap | Send the $4.50 tap again with the same `--key`, three times | "The network retried. Same approval code, same lifecycle, still one hold. Twenty taps racing for the last $5.00 give exactly one approval too." | `TestScenario_DuplicateRequest_OneHold`, `TestScenario_RaceLastFunds_OneApproval` |
| 6. Close the day | `drizzlectl capture --lifecycle <id> --amount 5.40`, then `drizzlectl close-day` | "The merchant clears $5.40 with a tip. Pour posts it, works out the net (purchases less refunds less interchange), checks it against the network's advice to the cent, and pays it in USDC." | `TestScenario_Tip`, `TestScenario_DayCloseSettlesOnChain` |
| 7. The transfer | Dashboard, `/ops/days`: the day shows `settled` and the transaction hash. With `DRIZZLE_DASHBOARD_EXPLORER_URL` set (the testnet explorer's base URL) the hash is a link to it; on the local chain it is text. | "One transfer of the net amount to the settlement wallet, from treasury, signed by a separate service that holds the keys. Kill treasury right after it submits and the day still pays once." | `TestScenario_DayCloseSettlesOnChain`, `TestChaos_TreasuryKilledAfterSubmit_OneTransfer` |
| 8. The trace | Grafana, Explore (locally, sign in as `admin` with `DRIZZLE_GRAFANA_ADMIN_PASSWORD`; whether the hosted anonymous Viewer is offered Explore is untested), the Tempo data source, TraceQL `{ span.lifecycle_id = "<lifecycle id from step 3>" }` | "One tap, one trace: card-auth, policy and the ledger, and the Kafka event carries the same trace." | `TestTrace_OneTapSpansCardAuthPolicyLedger`, `TestTrace_EventHeaderCarriesTraceparent` |
| 9. Kill and recover | After `make host-stack`: `go test -tags chaos -count=1 -v -run 'TestChaos_PourKilledMidClearingFile_EachRecordPostsOnce' ./test/chaos/...`; `make test-chaos` runs all three | "The test kills pour halfway through a clearing file, restarts it, and checks every record posted once and the trial balance is zero. The same for treasury and ledger." | `TestChaos_PourKilledMidClearingFile_EachRecordPostsOnce`, `TestChaos_TreasuryKilledAfterSubmit_OneTransfer`, `TestChaos_LedgerKilledAfterCommit_RetryReturnsStoredHold` |

## Extras when there is time

- **Interchange.** The refund takes back its share. Run `TestScenario_InterchangeRules_TakeBackOnTheFile`: the file's trailer is the purchases' interchange less the take-backs, and the net keeps its form. The rates are modelled, not real.
- **An agent.** An outside merchant takes a payment token from the payer's browser and authorizes it once; a reused token is refused. `TestScenario_OutsideMerchant_TokenAuthorizeCaptureClose`, `TestScenario_OutsideMerchant_ReusedTokenRefused`.
- **What is public.** The hosted demo's public paths and the ones behind basic auth are the table in `docs/hosting.md`.

## If something goes wrong

- A tap answers 14 right after the card is issued: policy learns of a new card through Kafka. Wait a second and tap again; `make demo` retries for you.
- The second `make demo` run changes nothing; that is the point of the keys. To start the story over, `make down STACKS="postgres kafka temporal obs chain services"`.
