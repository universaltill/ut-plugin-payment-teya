# Review: Teya plugin 0.3.0 on the cloud relay (ut-plugin-payment-teya)

Date: 2026-12-17. Reviewer: independent review agent (Opus 5.5, not the author).
Scope: uncommitted work on `feat/teya-plugin-next` (`git diff HEAD` plus untracked `src/pairview*.go`, `docs/connect-descriptor.md`, `scripts/`):
manifest 0.3.0 (`connect` descriptor, relay ops, `countries: ["GB"]`), `broker.go` (relay envelope + answer mapping),
`authorize.go`, `refund.go`, `readers.go`, `pairview.go`; old `pairing.go` removed.
Task: owner order "finish and deploy Teya" (ADR-0261, draft ADR-0265/0266).

## Findings

| # | Severity | Where | Failure scenario | Status |
|---|---|---|---|---|
| P1 | High (must fix before go-live, with till T1) | `src/authorize.go:263-298`, `:300-334`; till `paybroker.Timeout` = 15 s | The 17 s `hardDeadline` is checked only inside the follow loop. `startRequest` repeats a lost start with no time check, and each relay call may take up to 15 s on the till side: start (15 s) + repeat (15 s) already reaches the till's 30 s gate kill, and the cancel call after `pollBudget` is also unbudgeted. When the gate kills the handler, core records the leg DECLINED (till finding T1) while the payment request may be live on the Teya machine: the customer can still tap and pay for a sale the till shows as declined. Fix (plugin side): check elapsed before every call (no start repeat, no cancel, no status read when the remaining budget is below one call), and return `outcome_unknown` instead. Core must also treat the kill as unknown (T1). | **fixed 2026-12-17**: `canCall()` (elapsed + 15 s call cap <= 29 s) is checked before the start, the start repeat, the cancel and every status read; no time = `outcome_unknown`. Tests `TestLostStartIsNotRepeatedWithoutTimeForAWholeCall`, `TestNoRelayCallIsMadeWithoutTimeForAWholeCall`. Refund repeats (PENDING, up to 5 x 2 s) are not time-checked: a gate kill there is now unknown on the till side (T1). |
| P2 | Medium | `src/broker.go:87-90` (`rc < 0` -> ok=false) | Host code -2 means core refused BEFORE sending (no refund dispatch, foreign provider, multi-leg refund that core did not bind). The plugin reads every rc < 0 as "no answer" and returns `outcome_unknown`, so an accepted refusal (multi-leg relay refund, refund with no single original payment) is recorded as "refund may have happened" (LegUnknown) and needs a manager to settle it, instead of a clean decline. Fix: treat -2 and -4 as "nothing sent" (a decline such as `refund_denied` / `provider_unavailable`); keep -3 and empty answers as unknown. | **fixed 2026-12-17**: host codes -2 and -4 are a clean refusal (`not_configured`), -3 and empty answers stay unknown; core also answers `no_dispatch`, mapped to `refund_denied`. Tests `TestHostRefusalCodesAreNothingSentNotUnknown`, `TestCoreNoDispatchAnswerIsACleanRefundRefusal`. |
| P3 | Low | `src/authorize.go:194-209` (`paid`) | A SUCCESSFUL status without `requested_amount` (AmountMinor 0) is approved with no amount check, and a captured amount ABOVE the sale is approved for the sale amount. The cloud's authorize binding fixes the amount at creation, so this is defence in depth only. Refuse to approve when the amount is missing or differs. | open (card). Not changed: Teya documentation does not state that `requested_amount` is always present on a SUCCESSFUL payment (nothing in this repo or the ADRs says so), so approving only with an amount could decline a paid sale. |
| P4 | Low | `src/authorize.go:136-149` (`maxAttempts = 8`) | The attempt list keeps 8 events. If a 9th event evicts an event whose seq was bumped (an earlier request FAILED, seq 1 in progress), a re-tap restarts at seq 0, whose key replays the FAILED request and declines while seq 1 may still be live on the machine. Rare (needs 8 other sales between the two taps). | open (card) |
| P5 | Info | `refund.go` | Every leg is validated before any call (refs, amounts, sum equals the refund, at most 16 legs); one idempotency key per event + leg + amount, the same request repeated while PENDING; lost reply = `outcome_unknown`; partial = `refund_partial`. Correct. | ok |
| P6 | Info | `broker.go:107-119, 186-215` | Relay code mapping matches the cloud: `provider_unavailable` (502, may have reached Teya) -> offline -> unknown; `token_unavailable` / `rate_limited` / `invalid_request` -> nothing sent; 5xx / 408 / 409 on refund -> unknown; 404 on refund -> not refundable. A start answer lost twice is unknown, never a decline. | ok |

Provider-neutrality: all Teya protocol (paths, body names, status words, reader-id encoding) lives here and in the manifest's `connect` block; core and cloud see only relay op names and JSON pointers. No secret in the manifest (partner secret named only). Logs: fixed text plus `maskRef` and amounts; the pairing code and ids are never logged.

## What I ran

- `go vet ./...` and `go test ./...` in `src` - ok.
- `GOOS=wasip1 GOARCH=wasm go build .` - ok.
- Read broker.go, authorize.go, refund.go and the manifest against the cloud relay (`internal/providerconnect/relay.go`) and the till relay (`internal/paybroker/relay.go`).

## Verdict

Good mapping and fail-safe refund logic. Not ready for live money until P1 is fixed together with the till's T1 (a slow network can turn a live payment into a displayed decline). P2 should land in the same release.

## Deferred items

P3, P4 (cards). Teya decline-reason words are still `[U]` (anything unmapped is `card_declined` only when Teya said FAILED, which is correct). Tell Teya about each flow before live (certification scope), per CLAUDE.md.

Pre-flight: review record updated; manifest `connect` block = descriptor data mirrored by the cloud engine (first-party only, review gate); locales `en.json` only (en-US declared); README/CLAUDE.md updated in the diff; no help topic in this repo (till `web/help/en/card-readers.md` is generic and does not yet describe the 6-digit pairing steps: deferred to the till help topic).
