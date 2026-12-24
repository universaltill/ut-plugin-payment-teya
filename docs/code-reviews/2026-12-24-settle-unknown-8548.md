# Review: plugin 0.4.4, an unanswered payment or refund is never called declined (ut-docs#8548)

Date: 2026-12-24. **Independent review: pending.** Stacked on #6 (0.4.3); merge #6 first.
Tested only against the in-repo fake, which follows Teya's public documentation. No sandbox, no card machine.

## What was wrong

1. Refund: Teya answered PENDING (or the answer was lost), the repeat was refused (rate limit, no token), and the
   plugin said "declined". Core then allows another refund with a new key: the customer could be refunded twice.
2. Sale: the same with a start whose answer was lost. The till said "nothing charged" while a request could be on
   the machine.
3. A 409 "this key is already used" was shown as "machine busy".
4. The pairing code could stay on the screen for 10 minutes; Teya's page gives it 300 seconds.

## What changed

- `settle.go`: open refund record (written before the call), lookup by our own reference, read-only `status` answer.
- `authorize.go`, `refund.go`, `broker.go`: a refusal counts only when nothing was sent before it.
- `manifest.json`: `ttl_s` 300, `merchant_reference` in the `payment_list` query, version 0.4.4.
- The fake: `expires_in`, the reference filter, 409 for a reused key with another body, refusals by the relay.

## Risks to look at

- **A refund can stay "unknown" for long.** If Teya refuses every repeat (for example 403 after a lost answer), the
  plugin never says "declined" again for that key. A person must check with Teya. This is chosen: the other side is a
  second refund.
- The open refund record keeps the newest 64. A till with more open refunds forgets the oldest, and a later refusal
  of that one would count as a decline again.
- A refund left open by 0.4.3 or older has no record. For that refund the old behaviour remains.
- Two refunds running at the same moment on one till share one record (read, change, write). A lost write could drop
  an open mark. Core's own journal still holds the refund while it runs.
- `refund_not_sent` is a new code. The till has no own text for it and shows its general refund text.
- The lookup needs the cloud's approved descriptor to allow `merchant_reference`. Before that it is refused and the
  payment stays unknown; it never becomes a decline.
- The `connect` block changed, so the cloud asks staff to review the new version before it serves it.
- `payment.teya.status` is answered but not declared in the manifest, so no till calls it.

## Tests

`settle_test.go`, written first and seen failing, plus the existing suite.
