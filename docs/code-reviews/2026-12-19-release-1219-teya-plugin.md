# Review: release-1219-teya-plugin

Date: 2026-12-19. Reviewer: combined release reviewer (not the author). Scope: diff of this branch against origin/main, read only; the tests were not run by the reviewer (results green as reported by the author).

Findings for this repo are in the batch review (summary below). Open items before release:

- Tip is inside the amount and bounded (0..amount; 0 for card refund); only a tip entered on the machine is reported back.
- Cancel hook only sets a one-key marker and cancels by the stored attempt id; core decides nothing from it.
- Medium: the connect block needs the new cloud deployed first (older cloud rejects unknown fields).
- Medium (policy): refund_card is an unreferenced refund; keep it out of the manifest until core gates the caller.
