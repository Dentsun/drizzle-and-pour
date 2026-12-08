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
A zero-value transaction from the treasury to itself, sent on a transaction number that a transfer could not use. It is sent when the signer refuses a transfer, and when an operator cancels an unverified transfer. Later transactions are not stuck behind the number.
_Avoid_: Nonce skip, replacement

**Reconciliation run**:
One check, for one business date, that the books match the chain and the network's settlement advice, recording an exception for every difference it cannot explain.
_Avoid_: Recon job, audit

**Sub-account**:
A separate balance under a customer's account, with its own card and spending limits, funded from the main account. Whatever uses it, such as an AI agent, belongs to the integrator (for example Allowance), not to Drizzle.
_Avoid_: Agent (on Drizzle's side), sub-wallet

**Unverified transfer**:
A treasury transfer whose outcome the chain cannot confirm: a receipt that does not match, no confirmation within the timeout, or the re-sign limit reached. It blocks the day until an operator resolves it.
_Avoid_: Stuck transfer, pending transfer

**Retry intent**:
A new transfer intent for a business day's settlement, made after the last attempt failed or was cancelled. Its key carries a retry number, for example `settlement:<date>:2`.
_Avoid_: Resend, second attempt

**Operator recovery**:
The operator's way out of an unverified transfer: check each stored hash on the chain, then confirm the transfer or cancel its nonce. It is never a database edit.
_Avoid_: Manual fix, override

**USD account mode**:
An account where the customer sees and funds dollars only. Deposits arrive by bank transfer, and Drizzle converts the money to USDC behind the scenes. No address, transaction hash or USDC wording is shown.
_Avoid_: Fiat mode, bank mode

**usdc_visible**:
The account mode in which the customer also sees the USDC deposit address.
_Avoid_: Crypto mode, wallet mode

**Account mode**:
The customer's setting, `usd` or `usdc_visible`, that decides what the customer sees of the money. Only the customer can change it.
_Avoid_: Plan, tier

**Bank leg**:
The part of a reconciliation run that compares the ledger's bank cash with the bank's statement, exact in cents.
_Avoid_: Bank check, bank recon

**Ramp (mock provider)**:
The step that turns bank dollars into USDC when treasury is short for a settlement. The local mock provider stands in for a real one: it sends USDC from its own account on the local chain.
_Avoid_: Conversion, on-ramp

**Browser tokenizer**:
The step where a payer's browser sends card details straight to network-sim and gets back a one-time token, so the merchant never receives the card number.
_Avoid_: Card vault, card form

**Merchant origin allow-list**:
The web origins allowed to request payment tokens for one merchant, set from configuration. A request from any other origin is refused.
_Avoid_: CORS list, whitelist

**k3d**:
A tool that runs a k3s cluster inside Docker on the development machine, so the Kubernetes manifests can be checked locally.
_Avoid_: k3s (the hosted distribution), local Kubernetes

**Overdrawn flag**:
The boolean on the account read that is true when available balance is below zero, which an ACH return can cause.
_Avoid_: Negative balance, overdraft

**Interchange rules mode**:
The network-sim mode that prices interchange by agent card, ticket size, merchant category and card presence, first match wins. It is the default mode. The other two are flat (one rate) and off (none). The rates are modelled, not real.
_Avoid_: Interchange table, fee schedule

**Take-back**:
The part of a purchase's interchange that a refund gives back, in proportion to the refunded amount. It is worked out once, at the day cut, and stored, so a later change of interchange mode never changes it. It rides on the refund's clearing line, and the file's trailer interchange is the purchases' interchange less the take-backs. Once the purchase is fully refunded, its take-backs add up to its interchange.
_Avoid_: Clawback, interchange reversal, refund fee

**Agent card**:
A card whose number is in the agent range (prefix `999943`), issued for a sub-account. The network recognises it from the number alone and prices it at the agent rate. Cards issued before that range existed stay in the main range and are not agent cards.
_Avoid_: Agent (on Drizzle's side), agent's card

**Card presence**:
Whether the card was in front of the merchant. A tap at a terminal is card present (entry mode `071`). A payment through the acquirer's online interface is card not present (entry mode `081`). Presence decides which interchange rule applies.
_Avoid_: Channel, POS mode

**Hosted secrets**:
The Kubernetes Secrets on the hosted VM. `make hosted-secrets` generates the values into a gitignored file on the operator's machine, and the install creates the Secrets from that file on the VM. No secret value appears in a committed file or a rendered manifest.
_Avoid_: Env file, server .env

**Caddy fallback**:
The fallback way to host the demo if k3s does not fit: the Compose stack behind Caddy, with automatic HTTPS and the same protected paths as the cluster. Host cron runs the nightly jobs.
_Avoid_: Plan B, Compose hosting
