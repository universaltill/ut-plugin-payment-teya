# Review: ut-plugin-payment-teya v0.1.0 (first commit), 2026-12-15

Part of ut-docs#7781; design ADR-0261 (Proposed, ut-docs PR #8274). Author: Sonnet 5.5. Independent combined Tester + Reviewer: Opus 5.5 (read-only, probes and mutations on a copy).

## What shipped
Broker-client payment plugin: authorize (start, poll, cancel, unknown outcome), per-leg refunds, readers hook (`list`, `state`), no settings, `net:payment_broker` only. Tests run against a loopback fake POSLink server plus a fake broker that plays the future ut-cloud mapping (ut-docs#8263). Dark: core's broker does not allow Teya yet (ut-docs#8266).

## Findings and triage
| # | Severity | Finding | Result |
|---|---|---|---|
| B1 | blocker | A lost reply (core's `{"error":{"code":"offline"}}`) became a decline: possible double charge. The fake modelled it as a host error. | Fixed: only codes proving nothing started decline; all others `outcome_unknown`; the fake now speaks core's real codes; test added. |
| B2 | blocker | One broker error while polling declined a live request. | Fixed: poll errors are transient; test added. |
| B3 | blocker | Lookup by a per-sale merchant reference could read an older failed request; `not_found` is no proof; the list filter is undocumented. | Fixed: lookup removed; the same start (same Idempotency-Key) is repeated once; merchant reference unique per attempt. |
| B4 | blocker | Core's paybroker refuses all Teya ops, plugin-supplied keys and the readers hook. | Not a plugin defect: recorded in ADR-0261 s1 and card ut-docs#8266 (raised to p2); the plugin stays dark. |
| H1 | high | 30 s gate vs broker call latency. | Mitigated: poll 12 s, no call at or after 17 s, ~4 s per-op broker timeout requested in #8263; residual risk documented. |
| H2 | high | An empty event id gave a constant key that replays an old sale. | Fixed: refused; test added. |
| M | medium | Reader state made one call per reader; a short capture was approved in full; a non-SUCCESSFUL refund became `refund_failed`. | Fixed: one `terminals_list` call; short capture is `outcome_unknown`; unclear refund is `outcome_unknown`. |
| M | medium | Three surviving mutations (single-leg refund cap, unhashed start key, amount mismatch). | Tests added for all three. |
| M | medium | Every `FAILED` declines though Teya's reason list is unknown. | Accepted: Teya states final failure; question 7 to Teya in the ADR. |
| ADR | various | `/epos/register`, .xyz hosts, status names, role rule citation, key rules, tip text, disconnect semantics. | ADR corrected or marked [U]. |

## Extra verification
`go vet` (host and wasip1), `go test -race`, `scripts/build.sh`, `validate.sh`, `guard-plugin-i18n.sh`, `package.sh`, gofmt: green. No secret, token, serial or TID anywhere; refs masked in logs.

Pre-flight: manifest/permissions updated; en.json n/a (no keys, no settings); help topic deferred -> ut-docs#8268; README updated; ADR index updated; till surface deferred -> ut-docs#8266; no certification claim.

Verdict: approve for the first commit (dark). Deferred: #8263 broker, #8264 pairing, #8266 core, #8270 staging run (every [U]).
