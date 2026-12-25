# Review record: Teya follows the manager's choice about an unknown refund (v0.4.8)

**Independent review: pending.** Findings H1 and M1 of the review of ut-docs PR 8818. Contract: ut-docs `reference/payment-provider-contract.md` at `39506191c`: "Only a plugin whose provider has no way to look up a refund follows the manager's choice without this check; it says so in its documentation."

**No behaviour changes.** Documentation, one test and the version. Nothing in the payment or refund flow that a certification would look at was touched. Teya was not asked anything.

- `README.md` (it is in the bundle): says that nothing checks the choice, and warns that a wrong *Not refunded* pays twice.
- `src/closedrefund_test.go`: pins that a new refund is sent under its own key for every decision and is never answered from the older one. It passes on v0.4.7 too, so there is no red run.

## Risks for the reviewer

1. **A wrong *Not refunded*, or "Mark as handled" on till v0.45.1, pays twice**, for the same and for another amount: 5.00 made, then 5.00: 10.00 paid. Teya's own limit (not more than the payment took) is the only stop, and that limit is not proven here.
2. That there is no read call is from the operations this plugin and the cloud use and from the review; whether Teya has another one is not verified. If it does, the check has to be built.
3. The warning is in the README only. A till that shows the choice must warn there (ut-docs contract, "State on 2026-12-25").

Tested only against the in-repo fake. Merging to `main` tags v0.4.8 and publishes it by itself.
