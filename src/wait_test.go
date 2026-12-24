package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// The till tells the plugin how long this authorize call may run
// (payload authorize_wait_seconds, from the entry's own manifest value). The
// customer may need a tip screen, a PIN and time to find the card.

func (r *rig) payWait(event string, amount int64, wait time.Duration) (outcome, time.Duration) {
	r.b.bindAuthorize(amount, "GBP")
	t0 := r.clk.now()
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: t0,
		req: request{Event: event, Reader: termRef, Amount: amount, Currency: "GBP", Wait: wait}}
	o := c.run()
	return o, r.clk.now().Sub(t0)
}

func TestWaitsWhileTheCustomerIsStillOnTheMachine(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 100 * time.Second // tip screen, then the card: far beyond the old 12 s
	o, _ := r.payWait("w1", 500, 165*time.Second)
	if !o.approved {
		t.Fatalf("a payment still in progress on the machine must be waited for, got %+v", o)
	}
	if contains(r.b.log, opPaymentCancel) {
		t.Fatal("no cancel may be sent while the wait is not over")
	}
}

func TestLongWaitEndsWithACancelAndItsOwnTimeoutCode(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.cancelWins = 0, true // nobody pays; the machine honours our cancel
	o, ran := r.payWait("w2", 500, 165*time.Second)
	if o.approved || o.reason != declineTimeout {
		t.Fatalf("want reader_timeout, got %+v", o)
	}
	if ran < 2*time.Minute || ran >= 165*time.Second {
		t.Fatalf("must wait about 2 minutes and answer before the till's deadline, ran %v", ran)
	}
}

func TestLongWaitStillPendingAtTheEndIsUnknownBeforeTheDeadline(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0 // the machine never honours the cancel: CANCELLING for ever
	o, ran := r.payWait("w3", 500, 165*time.Second)
	if o.approved || o.reason != declineUnknown {
		t.Fatalf("no final status is unknown, never a guessed decline, got %+v", o)
	}
	if ran >= 165*time.Second {
		t.Fatalf("must answer before the till stops the call, ran %v", ran)
	}
}

func TestCancelledOnTheMachineIsCancelledNotDeclined(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.outcome, r.f.reason = 20*time.Second, "CANCELLED", "CANCELLED_BY_USER"
	o, _ := r.payWait("w4", 500, 165*time.Second)
	if o.approved || o.reason != declineCancelled {
		t.Fatalf("a cancel on the machine is 'cancelled', got %+v", o)
	}
}

func TestCancelledByTheCustomerAfterOurTimeoutCancelIsStillCancelled(t *testing.T) {
	if got := cancelledCode("CANCELLED_BY_USER", false, true); got != declineCancelled {
		t.Fatalf("Teya says the user cancelled: want cancelled, got %s", got)
	}
	if got := cancelledCode("CANCELLED_BY_EPOS", false, true); got != declineTimeout {
		t.Fatalf("our own timeout cancel: want reader_timeout, got %s", got)
	}
	if got := cancelledCode("CANCELLED_BY_EPOS", true, true); got != declineCancelled {
		t.Fatalf("the cashier's cancel: want cancelled, got %s", got)
	}
	if got := cancelledCode("", false, false); got != declineCancelled {
		t.Fatalf("ended cancelled before we asked for anything: want cancelled, got %s", got)
	}
}

func TestLongWaitUnreadableStatusIsUnknownNeverTimeout(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	fl := &flakyStatus{fakeBroker: r.b, failFirst: 1 << 30}
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: fl, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "w5", Reader: termRef, Amount: 500, Currency: "GBP", Wait: 165 * time.Second}}
	if o := c.run(); o.approved || o.reason != declineUnknown {
		t.Fatalf("a status that cannot be read is unknown, got %+v", o)
	}
}

// "Tap Pay again to settle it": the same event after an unknown answer reads
// the OLD request. One that ended without a payment is reported (the till
// unlocks); it never puts a fresh prompt on the machine by itself.
func TestPayAgainAfterUnknownSettlesTheOldRequestAndStartsNoNewOne(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	if o := r.pay("w6", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: want unknown, got %+v", o)
	}
	r.f.cancelWins = true // meanwhile the machine ended the request: nothing was charged
	o := r.pay("w6", termRef, 500, "GBP")
	if o.approved || o.reason != declineTimeout {
		t.Fatalf("the ended old request must be reported, got %+v", o)
	}
	if len(r.f.reqs) != 1 {
		t.Fatalf("settling must not start a new payment on the machine, got %d requests", len(r.f.reqs))
	}
	// The cashier now pays again on purpose: that is a new request.
	r.f.tapAfter = 2 * time.Second
	if o := r.pay("w6", termRef, 500, "GBP"); !o.approved || len(r.f.reqs) != 2 {
		t.Fatalf("after the reported end a new try is a new request, got %+v with %d", o, len(r.f.reqs))
	}
}

func TestBudgetLegacyAndDeclared(t *testing.T) {
	if b := budgetFor(0); b.poll != 12*time.Second || b.hard != 17*time.Second || b.gate != 29*time.Second {
		t.Fatalf("a till that sends no wait keeps the 30 s budget, got %+v", b)
	}
	b := budgetFor(165 * time.Second)
	if b.poll != 2*time.Minute || b.hard <= b.poll || b.gate <= b.hard || b.gate >= 165*time.Second {
		t.Fatalf("declared wait 165 s: poll 2 min, then cancel and read inside the deadline, got %+v", b)
	}
	if b.gate-b.hard < relayCallMax {
		t.Fatalf("the last read must fit before the deadline, got %+v", b)
	}
}

func TestPayloadWaitIsReadAndManifestDeclaresIt(t *testing.T) {
	ev := parseEvent([]byte(`{"id":"e","type":"payment.teya.authorize","payload":{"amount":100,"authorize_wait_seconds":165}}`))
	if ev.Payload.WaitSeconds != 165 {
		t.Fatalf("authorize_wait_seconds not read: %+v", ev.Payload)
	}
	raw, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Entries []struct {
			Type, Key string
			Config    map[string]any
		}
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, e := range m.Entries {
		if e.Type == "payment" && e.Key == "teya" {
			// 285 s = the longest wait a shop can choose on the till (4 minutes
			// for the customer + 45 s to cancel and read the result). The till
			// never gives more than the entry declares.
			if e.Config["authorize_wait_seconds"] != float64(285) {
				t.Fatalf("the payment entry must declare authorize_wait_seconds 285, got %v", e.Config["authorize_wait_seconds"])
			}
			return
		}
	}
	t.Fatal("no teya payment entry")
}

func TestListedMachineSaysItsStateIsNotReported(t *testing.T) {
	r := newRig(t)
	rs := readerStates(r.b, []string{termRef})
	if len(rs) != 1 || rs[0].State != "unknown" || rs[0].Reason != reasonNotReported {
		t.Fatalf("a listed machine: unknown with reason %s (never a guessed ready), got %+v", reasonNotReported, rs)
	}
	r.b.down = true
	rs = readerStates(r.b, []string{termRef})
	if rs[0].Reason == reasonNotReported {
		t.Fatalf("a failed check is not 'not reported', got %+v", rs)
	}
}

// Every status_reason the spec lists for a payment request
// (poslink-openapi.yaml, RetrievePaymentRequestResponse.status_reason) ends in
// a code the till has its own text for. FAILED is Teya's word: nothing charged.
func TestEveryDocumentedFailedReasonHasItsCode(t *testing.T) {
	cases := map[string]string{
		"DECLINED_ONLINE":                 declineCardDeclined,
		"DECLINED_OFFLINE":                declineCardDeclined,
		"TIMEOUT":                         declineTimeout,
		"EXPIRED":                         declineTimeout,
		"NOTIFICATION_EXPIRED":            declineTimeout,
		"TERMINAL_UNREACHABLE":            declineOffline,
		"SUPERSEDED_BY_NEW_TRANSACTION":   declineBusy,
		"TRANSACTION_ALREADY_IN_PROGRESS": declineBusy,
		"UNSUPPORTED_CURRENCY":            declineCurrency,
		"CANCELLED_BY_USER":               declineCancelled,
		"CANCELLED_BY_EPOS":               declineCancelled,
		"CONNECTION_ERROR":                declineFailed,
		"COMM_TIMEOUT":                    declineFailed,
		"CARD_PROCESSING_ERROR":           declineFailed,
		"UNKNOWN":                         declineFailed,
		"FEATURE_NOT_ACTIVATED_UNREFERENCED_REFUNDS": declineFailed,
		"":                       declineFailed,
		"a word not in the spec": declineFailed,
	}
	for reason, want := range cases {
		r := newRig(t)
		r.f.outcome, r.f.reason = "FAILED", reason
		o, _ := r.payWait("e-"+reason, 500, 165*time.Second)
		if o.approved || o.reason != want {
			t.Errorf("FAILED %q: want %s, got %+v", reason, want, o)
		}
		if o.reason == declineUnknown {
			t.Errorf("FAILED %q must never be unknown", reason)
		}
	}
	if declineBusy != "reader_busy" || declineAuthFailed != "auth_failed" || declineOffline != "reader_offline" {
		t.Fatal("codes the till has a text for must keep the till's own words")
	}
}

// ---- review findings (2026-12-24) ----

// The plugin's clock starts after the till's (slot wait, module load): a few
// seconds of margin, and never more than the till's own maximum.
func TestBudgetKeepsAMarginAndIsClamped(t *testing.T) {
	b := budgetFor(165 * time.Second)
	if 165*time.Second-b.gate < 5*time.Second {
		t.Fatalf("the gate must leave at least 5 s before the till's deadline, got %+v", b)
	}
	if b.gate-b.hard < relayCallMax {
		t.Fatalf("the last read must fit before the gate, got %+v", b)
	}
	if got, top := budgetFor(600*time.Second), budgetFor(maxDeclaredWait); got != top {
		t.Fatalf("a wait beyond the till's maximum is clamped: got %+v want %+v", got, top)
	}
	e := budgetFor(60 * time.Second)
	if e.poll <= 0 || e.hard <= e.poll || e.gate <= e.hard || e.gate >= 60*time.Second {
		t.Fatalf("a wait of exactly 60 s needs a valid plan, got %+v", e)
	}
	if l := budgetFor(59 * time.Second); l.poll != pollBudget {
		t.Fatalf("below 60 s the old plan is kept, got %+v", l)
	}
}

// Teya may end a request FAILED with a CANCELLED_BY_* reason. After our own
// cancel at the end of the wait that is the timeout, not "cancelled".
func TestFailedWithACancelReasonFollowsWhoCancelled(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.outcome, r.f.reason = 130*time.Second, "FAILED", "CANCELLED_BY_EPOS"
	if o, _ := r.payWait("f1", 500, 165*time.Second); o.reason != declineTimeout {
		t.Fatalf("our timeout cancel that ended FAILED: want reader_timeout, got %+v", o)
	}
	r = newRig(t)
	r.f.tapAfter, r.f.outcome, r.f.reason = 20*time.Second, "FAILED", "CANCELLED_BY_USER"
	if o, _ := r.payWait("f2", 500, 165*time.Second); o.reason != declineCancelled {
		t.Fatalf("cancelled on the machine while we waited: want cancelled, got %+v", o)
	}
}

// lateCancelKV shows the cashier's Cancel marker only from a given moment.
type lateCancelKV struct {
	*memKV
	clk   *fakeClock
	from  time.Time
	event string
}

func (k *lateCancelKV) get(key string) string {
	if key == cancelKey && !k.clk.now().Before(k.from) {
		return k.event
	}
	return k.memKV.get(key)
}

// A Cancel the cashier presses after the wait is over, while the plugin still
// reads the result, is the cashier's cancel and not a timeout.
func TestCashierCancelDuringTheLastReadsIsCancelled(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.outcome, r.f.reason = 130*time.Second, "CANCELLED", "CANCELLED_BY_EPOS"
	r.b.bindAuthorize(500, "GBP")
	t0 := r.clk.now()
	kv := &lateCancelKV{memKV: r.kv, clk: r.clk, from: t0.Add(125 * time.Second), event: "c1"}
	c := &charger{b: r.b, clk: r.clk, kv: kv, start: t0,
		req: request{Event: "c1", Reader: termRef, Amount: 500, Currency: "GBP", Wait: 165 * time.Second}}
	if o := c.run(); o.reason != declineCancelled {
		t.Fatalf("want cancelled, got %+v", o)
	}
}

// Pay again while the old request is still open on the machine follows THAT
// request; a status that cannot be read stays unknown. Neither starts a second
// payment.
func TestPayAgainWhileTheOldRequestIsOpenStartsNoNewOne(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	if o := r.pay("p1", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: want unknown, got %+v", o)
	}
	if o := r.pay("p1", termRef, 500, "GBP"); o.reason != declineUnknown || len(r.f.reqs) != 1 {
		t.Fatalf("still open: want unknown and one request, got %+v with %d", o, len(r.f.reqs))
	}
	fl := &flakyStatus{fakeBroker: r.b, failFirst: 1 << 30}
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: fl, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "p1", Reader: termRef, Amount: 500, Currency: "GBP"}}
	if o := c.run(); o.reason != declineUnknown || len(r.f.reqs) != 1 {
		t.Fatalf("unreadable: want unknown and one request, got %+v with %d", o, len(r.f.reqs))
	}
}

// The "ended" record could not be stored: the end is still reported, and the
// next Pay reports the same old end again (never a silent second payment).
func TestEndedRecordRefusedStillReportsAndNeverStartsASecondPayment(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.outcome, r.f.reason = 2*time.Second, "FAILED", "DECLINED_ONLINE"
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: &refuseDoneKV{memKV: r.kv}, start: r.clk.now(),
		req: request{Event: "s1", Reader: termRef, Amount: 500, Currency: "GBP"}}
	if o := c.run(); o.reason != declineCardDeclined {
		t.Fatalf("want card_declined, got %+v", o)
	}
	if o := r.pay("s1", termRef, 500, "GBP"); o.reason != declineCardDeclined || len(r.f.reqs) != 1 {
		t.Fatalf("the old end is reported again, got %+v with %d requests", o, len(r.f.reqs))
	}
	if o := r.pay("s1", termRef, 500, "GBP"); len(r.f.reqs) != 2 {
		t.Fatalf("once the end is stored the next Pay is a new request, got %+v with %d", o, len(r.f.reqs))
	}
}

// refuseDoneKV refuses only the write that marks an attempt as ended.
type refuseDoneKV struct{ *memKV }

func (k *refuseDoneKV) put(key string, v []byte) error {
	if key == attemptsKey && strings.Contains(string(v), `"d":true`) {
		return fmt.Errorf("refused")
	}
	return k.memKV.put(key, v)
}

// The shop chooses 2, 3 or 4 minutes for the customer on the till; the till
// sends 165, 225 or 285 s. Whatever it sends, the customer gets all of those
// minutes, then ONE cancel, and the answer leaves before the till's deadline.
func TestEveryWaitTheTillCanGrantKeepsTheCancelMargin(t *testing.T) {
	for _, c := range []struct {
		wait     time.Duration
		customer time.Duration
	}{
		{165 * time.Second, 2 * time.Minute},
		{225 * time.Second, 3 * time.Minute},
		{285 * time.Second, 4 * time.Minute},
	} {
		b := budgetFor(c.wait)
		if b.poll != c.customer {
			t.Fatalf("wait %v: the customer must get %v, got %v", c.wait, c.customer, b.poll)
		}
		if c.wait-b.poll != 45*time.Second {
			t.Fatalf("wait %v: 45 s must stay for the cancel and its result, got %v", c.wait, c.wait-b.poll)
		}
		if b.hard <= b.poll || b.gate-b.hard < relayCallMax || c.wait-b.gate < 5*time.Second {
			t.Fatalf("wait %v: cancel, last read and the till's deadline must not overlap, got %+v", c.wait, b)
		}

		// Nobody pays and the machine honours our cancel: reader_timeout.
		r := newRig(t)
		r.f.tapAfter, r.f.cancelWins = 0, true
		o, ran := r.payWait(fmt.Sprintf("m-%d", c.wait/time.Second), 500, c.wait)
		if o.approved || o.reason != declineTimeout {
			t.Fatalf("wait %v: want reader_timeout, got %+v", c.wait, o)
		}
		if ran < c.customer || ran >= c.wait {
			t.Fatalf("wait %v: must wait %v and answer before the deadline, ran %v", c.wait, c.customer, ran)
		}

		// The customer pays 10 s before the minutes are over: approved, no cancel sent.
		r = newRig(t)
		r.f.tapAfter = c.customer - 10*time.Second
		if o, _ := r.payWait(fmt.Sprintf("p-%d", c.wait/time.Second), 500, c.wait); !o.approved {
			t.Fatalf("wait %v: a payment inside the customer's minutes must be approved, got %+v", c.wait, o)
		}
		if contains(r.b.log, opPaymentCancel) {
			t.Fatalf("wait %v: no cancel may be sent while the customer still has time", c.wait)
		}

		// The machine never ends the request: unknown, still before the deadline.
		r = newRig(t)
		r.f.tapAfter = 0
		o, ran = r.payWait(fmt.Sprintf("u-%d", c.wait/time.Second), 500, c.wait)
		if o.approved || o.reason != declineUnknown || ran >= c.wait {
			t.Fatalf("wait %v: want unknown before the deadline, got %+v after %v", c.wait, o, ran)
		}
	}
}
