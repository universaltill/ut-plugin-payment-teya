# ut-plugin-payment-teya

Teya card machines (Go, Lite, Pro) as a Universal Till payment method, through Teya's POSLink API.

- **No secret on the till.** The plugin holds no Teya credential, has no settings and makes no HTTP call of its own. Every call is `payment_provider_call("teya", op)` to the Universal Till cloud broker, which pairs the machine (six-digit code entered on the machine), keeps the credentials sealed and talks to POSLink. Design: ADR-0261 (ut-docs).
- **Test and live follow the shop's mode** in the cloud (ADR-0204); there is no environment setting.
- **Hooks:** `payment.teya.authorize` (blocking), `.requested`, `.refund`, `.readers` (`list` and `state`; the core Card readers page owns the readers, there is no reader-ID setting), `.pairing` (`start` shows the six-digit code Teya makes, `status` polls until the owner has typed it on the machine; store credentials stay sealed in the cloud and never reach the till; the hook is our own, core has no pairing op in the contract yet).
- **Unknown outcome is never a decline.** A lost reply or a timeout becomes `outcome_unknown` (the till shows "check payment"); a retry for the same sale settles the same payment request.
- **Receipts** print from the till (Teya Go and Lite have no printer). No card data is ever seen.
- **Not certified.** Nothing in this repo, the listing or the till claims Teya certification until Teya confirms it in writing.

Status: built and tested against an in-repo fake POSLink server (`src/fakeposlink_test.go`), not yet against Teya. Everything unverified is marked `[U]` in ADR-0261. It stays dark until the cloud broker (ut-docs#8263) and pairing (#8264) exist.

Build: `scripts/build.sh`. Test: `go test ./...`. Gate: `scripts/validate.sh`, `scripts/guard-plugin-i18n.sh`, `scripts/package.sh`.
