package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// startOnMachine creates the payment request the way the authorize call does,
// without following it, so a test can play the cashier's Cancel in between.
func startOnMachine(t *testing.T, r *rig, event string, amount int64) *charger {
	t.Helper()
	r.b.bindAuthorize(amount, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: event, Reader: termRef, Amount: amount, Currency: "GBP"}}
	if _, ok := c.startRequest(0); !ok {
		t.Fatal("start must create the request")
	}
	return c
}

func cancelOutcome(t *testing.T, raw []byte) string {
	t.Helper()
	var o struct {
		Outcome string `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		t.Fatalf("hook answer %q: %v", raw, err)
	}
	return o.Outcome
}

func TestCashierCancelWhileWaitingEndsCancelledNotDeclined(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.cancelWins = 0, true // nobody taps; the machine honours the cancel
	startOnMachine(t, r, "evt-c1", 500)
	got := cancelOutcome(t, cancelAnswer(r.b, r.clk, r.kv, eventPayload{AuthorizeRequestID: "evt-c1"}))
	if got != cancelRequested {
		t.Fatalf("want %s, got %s", cancelRequested, got)
	}
	if !contains(r.b.log, opPaymentCancel) {
		t.Fatal("the PATCH CANCELLING request must be sent")
	}
	// The running authorize call (same event) follows to the final status.
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "evt-c1", Reader: termRef, Amount: 500, Currency: "GBP"}}
	a, _ := findAttempt(r.kv, "evt-c1")
	o := c.follow(a.ID) // the authorize call that is already running follows its own request
	if o.approved || o.reason != declineCancelled {
		t.Fatalf("a cashier cancel is 'cancelled', not a timeout or decline, got %+v", o)
	}
}

func TestCancelAfterTheCustomerPaidIsPaidNotCancelled(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 1 // the tap already happened
	startOnMachine(t, r, "evt-c2", 500)
	r.clk.sleep(2 * time.Second)
	for _, code := range []int{200, 409} { // the spec shows CANNOT_CANCEL_* as a 200 example; 409 is possible too
		r.f.cannotCancelHTTP = code
		got := cancelOutcome(t, cancelAnswer(r.b, r.clk, r.kv, eventPayload{AuthorizeRequestID: "evt-c2"}))
		if got != cancelAlreadyPaid {
			t.Fatalf("http %d: want %s, got %s", code, cancelAlreadyPaid, got)
		}
	}
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "evt-c2", Reader: termRef, Amount: 500, Currency: "GBP"}}
	if o := c.run(); !o.approved {
		t.Fatalf("paid wins over a late cancel, got %+v", o)
	}
}

func TestCancelRaceTapLandsDuringCancellingStillPaid(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 3 * time.Second // the tap lands after our PATCH
	startOnMachine(t, r, "evt-c3", 500)
	if got := cancelOutcome(t, cancelAnswer(r.b, r.clk, r.kv, eventPayload{AuthorizeRequestID: "evt-c3"})); got != cancelRequested {
		t.Fatalf("want %s, got %s", cancelRequested, got)
	}
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "evt-c3", Reader: termRef, Amount: 500, Currency: "GBP"}}
	if o := c.run(); !o.approved {
		t.Fatalf("SUCCESSFUL over CANCELLING is paid, got %+v", o)
	}
}

func TestCancelNeverGuessesADeclineWhenTheAnswerIsLost(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	startOnMachine(t, r, "evt-c4", 500)
	r.b.down = true // the broker is unreachable: no cancel, no status
	if got := cancelOutcome(t, cancelAnswer(r.b, r.clk, r.kv, eventPayload{AuthorizeRequestID: "evt-c4"})); got != cancelQueued {
		t.Fatalf("want %s, got %s", cancelQueued, got)
	}
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "evt-c4", Reader: termRef, Amount: 500, Currency: "GBP"}}
	if o := c.run(); o.approved || o.reason != declineUnknown {
		t.Fatalf("no answer is outcome_unknown, never a decline, got %+v", o)
	}
}

func TestCancelBeforeTheRequestExistsIsPickedUpByTheStart(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.cancelWins = 0, true
	// The cashier's Cancel arrives first: no attempt yet.
	if got := cancelOutcome(t, cancelAnswer(r.b, r.clk, r.kv, eventPayload{AuthorizeRequestID: "evt-c5"})); got != cancelNothing {
		t.Fatalf("want %s, got %s", cancelNothing, got)
	}
	if contains(r.b.log, opPaymentCancel) {
		t.Fatal("nothing exists to cancel yet: nothing sent")
	}
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "evt-c5", Reader: termRef, Amount: 500, Currency: "GBP"}}
	o := c.run()
	if o.approved || o.reason != declineCancelled {
		t.Fatalf("the start must honour the earlier cancel, got %+v", o)
	}
}

func TestCancelOfAnotherEventDoesNotTouchThisSale(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 3 * time.Second
	markCancel(r.kv, "some-other-sale")
	if o := r.pay("evt-c6", termRef, 500, "GBP"); !o.approved {
		t.Fatalf("a cancel marker of another sale must not cancel this one, got %+v", o)
	}
}

func TestCancelHookAnswersNoProviderIdsAndLogsNothing(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	startOnMachine(t, r, "evt-c7", 500)
	var logs []string
	logHook = func(m string) { logs = append(logs, m) }
	defer func() { logHook = nil }()
	raw := cancelAnswer(r.b, r.clk, r.kv, eventPayload{AuthorizeRequestID: "evt-c7"})
	if strings.Contains(string(raw), "pr_") || strings.Contains(strings.Join(logs, "|"), "pr_") {
		t.Fatalf("a Teya id leaked: %s %v", raw, logs)
	}
}

func TestCannotCancelCodesMapToAlreadyFinal(t *testing.T) {
	for _, st := range []int{200, 400, 409, 422} {
		raw := fromRelay(opPaymentCancel, st, json.RawMessage(`{"code":"CANNOT_CANCEL_SUCCESSFUL_PAYMENT_REQUEST"}`))
		if errCode(raw) != "already_final" {
			t.Fatalf("http %d: got %s", st, raw)
		}
	}
}

func TestCancelHookIsInTheManifest(t *testing.T) {
	raw, err := os.ReadFile("../manifest.json")
	if err != nil || !strings.Contains(string(raw), `"payment.teya.cancel"`) {
		t.Fatalf("manifest must subscribe payment.teya.cancel: %v", err)
	}
}

// The till re-sends the same event id when the cashier taps Pay again after a
// Cancel. The old Cancel must not cancel the second try (found on the real
// Teya sandbox, 2026-12-18).
func TestCancelOfTheFirstTryDoesNotCancelTheRetryOfTheSameSale(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.cancelWins = 0, true
	startOnMachine(t, r, "evt-c9", 500)
	if got := cancelOutcome(t, cancelAnswer(r.b, r.clk, r.kv, eventPayload{AuthorizeRequestID: "evt-c9"})); got != cancelRequested {
		t.Fatalf("want %s, got %s", cancelRequested, got)
	}
	first := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "evt-c9", Reader: termRef, Amount: 500, Currency: "GBP"}}
	a, _ := findAttempt(r.kv, "evt-c9")
	if o := first.follow(a.ID); o.approved || o.reason != declineCancelled {
		t.Fatalf("first try must end cancelled, got %+v", o)
	}
	// The cashier taps Pay again; this time the customer pays.
	r.f.cancelWins = false
	r.f.tapAfter = 1 * time.Second
	cancels := 0
	for _, l := range r.b.log {
		if l == opPaymentCancel {
			cancels++
		}
	}
	retry := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "evt-c9", Reader: termRef, Amount: 500, Currency: "GBP"}}
	o := retry.run()
	after := 0
	for _, l := range r.b.log {
		if l == opPaymentCancel {
			after++
		}
	}
	if !o.approved || after != cancels {
		t.Fatalf("the retry must be paid with no cancel sent, got %+v cancels %d -> %d", o, cancels, after)
	}
}
