# Review: Teya plugin v0.2.0, pairing hook, 2026-12-15

Author Sonnet 5.5; independent reviewer Opus 5.5 (read-only, mutation on a copy).

## What shipped
`payment.teya.pairing` (`start`, `status`) through broker ops `pairing_start`/`pairing_status`; fake POSLink pairing endpoints; manifest hook, v0.2.0. Local branch only, dark.

## Findings
| Severity | Finding | Result |
|---|---|---|
| high | Only offline/failed/http_5xx counted as a lost reply; timeout, other http_5xx, rate_limited, new codes ended a pairing as failed | Fixed: only a short list of definite codes fails, everything else is unknown; tests added |
| high | Tests never sent a core-style error answer, so removing the lost-reply rule passed | Fixed: tests for 7 codes on start and status |
| medium | Paired with an invalid terminal id returned paired with no reader | Fixed: unknown |
| medium | Unchecked broker code text passed to the till as reason | Fixed by the whitelist |
| low | Log-leak test passes because short ids mask to `***` | Accepted (maskRef convention) |
| low | Core has no pairing op in the contract | Deferred: needs a core card (see temp/teya-plugin-agent-notes.md) |

## Independent review 2 (Opus) and Tester
| Finding | Result |
|---|---|
| The pairing contract, states and the fake's GET poll were called documented; ADR-0261 only names the start call and an events stream; the hook is not in the ADR s3 manifest line | Fixed: "assumed, not documented" in pairing.go, the fake and CLAUDE.md |
| `rate_limited` on start was reported as network trouble | Fixed: definite `failed`/`rate_limited`; test |
| Malformed 2xx: start failed, status unknown | Fixed: both unknown (a pairing may exist, same request id returns it); tests pin it; 600 s expiry fallback pinned |
| Part of the pairing id was logged | Fixed: fixed log text only; test uses an id with a detectable tail |
| Tester's garbage-reply check asserted nothing | Fixed: asserts unknown and no echo of broker text; file staged |

## Verification
go test -race, go vet (host and wasip1), build/validate/i18n guard/package: green. No secret, serial or TID.

Pre-flight: manifest updated; en.json n/a; help topic -> ut-docs#8268; README updated; no certification claim.

Verdict: approve (local, dark).
