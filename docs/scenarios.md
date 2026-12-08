# Acceptance scenarios

Each scenario the issuer must pass, by title, with the test that proves it. `TestDocs_NamedTestsExist` in `test/docs` fails if a name here is not a test in the tree, so the list cannot drift from the code.

Status:

- `passes on dev`: the test was on `dev` before sprint 5.
- `sprint 4`: added with the sub-account and API-client work.
- `sprint 5`: added this sprint. It is first run in the stream's Docker pass, and a row is only as good as that run.
- `sprint 6`: added in sprint 6, first run in that stream's Docker pass.

Run them with `DRIZZLE_E2E_EXTERNAL=1 make test-e2e` against a Compose stack (`make up STACKS="postgres kafka temporal obs chain services"`), or `make test-e2e` alone, which starts the services itself. The crash tests run with `make test-chaos` on a fresh stack. The harness is `test/e2e/harness`.

| Scenario | What it shows | Tests | Status |
| --- | --- | --- | --- |
| Fund from a wallet | 10 USDC sent to a deposit address credits the balance once after the confirmations and is swept to treasury; a rescan changes nothing | `TestScenario_FundFromWallet` | passes on dev |
| Fund by bank transfer | The same ACH webhook sent twice credits once | `TestScenario_BankTransferSentTwice_CreditsOnce` | passes on dev |
| Approved tap | A $4.50 coffee is approved and held: posted unchanged, available $4.50 lower | `TestScenario_ApprovedTap_HoldsTheAmount` | passes on dev |
| Decline matrix | Unknown card, expired, frozen, blocked category, over the daily limit, over the available balance and a non-USD amount decline with their codes, in that order, and none leaves a hold | `TestScenario_DeclineMatrix_CodesInOrderAndNoHold` | passes on dev |
| Duplicate request | The same authorization sent three times gets three identical replies and one hold | `TestScenario_DuplicateRequest_OneHold` | passes on dev |
| Race for the last $5 | Twenty concurrent $5.00 taps on $5.00 approve exactly one and decline the rest with 51 | `TestScenario_RaceLastFunds_OneApproval` | passes on dev |
| Race for the last $5 at production budgets | The same race with card-auth at its 80 ms deadline and 20 and 30 ms call budgets: at most one approval, every other tap 51 or 91, the funds held once and no hold left once the void loop has run. The card's taps wait in card-auth's per-card line, and the tail of the line can run out of deadline (ADR 0119). `make test-e2e` in host mode runs it in a go test of its own; with `DRIZZLE_E2E_EXTERNAL=1` it skips, as Compose sets the budgets | `TestScenario_RaceLastFunds_AtMostOneApprovalAtProductionBudgets` | sprint 6 |
| Reversal | A reversal releases the hold once, a repeat changes nothing, and a network timeout reversal leaves no hold | `TestScenario_Reversal_ReleasedOnceThenTimeoutReversal` | passes on dev |
| Tip | Authorize $4.50, clear $5.40: $5.40 posted and the hold gone | `TestScenario_Tip` | passes on dev |
| Incremental (hotel) | Authorize $100, add $50, clear $142: one hold of $150, $142 posted, the hold released | `TestScenario_Incremental` | passes on dev |
| Split shipment | Authorize $60, clear $25 then $35: the hold falls to $35, then goes, and $60 is posted | `TestScenario_SplitShipment`, `TestScenario_SplitShipment_AfterSevenDayAdvance` | passes on dev |
| Force post | A clearing record with no authorization posts and opens a `force_post` exception | `TestScenario_ForcePost` | passes on dev |
| Hold expiry | A $20.00 hold that is never cleared survives seven day closes, expires at the eighth, and the funds are available again | `TestScenario_HoldExpiry` | passes on dev |
| Refund | A refund raises the balance and lowers the day's net by the same amount; its purchase's interchange is taken back to the cent | `TestScenario_Refund`, `TestScenario_InterchangeRules_TakeBackOnTheFile` | passes on dev, take-back `sprint 5` |
| Day close | A day with purchases, a refund and interchange nets to the network's advice, one USDC transfer pays it, the network marks the day settled and the network payable is zero | `TestScenario_DayCloseSettlesOnChain`, `TestScenario_InterchangeOn`, `TestScenario_Clearing_TrialBalanceStaysBalanced` | passes on dev |
| Just-in-time ramp | A close with treasury $30 short places one ramp order for the shortfall plus the buffer, settles, and INV-8 holds | `TestScenario_JustInTimeRamp_SettlesDay`, `TestScenario_ShortfallThenTopUp`, `TestScenario_BankLegClean_OnRampDay` | passes on dev |
| Reconciliation | A clean day has no exceptions; a bad control total, a $1 advice mismatch and an off-ledger transfer are each caught, with nothing posted or paid for the bad file | `TestScenario_ReconCleanDay`, `TestScenario_BadControlTotal`, `TestScenario_ReconFaults` | passes on dev |
| Crash safety | Killing treasury after it submits the settlement, ledger after a hold commits, and pour halfway through a clearing file leaves one transfer, no duplicate hold or posting, and a zero trial balance | `TestChaos_TreasuryKilledAfterSubmit_OneTransfer`, `TestChaos_LedgerKilledAfterCommit_RetryReturnsStoredHold`, `TestChaos_LedgerKilledAfterCommit_NoDuplicateHoldOnTheCard`, `TestChaos_PourKilledMidClearingFile_EachRecordPostsOnce` | treasury `passes on dev`, ledger and pour `sprint 5` |
| One trace | One tap yields one trace across card-auth, policy and ledger, and the `card.authorized` event carries the trace's `traceparent` | `TestTrace_OneTapSpansCardAuthPolicyLedger`, `TestTrace_EventHeaderCarriesTraceparent` | passes on dev |
| API client | An `agents`-scoped client gets a token, calls the agent API, is refused on the main account's card route, and loses access when revoked; the secret is shown once | `TestScenario_APIClient` | sprint 4 |
| Agent sub-account | Two agents with their allocations, each request sent twice: one of each, taps hit only their own sub-account, an over-allocation is refused, and the trial balance is zero | `TestScenario_SubAccounts` | sprint 4 |
| Agent rules | On an agent's card, a merchant off its list, an amount over its limit, a tap while frozen and a tap after its expiry decline with 57, 61, 62 and 54 in that order and leave no hold | `TestSubaccountRules_Scenario` | sprint 4 |
| Outside merchant | Through the acquirer API a payment token authorizes once, a reused token is refused with no card message, the capture clears into the agent's sub-account at the agent tier, and closing the agent returns its remainder | `TestScenario_OutsideMerchant_TokenAuthorizeCaptureClose`, `TestScenario_OutsideMerchant_ReusedTokenRefused`, `TestScenario_OutsideMerchant_CaptureUsesAgentTier`, `TestAcquirer_Authorize_TokenSpendsSubaccountBalanceOnce` | sprint 5, token spend `sprint 4` |
