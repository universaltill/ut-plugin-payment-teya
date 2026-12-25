package main

// payment.teya.cancel: the cashier pressed Cancel on the waiting-for-card
// screen. Core raises this event while the authorize call of the SAME sale is
// still running (a second plugin call, the runtime allows several). It only
// REQUESTS the cancel (Teya PATCH status CANCELLING) and says what it found;
// the verdict of the sale stays with the authorize call, which follows the
// request to a final status: SUCCESSFUL over a cancel is paid, CANCELLED is a
// cancelled sale, anything else is outcome_unknown. Never a guessed decline.

import (
	"encoding/json"
	"strings"
)

const cancelKey = "cancelreq" // ONE bounded key: the event id the cashier asked to cancel

// cancelNone replaces the marker when a new request supersedes a cancelled one
// (no event id is "-").
const cancelNone = "-"

// Answers of the cancel hook (the "outcome" field). Core shows nothing from
// them; they exist for the log and for a person reading the till's diagnostics.
const (
	cancelRequested   = "cancel_requested" // Teya took the cancel; the authorize call reports the result
	cancelQueued      = "cancel_queued"    // the request is not created yet (or no answer): the authorize call sends it
	cancelAlreadyPaid = "already_paid"     // the customer had paid: nothing cancelled, the sale completes
	cancelAlreadyOver = "already_ended"    // failed or cancelled already: nothing to do
	cancelNothing     = "nothing_to_cancel"
)

// markCancel records that the cashier asked to cancel this event.
func markCancel(kv kvStore, event string) {
	if event == "" {
		return
	}
	if err := kv.put(cancelKey, []byte(event)); err != nil {
		logf("teya: cancel marker refused: %v", err)
	}
}

// cancelAsked: the cashier asked to cancel exactly this event.
func cancelAsked(kv kvStore, event string) bool {
	return event != "" && kv.get(cancelKey) == event
}

// cancelAnswer runs the hook and returns its stdout JSON.
func cancelAnswer(b brokerAPI, clk clock, kv kvStore, p eventPayload) []byte {
	ev := strings.TrimSpace(p.AuthorizeRequestID)
	out := func(o string) []byte {
		j, _ := json.Marshal(map[string]string{"outcome": o})
		return j
	}
	a, ok := findAttempt(kv, ev)
	if !ok {
		// Not started on this till (or already forgotten): nothing is sent, but
		// a start still in flight will see the marker and cancel itself.
		markCancel(kv, ev)
		return out(cancelNothing)
	}
	markCancel(kv, ev) // set first: the authorize loop sends the cancel too if we cannot
	if _, running := runningNote(kv, clk, ev); a.ID == "" && !running {
		// Its start answer was lost and no authorize is left to send the cancel
		// (New sale): look for the request by our reference.
		c := &charger{b: b, clk: clk, kv: kv, start: clk.now(), seq: a.Seq, req: request{Event: ev, Kind: a.Kind}}
		a.ID, _ = c.findRequest(c.req.merchantRef(a.Seq))
	}
	if a.ID == "" {
		return out(cancelQueued) // created at Teya or not, we do not know its id yet
	}
	raw, ok := call(b, opPaymentStatus, map[string]string{"id": a.ID})
	if !ok || errCode(raw) != "" {
		_, _ = call(b, opPaymentCancel, map[string]string{"id": a.ID}) // best effort
		return out(cancelQueued)
	}
	var s payStatus
	if json.Unmarshal(raw, &s) != nil {
		return out(cancelQueued)
	}
	switch s.Status {
	case stSuccessful:
		return out(cancelAlreadyPaid)
	case stFailed, stCancelled:
		return out(cancelAlreadyOver)
	}
	// NEW, IN_PROGRESS, CANCELLING or a word we do not know: ask. A race with
	// the customer's tap is settled by Teya (CANNOT_CANCEL_*), never by us: read
	// the status again and report what it says.
	craw, cok := call(b, opPaymentCancel, map[string]string{"id": a.ID})
	if cok && errCode(craw) == "already_final" {
		if raw, ok := call(b, opPaymentStatus, map[string]string{"id": a.ID}); ok {
			var s2 payStatus
			if json.Unmarshal(raw, &s2) == nil {
				switch s2.Status {
				case stSuccessful:
					return out(cancelAlreadyPaid)
				case stFailed, stCancelled:
					return out(cancelAlreadyOver)
				}
			}
		}
		return out(cancelQueued)
	}
	if !cok || errCode(craw) != "" {
		return out(cancelQueued) // no proof either way: the authorize call keeps following
	}
	return out(cancelRequested)
}
