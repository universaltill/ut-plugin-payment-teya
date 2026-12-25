# ut-plugin-payment-teya

Teya card machines (Go, Lite, Pro) as a Universal Till payment method, through Teya's POSLink API.

- **No secret on the till.** The plugin holds no Teya credential, has one setting only (`credential_source`, written by core) and makes no HTTP call of its own. Every payment call is `payment_provider_call("teya", op)` to the Universal Till cloud broker, which pairs the machine (six-digit code entered on the machine), keeps the credentials sealed and talks to POSLink. Design: ADR-0261 (ut-docs).
- **Test and live follow the shop's mode** in the cloud (ADR-0204); there is no environment setting.
- **Hooks:** `payment.teya.authorize` (blocking), `.requested`, `.refund`, `.status` (read-only: what happened to a payment), `.readers` (`list` and `state`; the core Card readers page owns the readers, there is no reader-ID setting), and `ui.view.ask` / `ui.action.ask` for the pairing card.
- **Pairing card (0.3.0, generic provider slot).** A page entry in `payments.providers` (Settings, Payments, Card readers) draws: not paired, pairing (the six-digit code big, "N minutes left", Cancel), paired (terminal id masked, Unpair) and error/offline. Pairing and unpairing are `approve:"manager"`; status is `refresh`. Everything goes through core's `payment_connect("teya", op, json)` with the generic ops `start`, `status`, `cancel`, `disconnect` (no `confirm`: the code is typed on the shop's own machine). No Teya code is in the till core: the signed manifest carries a `connect` descriptor (flow `pairing_code`, draft, see `docs/connect-descriptor.md`) that the cloud ingests. The old `payment.teya.pairing` hook is removed, the card replaces it. The Stripe plugin is the reference implementation.
- **Unknown outcome is never a decline.** A lost reply or a timeout becomes `outcome_unknown` (the till shows "check payment"); a retry for the same sale settles the same payment request. From 0.4.4 a later refusal (rate limit, no token, a reused key) never turns an unanswered payment or refund into "declined": the payment is looked up by our own reference, and a refund is recorded before it is sent and is called declined only when no part of it can have reached Teya. Amounts in HUF are refused.
- **Receipts** print from the till (Teya Go and Lite have no printer). No card data is ever seen.
- **Not certified.** Nothing in this repo, the listing or the till claims Teya certification until Teya confirms it in writing.

Status: built and tested against an in-repo fake POSLink server (`src/fakeposlink_test.go`), not yet against Teya. Everything unverified is marked `[U]` in ADR-0261. It stays dark until the cloud's provider engine implements the `pairing_code` flow (today it answers `not_supported`), a Teya partner pairing application and staging exist (see `docs/connect-descriptor.md`).

Build: `scripts/build.sh`. Test: `go test ./...`. Gate: `scripts/validate.sh`, `scripts/guard-plugin-i18n.sh`, `scripts/package.sh`.
