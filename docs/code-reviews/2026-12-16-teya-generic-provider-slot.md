# Review: Teya plugin v0.3.0, generic provider slot, 2026-12-16

Author Sonnet 5.5, local debug mode, branch feat/teya-plugin-next, not pushed. Independent review: NOT yet run (the orchestrator loads Skill(reviewer) and picks a different-model reviewer before any commit; the skill_gate hook reads the parent transcript).

## What changed
- Owner rule 2026-12-16: no provider code in core, one generic provider protocol. The till-side `payment.teya.pairing` hook (0.2.0, our invention, no op in the core contract) is REMOVED and replaced by a page entry in slot `payments.providers` (`src/pairview.go`, `pairview_host.go`).
- The card draws: not paired, pairing (code in a stat tile, "N minutes left" from 16 locale keys, Cancel), paired (terminal masked, Unpair), lost, error, offline. Start and Unpair are `approve:"manager"`; status uses `refresh` (3 s pairing, 10 s offline, 30 s paired). All cloud work is `payment_connect("teya", start|status|cancel|disconnect, json)`; no `confirm`.
- Manifest 0.3.0: min_pos 0.43.0, permissions `ui:page`, `ui:slot:payments.providers`, hooks `ui.view.ask/ui.action.ask`, entry `config.connect.source_setting`, setting `credential_source` (no `legacy_key`: the contract has app|key|none and Teya has no typed key), draft `connect` block (`docs/connect-descriptor.md`).
- Old hook tests ported: lost reply never ends a pairing, definite errors end it, bad/malformed code refused, credentials dropped (canary), no code/id in logs, rate limit says wait, expiry fallback and clamp, double start. Fake POSLink now answers Teya's documented `user_code`/`expires_at`; the fake broker lost its pairing ops (payment ops unchanged).
- Lessons from the Stripe card: status line first in every state (`TestStatusLineIsFirstInEveryState`), no heading and no document title (the validator rejects both).

## ASSUMED (not proven)
- The engine forwards `user_code` and `expires_at|expires_in` in the `start` answer (core's contract lists only `flow_id`, `install_url`; design card 6 adds `user_code`).
- `status` carries `terminal_id` or `account_suffix`, and the state words waiting/connected/expired/cancelled/failed.
- Core writes `credential_source=app` when a pairing is connected (contract: so for `connected`).
- The `connect` descriptor key names (closed vocabulary not written yet), `transport:"sse"`, `revoke:"none"`, the test-environment hosts, Key Vault names derived from `client-id`/`client-secret`.

## Self-review findings (author, before the independent one)
| Severity | Finding | Result |
|---|---|---|
| high | A code redeemed in the last second must win over the clock (cancelling would drop a live pairing) | Fixed: status is asked before the expiry check; test `PairedAtTheLastSecondIsAdoptedNotExpired` |
| medium | A second tap on Start would burn one of 5 hourly starts and orphan a code | Fixed: an open flow ignores Start; test |
| medium | A start answer with a bad code could leave a pairing at Teya | Fixed: cancel the flow, never echo the code; test |
| low | Countdown must round up and never show an expired code | Tests pin 10..1 and "less than a minute" |

## Verification
go vet (host + wasip1), `go test -race ./...`, scripts/build.sh, validate.sh, guard-plugin-i18n.sh, package.sh, dev-bundle.sh: green. No secret, serial or TID anywhere (fixtures use `term_test_1`, `eEGSLWR4` is Teya's documented example id). Pre-flight: manifest, en.json, README, CLAUDE.md, docs updated; help topic stays ut-docs#8268; no certification claim. No push, no network, no real Teya call.

## Blocked
Cloud `pairing_code` engine (501 today) and `connect` validator; core `user_code` in the start answer; Teya staging, pairing application and mock app (#8270); IaC Key Vault secrets.
