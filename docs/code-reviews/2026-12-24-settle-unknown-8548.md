# Review: plugin 0.4.4, an unanswered payment or refund is never called declined (ut-docs#8548)

Date: 2026-12-24. First independent review: changes asked for, all answered below. **Second review: pending.**
Stacked on #6 (0.4.3); merge #6 first. Tested only against the in-repo fake, which follows Teya's public documentation.
No sandbox, no card machine.

## What was wrong before 0.4.4

1. Refund: Teya answered PENDING (or the answer was lost), the repeat was refused, and the plugin said "declined". Core
   then allows another refund with a new key: the customer could be refunded twice.
2. Sale: the same with a start whose answer was lost.
3. A 409 "this key is already used" was shown as "machine busy".
4. The pairing code could stay on the screen for 10 minutes; Teya gives it 300 seconds.

## What the first review found, and the answer

| Finding | Answer |
|---|---|
| B1: 9 query names, the cloud allows 8, the whole provider engine would stop | `sort` removed (nothing sends it). `validate.sh` checks the cloud's limits, with its own test in CI |
| H1: a refund over two card payments could be paid twice | One record for the whole refund, written before the first call and kept as `done` |
| M1: the record failed in the unsafe direction | No shared key: each refund has its own. Full: refused, nothing sent. Unreadable: `outcome_unknown`, nothing sent, nothing overwritten |
| M2: Pay again after a lost start | Searches by our reference first; starts with the same key only when nothing is found |
| Low: sale record overflow | Unsettled sales are never pushed out; full = refused, nothing sent |
| Low: exact reference, a paid one wins | Tests added; both mutations now fail the suite |
| Low: HUF | Refused for sales, refunds, display and tabs |

## What the second review found, and the answer

| Finding | Answer |
|---|---|
| H2: a sale was sent when its record could not be written | Written and read back first (3 tries). No record: nothing is sent |
| M5: the reader check freed an unknown sale | The earlier try is looked at first; then a refusal of this call stays `outcome_unknown` |
| M6: 64 unknown sales blocked Teya for up to 7 days | 250 places; from 32 on each new sale asks Teya about one old sale. Teya's answer frees the place |
| L1: a refund place could be overwritten | It is read again right before the write |
| L2: a final FAILURE | Own state `failed`: asked again it stays `refund_denied`, with no call |
| L3: refund places ran out at about 300 in 14 days | Up to 200 refunds share a place. Test: 5,000 open refunds, none refused or forgotten |
| L4: no test for a FAILURE of a later part | Added. Also: with an earlier call, a FAILURE of the first of several parts is unknown |

## What the third review found, and the answer

| Finding | Answer |
|---|---|
| M9: a lookup could overwrite a newer try of that sale | The record is read again before the write; if it changed, nothing is written |
| M10: a first 409 CONFLICT was called refused | Every 409 is unknown: Teya names "already refunded" as a reason |
| L5: an unlisted 400 code was called refused | Only the documented refusals count, the rest is unknown |
| L6: a lookup could use up the time of a 30 s till | It runs only when 10 s and a whole payment start still fit |

## Refund codes for the till's fixed list

The till will count a refund as refused only for reasons on a fixed list (`payment-provider-contract.md`, universal-till#3128).
`refund_failed` and `provider_unavailable` are not on it, so a plain refusal would have stayed open.

| Sent | When |
|---|---|
| `refund_denied` | Teya's final FAILURE; 400 BAD_REQUEST or TRANSACTION_NOT_ALLOWED, 401, 403, 404, 422, 429 |
| `refund_not_sent` | Refused by the till or the cloud relay before anything went to Teya; or it could not be recorded |
| `outcome_unknown` | 5xx, 408, any other 400, every 409, a lost answer, still PENDING, a code we do not know, any refusal after an earlier send |
| `refund_partial` | One part of a split refund went through (both tills keep it open) |

`unknown_original_payment`, `too_many_original_payments`, `invalid_refund_amount` and `currency_unsupported` stay: they are on the list.
Found on the way: a 400 whose body had no code was called refused, although it can be Teya's 400 UNKNOWN. It is unknown now.
Till v0.45.0 treats only `outcome_unknown` and `refund_partial` as open, so each code means the same there.

## Risks to look at

- **A refund can stay "unknown" for long.** If Teya refuses every repeat, the plugin never says "declined" for that refund.
  A person must check with Teya. This is chosen: the other side is a second refund.
- **Teya does not document how long it keeps a refund's Idempotency-Key.** If an unknown refund is asked again after Teya
  forgot the key, Teya could make a second refund. The plugin cannot see this. Question for Teya.
- If all 250 places hold unknown sales AND Teya does not answer the lookup, a new Teya sale is refused with nothing sent.
- The lookup costs one status read (seconds) before the payment starts, only from 32 open sales on.
- An older sale found paid is only logged and kept (50 newest); the till's own list of open payments is where a manager sees it.
- Refunds that share a place rely on the 100 ms look below also when one is marked finished; a lost mark stays `open`, the safe side.
- After 14 days a finished refund may be forgotten. If the till still asks for it then, a refusal counts as a decline.
- The host store has no compare-and-set. Two different refunds that take the same free place at the same moment both look
  again after 100 ms and one moves on. If the host needs more than 100 ms between reading and writing, one mark can be lost.
- The sale records are still one key. Each start reads its record back, but another sale that read the key before and writes
  it after that can still remove it. The Idempotency-Key still prevents a second request.
- The search needs the cloud's served descriptor to allow `merchant_reference` (ut-cloud seed). Before that it is refused,
  and the payment stays unknown.
- `payment.teya.status` is answered but not declared here. The hook for the core contract is a separate pull request.

## Tests

Written first and seen failing (`settle_test.go`, `scripts/validate.test.sh`), plus the existing suite.
