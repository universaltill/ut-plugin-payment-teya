# Teya `connect` descriptor (0.3.0)

Owner rule 2026-12-16: no third-party code in core, one generic provider protocol. A provider is added by data: the `connect` block of the signed manifest, which the cloud ingests at approval (flow type `pairing_code`). The block is checked against the cloud's closed vocabulary, `ParseConnect` in `ut-cloud` `pkg/manifest/connect.go` (`DisallowUnknownFields`); the block in `manifest.json` returns zero issues (checked 2026-12-16 on a scratch copy of `pkg/manifest`). A key the parser does not know must not be added.

## Where each value comes from

| Descriptor value | Source | Status |
|---|---|---|
| `pairing.start` `POST /poslink/v1/epos/pairings` on `api_base` `https://api.teya.com`, `auth: partner` | POSLink OpenAPI `createPairing`, auth.md | documented |
| `pairing.pairing_id` `/pairing_id`, `pairing.user_code` `/user_code` | `CreateEposPairingResponse` | documented |
| `pairing.status` `GET /poslink/v1/epos/pairings/{pairing_id}/events` | OpenAPI, Server-Sent Events | documented URL; Teya streams, there is no poll endpoint (see "not in the parser yet") |
| `pairing.state` `/status`, `states` `PAIRED` to `connected`, `EXPIRED` to `expired`, `CANCELLED` to `cancelled` | `EposPairingStatus` | documented values; the mapping words are the engine vocabulary (UNVERIFIED until the engine runs) |
| `pairing.terminal_id` `/terminal_id`, `account_id` `/store_id` | `EposPairingPairedEvent` | documented |
| `pairing.ttl_s` 300 | pairing guide and spec, read 2026-12-24: the start answer has `expires_in` 300 (seconds), no longer `expires_at` | documented; the cloud reads `expires_in` since ut-cloud dde07c4b8 (seed train C) |
| `relay.payment_list` query `merchant_reference` | OpenAPI `GET /poslink/v2/payment-requests`, read 2026-12-24 (exact match) | documented, run only against the fake |
| `scopes` `epos_pairing`, `client_auth` `basic`, `token_url` `https://id.teya.com/oauth/v2/oauth-token`, `call_auth` `per_grant_client_pair` | auth.md "Pairing Flow, Step 1" | documented |
| `environments`: `live` only, `hosts` `id.teya.com`, `api.teya.com` | docs | no `test` environment: no staging host is known, and a test shop (ADR-0204) must never pair against live Teya. A test shop gets `not_configured`. Add `test` only when Teya names a staging host |
| `partner_secrets` `client_secret`, `partner_params` `client_id` | our pairing application (Teya Developer Portal) | NAMES only (match `^[a-z][a-z0-9_]{0,31}$`). Key Vault names follow ADR-0265 (`provider-teya-<env>-client-secret`, plus the `teya-sandbox-client-*` alias); values never in a repo, manifest or till |
| `custody: relay` | design note | decided |

## ADR-0265 fields not in the parser yet

They must stay out of the manifest until `connect.go` knows them:

- `status.transport: sse` (the engine must read a stream),
- `pairing.kind`,
- `one_time_result`: the sealed `client_id`, `client_secret` and `scopes` of the `paired` event (replaces the old `deliver`; sealed in the cloud, never to the till),
- the idempotency header on start,
- `revoke`: Teya has no revoke call for pairing credentials (UNVERIFIED), so unpair only forgets our copy; ask Teya.

Added 2026-12-24 (0.4.4):

- `pairing.expires_in`: a pointer to the code's life in seconds, read by the cloud since dde07c4b8 (`ttl_s` is the fallback). Since 0.4.7 the whole `connect` block equals the cloud's reviewed seed (ut-cloud internal/providerconnect/descriptors/teya.json, digest 537e63f6..., test `src/connectseed_test.go`). The till counts from the cloud's clock after the answer came, so a code can show for the length of that call longer than Teya keeps it.

The two first bullets above are history: the engine reads the stream (`transport: sse`) and stores the one-time credentials today. The `revoke` call exists and was seen in the sandbox (2026-12-19); the live host is not proven.

## Till-side op mapping (core contract `temp/core-provider-slot-build-1215.md`)

| View action | `payment_connect` op | Needs manager PIN | Answer read by the plugin |
|---|---|---|---|
| Pair a machine | `start` `{}` | yes | `flow_id`, `user_code`, `expires_in` (preferred) or `expires_at`: ASSUMED that the engine forwards them |
| refresh poll | `status` `{flow_id}` | no | `state` (`waiting`, `connected`, `expired`, `cancelled`, `failed`), `terminal_id` or `account_suffix` (ASSUMED extra) |
| idle check | `status` `{}` | no | `credential_source` (`app` = paired), `health.failure` |
| Cancel | `cancel` `{flow_id}` | no | `{}` |
| Unpair | `disconnect` `{has_own_key:false}` | yes | `{credential_source}` |

`confirm` is never used (no pending_confirm for this flow). The core contract has no `user_code` in the `start` answer yet (core card, see the review record M3): until it does, core drops the field and the card shows "could not start". `credential_source` has no `legacy_key` value for Teya.

## What blocks it
- Cloud engine `pairing_code` flow (answers 501 `not_supported` today).
- Core: `start` answer carrying `user_code` (M3).
- Teya: a partner pairing application, a staging account and the mock app (ADR-0261, #8270); Key Vault secrets via IaC (#8264 re-scoped).
