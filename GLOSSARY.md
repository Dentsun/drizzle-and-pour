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
