# ut-plugin-payment-teya - notes

WASM (`GOOS=wasip1 GOARCH=wasm`) payment plugin; design ADR-0261 (ut-docs). Broker client only: `net:payment_broker`, no settings, no Teya URL or token (rule: no secret on the till). Untagged logic (`broker.go`, `authorize.go`, `readers.go`, `refund.go`, `pairing.go`, `host.go`) is covered by `go test`; `main.go` (wasip1) only wires host functions.

- Tests run against `src/fakeposlink_test.go`: a loopback fake POSLink following the DOCUMENTED API plus a fake broker that plays the ut-cloud mapping (the contract of ut-docs#8263). It is not a recording of Teya; early status names, decline reason strings and the tip field are `[U]` until staging/mock-app proves them.
- Never a per-plugin reader-ID setting (core Card readers page owns readers, ut-docs#8253). `busy` only while a payment request is in progress (Stripe v1.11.2 rule).
- Never log a Teya message, id or token: `maskRef`/`scrubRefs`. Never put a serial number or TID in a file, fixture or card (fixtures use `term_test_1`).
- Unknown outcome = `outcome_unknown`, never a guessed decline. Refunds validate every leg before any call (ADR-0196).
- Adding a refund or tip flow later needs a new Teya certification: do not add flows casually.
- No certification claim (owner rule). The platform takes no fee.
- Pairing (`pairing.go`, `payment.teya.pairing`): the broker ops' answers, the states and the fake's `GET /pairings/{id}` poll are ASSUMED, NOT DOCUMENTED (ADR-0261 s2 names only the start call and an events stream); the hook is ours and is not in the ADR-0261 s3 manifest line or the payment contract.
