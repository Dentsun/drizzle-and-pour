# Drizzle and Pour

A stablecoin-settled card issuer processor. Drizzle decides card payments as they happen. Pour handles what comes after: clearing, settlement, treasury and reconciliation.

## Language

**Business date**:
The day the card network is currently processing. It moves forward one day each time a day is closed, not with the wall clock.
_Avoid_: Simulated date, today

**Clearing file**:
The network's end-of-day list of purchases and refunds that actually settled, with totals so the receiver can check it arrived whole.
_Avoid_: Batch file, settlement file

**Clearing record**:
One line of a clearing file: a single purchase or refund, with the final amount.
_Avoid_: Clearing line, transaction

**Interchange**:
The fee the issuer earns from the merchant's side on each purchase, taken out of what the network pays over.
_Avoid_: Fee, commission

**Settlement advice**:
The network's end-of-day statement of the net amount it owes or is owed for the day, to be checked against the clearing file.
_Avoid_: Settlement report, invoice

**Close-out**:
In the sprint plan, the work that finishes sprint 1's loose ends before clearing starts.
_Avoid_: Wrap-up, cleanup

**Hold expiry**:
The time a hold on a customer's funds is released automatically because no purchase was ever cleared against it.
_Avoid_: Timeout, hold timeout

**DailyClose**:
The job that processes one business date's clearing file and turns it into postings, expired holds and the day's net amount.
_Avoid_: End-of-day run, batch job

**Deposit address**:
A blockchain address that belongs to one customer, so any USDC sent to it is known to be that customer's money.
_Avoid_: Wallet, funding address

**Sweep**:
Moving a deposit from the customer's deposit address into the treasury, after it has been credited.
_Avoid_: Consolidation, collection

**Dust**:
The part of a deposit smaller than one cent. It cannot be credited to a balance in cents, so it stays where it landed and is counted separately.
_Avoid_: Remainder, rounding

**Settlement transfer**:
The one on-chain payment from the treasury to the card network that pays a business date's net amount.
_Avoid_: Payout, settlement payment

**Nonce cancel**:
A transaction that does nothing but use up a transaction number the treasury reserved and could not use, so later transactions are not stuck behind it.
_Avoid_: Nonce skip, replacement

**Reconciliation run**:
One check, for one business date, that the books match the chain and the network's settlement advice, recording an exception for every difference it cannot explain.
_Avoid_: Recon job, audit

**Sub-account**:
A separate balance under a customer's account, with its own card and spending limits, funded from the main account. Whatever uses it, such as an AI agent, belongs to the integrator (for example Allowance), not to Drizzle.
_Avoid_: Agent (on Drizzle's side), sub-wallet
