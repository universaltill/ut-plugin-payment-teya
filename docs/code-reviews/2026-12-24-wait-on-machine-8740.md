# Review: wait for the customer on the card machine (ut-docs#8740)

Date: 2026-12-24. Plugin 0.4.2. Owner bug: with a tip screen before the card the till said "The card may
have been charged" after 17 s while the customer was still on the machine, and a cancel or a failure on
the machine was not named.

What changed: the payment entry declares `authorize_wait_seconds: 165`; the plugin plans by the wait the
till sends (follow to 2 minutes, one cancel request, keep reading; 30 s plan on an older till); every
final status has its own code; "Pay again" settles the earlier request; a listed machine says
`state_not_reported`.

Checks run: `GOOS=wasip1 GOARCH=wasm go vet ./...`, `go test ./...`, gofmt, `scripts/build.sh`,
`scripts/validate.sh`, `scripts/guard-plugin-i18n.sh`, `scripts/package.sh`, `scripts/check-version-bump.test.sh`. New tests were seen failing before the code.

## Outcomes driven on the Teya mock app (emulator, sandbox, real cloud relay), 2026-12-24

Debug till built from this branch, plugin 0.4.2, one item of 1.00 GBP, "Maximise Tips" on.

| What was chosen on the mock / the till | Teya status, status_reason | Till message | Sale |
|---|---|---|---|
| Tip 10%, Mastercard magstripe, read ok | SUCCESSFUL | receipt, tip 0.10 | paid after 35 s |
| No tip, Mastercard "OkPin", online PIN Submitted | SUCCESSFUL | receipt | paid after 92 s |
| No tip, Visa magstripe | SUCCESSFUL | receipt | paid |
| No tip, Maestro magstripe, PIN Submitted | SUCCESSFUL | receipt | paid |
| Online PIN Canceled | CANCELLED, CANCELLED_BY_USER | Payment cancelled on the card machine. Nothing was charged. The sale is still open. | open, unlocked |
| Online PIN Failed | CANCELLED, CANCELLED_BY_USER | same | open, unlocked |
| Customer presses X on the tip screen | CANCELLED, CANCELLED_BY_USER (8 s) | same | open, unlocked |
| Cashier presses Cancel on the till | CANCELLED, CANCELLED_BY_EPOS (3 s) | same | open, unlocked |
| Decline test card (Visa ending 4982) | FAILED, CONNECTION_ERROR | The payment did not go through on the card machine. Try again or choose another payment method. | open, unlocked |
| Tip 15%, Maestro contactless DCC, PIN Submitted | FAILED, CONNECTION_ERROR | same | open, unlocked |
| "Succeed reading?" off (card read fails) | stays IN_PROGRESS, the machine asks for the card again | waiting panel with Cancel | waiting |
| Nobody acts for 2 minutes | our cancel at 120 s, then CANCELLED, CANCELLED_BY_EPOS (123 to 127 s) | The card machine waited too long and stopped the payment. Nothing was charged. Tap Pay to try again. | open, unlocked |
| Pay again on the same sale after a cancel, tip 20%, PIN Submitted | new request, SUCCESSFUL | receipt, tip 0.20 | paid |

"The card may have been charged" did not appear in any run. Not producible on the mock, covered by unit
tests against the spec's enum only: DECLINED_ONLINE / DECLINED_OFFLINE (card declined), TIMEOUT, EXPIRED,
NOTIFICATION_EXPIRED, TERMINAL_UNREACHABLE, SUPERSEDED_BY_NEW_TRANSACTION, TRANSACTION_ALREADY_IN_PROGRESS,
UNSUPPORTED_CURRENCY, COMM_TIMEOUT, CARD_PROCESSING_ERROR, UNKNOWN, and an unreadable status (unknown).
The request's `progress_status` (TIP_SELECTION, PIN_ENTRY ...) is not read: only the final status decides.

## Independent review

Reviewer: Opus subagent, read only, not the author. No P1 (no path that charges twice or reports a paid
request as unpaid). Findings and what was done:

- P2 stale end-to-end test expected the old text for `card_declined`: fixed, cases added for `reader_timeout`, `payment_failed`, `cancelled`.
- P2 the cashier's Cancel could not get a call slot beside the running authorize on a till with two slots per plugin (Android, iOS): `payment.<key>.cancel` is now a sale-path call, with a test on the mobile caps.
- P2 "Nothing was charged" for FAILED reasons Teya has not confirmed: the `payment_failed` text no longer promises it; question recorded for the Teya call of 2026-12-30.
- P3 the wait in the payload could disagree with the real deadline: the runtime that sets the deadline now writes the value (and removes one that came in).
- P3 plugin margin 1 s measured from the wrong clock: now 5 s; a wait above 300 s is not believed.
- P3 a Cancel pressed during the last reads was called a timeout: the marker is read at every read.
- P3 the "ended" record write was unchecked: logged, test added (the next Pay reports the same end, never a second payment).
- P3 FAILED with a CANCELLED_BY_* reason after our timeout cancel: named like CANCELLED.
- P3 wording (help "about two minutes for most", "You can use it"): corrected.
- Tests added for: Pay again while the old request is open or unreadable, a wait of exactly 60 s.
