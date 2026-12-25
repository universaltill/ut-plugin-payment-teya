# Review: currency guard (ut-docs#8548, PR 9)

Date: 2026-12-25. Plugin 0.4.6 (PR 9, head f2f7b8b), follow-ups in 0.4.7. Trigger: the till lets a shop
pick any ISO 4217 currency (till PR 3157), including zero-decimal ones, and the plugin sent the till's
code and minor-unit amount straight to Teya, refusing only HUF and an empty code.

## Source

Teya POSLink FAQ "Do you support our currency?" (docs.teya.com, saved records/teya/poslink_faq.html):
EUR, GBP, CZK, HUF, ISK; amounts are whole numbers in the currency's smallest unit. EUR and GBP: 100
subunits (verified). CZK: no unit of its own in the FAQ (unverified, on the 30 Dec call list). HUF: whole
forints in a payment, 1/100 in a refund of that payment (FAQ and openapi `RequestedAmount.amount`).
ISK: no subunit.

## What changed

- One guard, `unsupportedCurrency` (src/host.go): allowed EUR, GBP, CZK; everything else refused. No
  shop view and no new permission: the till derives decimals from the code.
- A NEW sale or card-refund start is refused before an attempt is written or any call
  (`currency_unsupported`: nothing charged, never unknown). Pay again settles an earlier request from
  Teya's real outcome first, whatever its currency.
- A referenced refund goes by the sale's own currency (none: Teya uses the original's); off the list,
  HUF included, refused before any call. The till text (till PR 3161) points to the provider's portal.
- The code is sent trimmed and upper case; the relay mapping refuses an off-list code on payment_start,
  refund_card and refund; tabs and the customer display use the same guard.

## Review findings and what was done

| Finding | Done |
|---|---|
| (a) `view:shop` would need shop approval and block the urgent path | dropped; list only |
| (b) two guards (PR 8's HUF check and the new list) | merged into one, PR 9 rebuilt on PR 8 |
| 1 guard ran before Pay again settled an earlier request | on PR 8's code settle runs first; tests with ISK/HUF/RWF records (paid, failed, lost answer = unknown) |
| 2 referenced refund in a currency other than the shop's current one | allowed for EUR/GBP/CZK, refused for HUF and others; till text points to the portal |
| 3 trim and upper-case when sending | done at every send |
| 4 tabs and customer display | same guard, tests with no call made |
| 5 surviving mutants | each guard removed in turn fails a test; two caller-side trim/upper mutants are equivalent (the relay mapping normalises again) |
| follow-up: unknown start marked clean (authorize.go) | `TestAnUnknownStartIsNeverMarkedClean` (lived before, killed now) |
| follow-up: empty-list condition of readFound (settle.go) | `TestReadFoundNoneOnlyOnTeyasEmptyAnswer` (the `r.Empty`-only mutant lived before, killed now) |

## Checks

`go test -race ./...`, `GOOS=wasip1 GOARCH=wasm go build ./src`, gofmt, `scripts/guard-plugin-i18n.sh`,
`scripts/check-version-bump.sh`. New tests were seen failing before the code (the mutant tests were seen
failing against the mutant). Tested only against the fake: no sandbox run of a refused currency.

## Not verified

CZK's unit at Teya; whether Teya counts ISK with 0 decimals (both on the call's question list). A
pairing answer with `expires_in: 0` (Teya: the code has already expired) is read as "no value" and falls
back to the 10-minute default (src/pairview.go): noted, not changed here.

## 0.4.7: connect block equals the cloud seed

The post-deploy check found the manifest's `connect` block (digest 022a507c..., `expires_at`, 23 relay
ops) different from the cloud's reviewed Teya seed (ut-cloud internal/providerconnect/descriptors/teya.json,
digest 537e63f6..., `expires_in`, 7 ops). The block is now the seed (canonical-equal; pinned by
`TestManifestConnectBlockEqualsTheCloudSeed`, which mirrors descriptor.go `canonical` + `digest`). The 16
ops the seed lacks (refund_card, display_start|update|get|clear, receipt_print|status, config_set,
store_get, tab_create|list|get|update|close|bill|error) belong only to hooks the manifest does not declare;
they moved to `src/testdata/relay-unseeded.json` for the tests. No live path needs them, so the seed is not
widened. `scripts/check_connect.py` knows `pairing.expires_in` (the live cloud parser does).
