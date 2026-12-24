# Review: plugin 0.4.3, waits up to 4 minutes (ut-docs#8740)

Date: 2026-12-24. ut-plugin-payment-teya#6, with universal-till#3122 and ut-cloud#1470. Reviewer: independent,
not the author. Approved, no change asked for in this repo: the entry declares `authorize_wait_seconds: 285` and the
plugin plans by the wait the till grants (165, 225 or 285 s); a till without the setting keeps its own limit.

**Do not merge before the till fixes are released** (universal-till#3122, till v0.45.1): merging tags and
releases 0.4.3. With 0.4.3 on an older till the wait is longer while that till's kiosk reset, auto-lock and
lost-connection check still cut into it.

## Not checked by the reviewer

- A real card machine or the provider sandbox at 3 and 4 minutes. Every long wait so far is a test plugin or a unit test.
- How long the provider keeps its own payment request alive; if it expires before 4 minutes the machine ends the
  payment earlier than the shop chose.
- Two real tills syncing the setting between them.
- The settings card on a phone and in a right-to-left language.
- A plugin update or a till crash during a long wait.
