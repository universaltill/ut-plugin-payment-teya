package main

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Settling what we are not sure about (ut-docs#8548). Two rules: an answer that
// was lost once is never turned into "nothing charged" or "not refunded" by a
// LATER refusal, and a refund is sent under one key until Teya gave a final word.

func oneLeg() []origPayment { return []origPayment{{TransactionRef: "gw_pr_1", Amount: 500}} }

func (r *rig) refund(event string) (string, string) {
	return refundMain(r.b, r.clk, r.kv, refundEv(event, eventPayload{Amount: 500, Currency: "GBP", OriginalPayments: oneLeg()}))
}

// ---- refunds ----

func TestRefundRefusedAfterPendingIsUnknown(t *testing.T) {
	// Every code the relay uses for "refused before anything was sent" is true of
	// the REPEAT only: the first call reached Teya and answered PENDING.
	for _, code := range []string{"rate_limited", "token_unavailable", "needs_reconnect", "binding_mismatch", "op_not_allowed"} {
		r := newRig(t)
		r.f.refundPend = 100
		r.b.refusals = map[string][]string{opRefund: {"", code}}
		if _, why := r.refund("e"); why != declineUnknown {
			t.Errorf("PENDING, then %s: the refund may be running, want outcome_unknown, got %q", code, why)
		}
	}
}

func TestRefundRefusedOnALaterTryIsStillUnknown(t *testing.T) {
	r := newRig(t)
	r.b.lose = opRefund // Teya made the refund, the answer was lost
	if _, why := r.refund("e"); why != declineUnknown {
		t.Fatalf("first try: want outcome_unknown, got %q", why)
	}
	r.b.refusals = map[string][]string{opRefund: {"rate_limited"}}
	if _, why := r.refund("e"); why != declineUnknown {
		t.Fatalf("second try refused by the relay: the first may have gone through, got %q", why)
	}
	id, why := r.refund("e")
	if why != "" || id != "rf_1" || len(r.f.refunds) != 1 {
		t.Fatalf("third try must find the same refund, got %q %q refunds=%d", id, why, len(r.f.refunds))
	}
}

func TestRefundKilledMidCallIsRememberedAsOpen(t *testing.T) {
	r := newRig(t)
	seen := ""
	kb := &hookBroker{fakeBroker: r.b, before: func(op string) {
		if op == opRefund {
			seen = r.refundState("e") // the till may stop the plugin from here on
		}
	}}
	if _, why := refundMain(kb, r.clk, r.kv, refundEv("e", eventPayload{Amount: 500, OriginalPayments: oneLeg()})); why != "" {
		t.Fatal(why)
	}
	if seen != refundOpen {
		t.Fatalf("the refund must be recorded as open BEFORE it is sent, got %q", seen)
	}
	if got := r.refundState("e"); got != refundDone {
		t.Fatalf("a finished refund is marked done, not forgotten: %q", got)
	}
}

// refundState is what the till remembers of a refund ("" = nothing).
func (r *rig) refundState(event string) string {
	h := refundHash(event)
	for _, k := range refundSlotsOf(h) {
		var rec refundRec
		if json.Unmarshal([]byte(r.kv.get(k)), &rec) == nil && rec.Hash == h {
			return rec.State
		}
	}
	return ""
}

// A refund over two card payments (review H1): the first part went through, the
// answer of the second was lost, and then everything is refused.
func TestRefundOverTwoPaymentsIsNeverDeclinedOnceAPartWent(t *testing.T) {
	for _, code := range []string{"rate_limited", "token_unavailable", "needs_reconnect", "op_not_allowed"} {
		r := newRig(t)
		a, b := int64(300), int64(200)
		p := eventPayload{Amount: 500, Currency: "GBP", OriginalPayments: []origPayment{
			{TransactionRef: "gw_pr_1", Amount: 300, RefundAmount: &a}, {TransactionRef: "gw_pr_2", Amount: 300, RefundAmount: &b}}}
		n := 0
		lb := &hookBroker{fakeBroker: r.b, before: func(op string) {
			if n++; n == 2 {
				r.b.lose = opRefund
			}
		}}
		if _, why := refundMain(lb, r.clk, r.kv, refundEv("e", p)); why != declineRefundPart {
			t.Fatalf("setup: want refund_partial, got %q", why)
		}
		if len(r.f.refunds) != 2 {
			t.Fatalf("setup: both parts are at Teya, got %d", len(r.f.refunds))
		}
		r.b.refusals = map[string][]string{opRefund: {code}}
		if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", p)); why != declineUnknown {
			t.Errorf("%s: a decline frees a new key and pays twice, want outcome_unknown, got %q", code, why)
		}
		if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", p)); why != "" || len(r.f.refunds) != 2 {
			t.Errorf("%s: then the same two refunds are found, got %q refunds=%d", code, why, len(r.f.refunds))
		}
	}
}

// The first part went through and the second was cleanly refused in the SAME
// call: the refund as a whole was sent, so it must not be recorded as "clean".
func TestRefundSecondPartRefusedAtOnceStaysMarked(t *testing.T) {
	r := newRig(t)
	a, b := int64(300), int64(200)
	p := eventPayload{Amount: 500, Currency: "GBP", OriginalPayments: []origPayment{
		{TransactionRef: "gw_pr_1", Amount: 300, RefundAmount: &a}, {TransactionRef: "gw_pr_2", Amount: 300, RefundAmount: &b}}}
	r.b.refusals = map[string][]string{opRefund: {"", "rate_limited", "rate_limited"}}
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", p)); why != declineRefundPart {
		t.Fatalf("got %q", why)
	}
	if got := r.refundState("e"); got != refundOpen {
		t.Fatalf("a part was refunded, the record says %q", got)
	}
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", p)); why != declineUnknown {
		t.Fatalf("asked again and refused: want outcome_unknown, got %q", why)
	}
}

// Done, but the till was stopped before it heard: it asks again.
func TestFinishedRefundAskedAgainIsNeverDeclined(t *testing.T) {
	r := newRig(t)
	if _, why := r.refund("e"); why != "" {
		t.Fatal(why)
	}
	r.b.refusals = map[string][]string{opRefund: {"rate_limited"}}
	if _, why := r.refund("e"); why != declineUnknown {
		t.Fatalf("the refund was made: want outcome_unknown, got %q", why)
	}
}

func TestRefundWithAnUnreadableRecordIsNotSent(t *testing.T) {
	r := newRig(t)
	r.b.lose = opRefund
	_, _ = r.refund("e")
	before := len(r.b.log)
	kept := map[string]string{}
	for k, v := range r.kv.m {
		kept[k] = v
	}
	r.kv.broken = true
	if _, why := r.refund("e"); why != declineUnknown || len(r.b.log) != before {
		t.Fatalf("the till cannot see whether it was sent: unknown and no call, got %q", why)
	}
	r.kv.broken = false
	for k, v := range kept {
		if r.kv.m[k] != v {
			t.Fatalf("an unreadable record was overwritten: %s", k)
		}
	}
	// a damaged value is unreadable too
	for k := range r.kv.m {
		r.kv.m[k] = "{not json"
	}
	if _, why := r.refund("e"); why != declineUnknown || len(r.b.log) != before {
		t.Fatalf("damaged record: got %q", why)
	}
}

func TestRefundThatCannotBeRecordedIsNotSent(t *testing.T) {
	r := newRig(t)
	r.kv.refuse = true
	if _, why := r.refund("e"); why != declineRefundNotSent {
		t.Fatalf("want %s, got %q", declineRefundNotSent, why)
	}
	if len(r.f.refunds) != 0 || contains(r.b.log, opRefund) {
		t.Fatal("a refund the till could not record was sent")
	}
}

func TestRefundCleanRefusalStaysARefusal(t *testing.T) {
	r := newRig(t)
	r.b.refusals = map[string][]string{opRefund: {"rate_limited", "rate_limited"}}
	for i := 0; i < 2; i++ { // nothing was ever sent: the second refusal is as clean as the first
		if _, why := r.refund("e"); why != "provider_unavailable" {
			t.Fatalf("try %d: nothing was sent, want provider_unavailable, got %q", i+1, why)
		}
	}
	if _, why := r.refund("e"); why != "" || len(r.f.refunds) != 1 {
		t.Fatalf("then the refund runs once, got %q refunds=%d", why, len(r.f.refunds))
	}
}

func TestRefundFinalFailureClosesTheRecord(t *testing.T) {
	r := newRig(t)
	r.f.refundStatus = "FAILURE"
	if _, why := r.refund("e"); why != declineRefundFailed {
		t.Fatal(why)
	}
	if got := r.refundState("e"); got != refundDone {
		t.Fatalf("Teya said FAILURE: that refund is over, got %q", got)
	}
}

func TestRefundListFullRefusesInsteadOfForgetting(t *testing.T) {
	r := newRig(t)
	fill := func(state string, at time.Time) {
		for _, k := range refundSlotsOf(refundHash("e")) {
			b, _ := json.Marshal(refundRec{Hash: "of-another-refund-" + k, State: state, At: at.Unix()})
			r.kv.m[k] = string(b)
		}
	}
	old := r.clk.now().Add(-refundKeep - time.Hour)
	for _, c := range []struct {
		state string
		at    time.Time
	}{{refundOpen, r.clk.now()}, {refundOpen, old}, {refundDone, r.clk.now()}} {
		fill(c.state, c.at)
		if _, why := r.refund("e"); why != declineRefundNotSent || len(r.b.log) != 0 {
			t.Fatalf("%s: no free place: refuse and send nothing, got %q", c.state, why)
		}
		for _, k := range refundSlotsOf(refundHash("e")) {
			if !strings.Contains(r.kv.m[k], "of-another-refund-") {
				t.Fatal("another refund was forgotten")
			}
		}
	}
	fill(refundDone, old) // finished long ago: its place may be used again
	if _, why := r.refund("e"); why != "" {
		t.Fatalf("got %q", why)
	}
}

func TestTwoRefundsAtOnceKeepBothMarks(t *testing.T) {
	r := newRig(t)
	slot := refundSlotsOf(refundHash("e"))[0]
	other, _ := json.Marshal(refundRec{Hash: "other", State: refundOpen, At: r.clk.now().Unix()})
	r.kv.afterPut = func(k string) { // another refund took the same place at the same moment
		if k == slot {
			r.kv.afterPut = nil
			r.kv.m[slot] = string(other)
		}
	}
	r.b.lose = opRefund
	if _, why := r.refund("e"); why != declineUnknown {
		t.Fatal(why)
	}
	if r.kv.m[slot] != string(other) || r.refundState("e") != refundOpen {
		t.Fatalf("both refunds must stay marked: %q / %q", r.kv.m[slot], r.refundState("e"))
	}
}

func TestRefundRecordsFitTheHostStore(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 5000; i++ {
		for _, k := range refundSlotsOf(refundHash(strconv.Itoa(i))) {
			seen[k] = true
		}
	}
	if len(seen) > refundSlots || refundSlots > 900 { // the host allows 1,024 keys a plugin and has no delete
		t.Fatalf("%d keys", len(seen))
	}
}

// Teya counts whole forints in a payment and 1/100 in a refund: until that is
// built and tested, no amount in HUF is sent at all.
func TestForintIsRefused(t *testing.T) {
	r := newRig(t)
	for _, cur := range []string{"HUF", "huf", " huf "} {
		if o := r.pay("e", termRef, 50000, cur); o.reason != declineCurrency {
			t.Errorf("sale in %q: %+v", cur, o)
		}
		if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", eventPayload{Amount: 500, Currency: cur, OriginalPayments: oneLeg()})); why != declineCurrency {
			t.Errorf("refund in %q: %q", cur, why)
		}
		if _, ok := currency(map[string]any{"currency": cur}); ok {
			t.Errorf("display or tab in %q was let through", cur)
		}
	}
	if len(r.b.log) != 0 {
		t.Fatal("something was sent")
	}
}

// ---- sales ----

func TestStartRefusedAfterALostReplyIsUnknown(t *testing.T) {
	for _, code := range []string{"rate_limited", "token_unavailable", "needs_reconnect"} {
		r := newRig(t)
		r.f.tapAfter = 0
		r.b.lose = opPaymentStart // the request is on the machine, the answer is lost
		r.b.refusals = map[string][]string{opPaymentStart: {"", code}, opPaymentList: {code}}
		if o := r.pay("e", termRef, 500, "GBP"); o.approved || o.reason != declineUnknown {
			t.Errorf("lost, then %s: a request is on the machine, want outcome_unknown, got %+v", code, o)
		}
	}
}

func TestStartRefusedOnALaterTryIsStillUnknownThenSettles(t *testing.T) {
	r := newRig(t)
	r.b.refusals = map[string][]string{opPaymentStart: {"", "offline", "rate_limited"}, opPaymentList: {"rate_limited", "rate_limited"}}
	r.b.lose = opPaymentStart
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("both answers lost: %+v", o)
	}
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("Pay again refused by the relay: the first request may be paid, got %+v", o)
	}
	if o := r.pay("e", termRef, 500, "GBP"); !o.approved || len(r.f.reqs) != 1 {
		t.Fatalf("the next Pay settles the one request, got %+v requests=%d", o, len(r.f.reqs))
	}
}

func TestRefusedPayAgainFindsTheRequestByOurReference(t *testing.T) {
	r := newRig(t)
	r.b.refusals = map[string][]string{opPaymentStart: {"", "rate_limited"}}
	r.b.lose = opPaymentStart
	o := r.pay("e", termRef, 500, "GBP")
	if !o.approved || o.ref != "gw_pr_1" || len(r.f.reqs) != 1 {
		t.Fatalf("the request is found by merchant_reference and followed, got %+v requests=%d", o, len(r.f.reqs))
	}
}

func TestStartCleanRefusalStaysADecline(t *testing.T) {
	r := newRig(t)
	r.b.refusals = map[string][]string{opPaymentStart: {"rate_limited", "rate_limited"}}
	for i := 0; i < 2; i++ {
		if o := r.pay("e", termRef, 500, "GBP"); o.reason != "provider_unavailable" {
			t.Fatalf("try %d: nothing was sent, got %+v", i+1, o)
		}
	}
	if o := r.pay("e", termRef, 500, "GBP"); !o.approved || len(r.f.reqs) != 1 {
		t.Fatalf("then the sale runs, got %+v", o)
	}
}

// Teya answers 409 when our key already holds a request with another body: that
// is NOT a busy machine, a request of this sale exists.
func TestReusedKeyIsNeverABusyMachine(t *testing.T) {
	for _, code := range []string{"IDEMPOTENCY_KEY_REUSED", "DIFFERENT_REQUEST_BODY_FOR_THE_SAME_IDEMPOTENCY_KEY", "LOCAL_PAYMENT_REQUEST_MISMATCH"} {
		for _, listed := range []bool{true, false} {
			r := newRig(t)
			r.f.reusedCode = code
			// The same event was started before with another body (an older plugin
			// version, for example) and this till forgot the attempt.
			key := idemKey("e", "0")
			old := &fakeRequest{ID: "pr_old", Terminal: termUUID, Ref: idemKey("ref", "e", "0"), Status: "NEW",
				Amount: 500, Type: "SALE", Created: r.clk.now(), Key: key, Body: "another body"}
			r.f.reqs[old.ID], r.f.byKey[key] = old, old
			if !listed {
				r.b.refusals = map[string][]string{opPaymentList: {"invalid_request"}} // a cloud that does not know the filter yet
			}
			o := r.pay("e", termRef, 500, "GBP")
			if listed && (!o.approved || o.ref != "gw_pr_old") {
				t.Errorf("%s: the existing request must be followed, got %+v", code, o)
			}
			if !listed && (o.approved || o.reason != declineUnknown) {
				t.Errorf("%s, not found: want outcome_unknown, got %+v", code, o)
			}
			if len(r.f.reqs) != 1 {
				t.Errorf("%s: a second request was made", code)
			}
		}
	}
}

// A record of a plugin before 0.4.4 does not say whether its start was refused
// or lost: it is treated as "may have been sent".
func TestOldAttemptRecordWithNoRequestIDIsNotClean(t *testing.T) {
	r := newRig(t)
	r.kv.m[attemptsKey] = `[{"e":"e","s":0,"at":1}]`
	r.b.refusals = map[string][]string{opPaymentStart: {"rate_limited"}}
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("want outcome_unknown, got %+v", o)
	}
}

// ---- payment.teya.status: read-only verdict of one authorize call ----

func (r *rig) status(event string, amount, tip int64) map[string]any {
	var m map[string]any
	raw := statusAnswer(r.b, r.clk, r.kv, eventPayload{AuthorizeRequestID: event, Amount: amount, TipAmount: tip})
	_ = json.Unmarshal(raw, &m)
	return m
}

func TestStatusVerdicts(t *testing.T) {
	cases := []struct {
		status, reason, outcome, code, progress string
	}{
		{"NEW", "", "pending", "", "not_on_machine"},
		{"IN_PROGRESS", "", "pending", "", "on_machine"},
		{"CANCELLING", "", "pending", "", "cancelling"},
		{"A_NEW_WORD", "", "pending", "", ""},
		{"SUCCESSFUL", "", "approved", "", ""},
		{"CANCELLED", "CANCELLED_BY_USER", "cancelled", "cancelled", ""},
		{"FAILED", "CANCELLED_BY_USER", "cancelled", "cancelled", ""},
		{"FAILED", "DECLINED_ONLINE", "declined", "card_declined", ""},
		{"FAILED", "CONNECTION_ERROR", "declined", "payment_failed", ""},
	}
	for _, c := range cases {
		r := newRig(t)
		r.f.tapAfter = 0
		r.f.reqs["pr_1"] = &fakeRequest{ID: "pr_1", Terminal: termUUID, Status: c.status, Reason: c.reason, Amount: 500, Created: r.clk.now()}
		_ = putAttempt(r.kv, attempt{Event: "e", ID: "pr_1"})
		before := r.kv.puts
		m := r.status("e", 500, 0)
		got := []any{m["outcome"], m["decline_code"], m["progress"]}
		for i, want := range []string{c.outcome, c.code, c.progress} {
			if s, _ := got[i].(string); s != want {
				t.Errorf("%s/%s: field %d = %q, want %q (%v)", c.status, c.reason, i, s, want, m)
			}
		}
		if c.outcome == "approved" && m["transaction_ref"] != "gw_pr_1" {
			t.Errorf("approved without the refund reference: %v", m)
		}
		if r.kv.puts != before || len(r.f.reqs) != 1 || contains(r.b.log, opPaymentStart) || contains(r.b.log, opPaymentCancel) {
			t.Errorf("%s: status must change nothing: puts %d>%d log %v", c.status, before, r.kv.puts, r.b.log)
		}
	}
}

func TestStatusNeverGuesses(t *testing.T) {
	r := newRig(t)
	if m := r.status("never-seen", 500, 0); m["outcome"] != "pending" || len(r.b.log) != 0 {
		t.Fatalf("an event this till does not know is pending, got %v", m)
	}
	if m := r.status("", 500, 0); m["outcome"] != "pending" {
		t.Fatalf("no event id: %v", m)
	}
	_ = putAttempt(r.kv, attempt{Event: "e", ID: "pr_1"})
	r.b.down = true
	if m := r.status("e", 500, 0); m["outcome"] != "pending" {
		t.Fatalf("no answer is pending, got %v", m)
	}
	r.b.down = false
	r.f.reqs["pr_1"] = &fakeRequest{ID: "pr_1", Status: "SUCCESSFUL", Amount: 400, Created: r.clk.now()}
	if m := r.status("e", 500, 0); m["outcome"] != "pending" {
		t.Fatalf("Teya took less than the sale: never approved, got %v", m)
	}
	if m := r.status("e", 0, 0); m["outcome"] != "pending" {
		t.Fatalf("without the sale's amount a paid request cannot be checked, got %v", m)
	}
}

func TestStatusFindsALostStartByOurReference(t *testing.T) {
	r := newRig(t)
	r.b.refusals = map[string][]string{opPaymentStart: {"", "offline"}}
	r.b.lose = opPaymentStart
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	r.clk.sleep(10 * time.Second)
	if m := r.status("e", 500, 0); m["outcome"] != "approved" || m["transaction_ref"] != "gw_pr_1" {
		t.Fatalf("want the paid request, got %v", m)
	}
}

// "Pay again" after a lost start: search first, start only when nothing is found.
func TestPayAgainAfterALostStartSearchesBeforeItStarts(t *testing.T) {
	r := newRig(t)
	r.b.refusals = map[string][]string{opPaymentStart: {"", "offline"}}
	r.b.lose = opPaymentStart
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	n := len(r.b.log)
	if o := r.pay("e", termRef, 500, "GBP"); !o.approved {
		t.Fatalf("%+v", o)
	}
	if r.b.log[n] != opPaymentList || contains(r.b.log[n:], opPaymentStart) {
		t.Fatalf("want a search and no new start, got %v", r.b.log[n:])
	}
	// never arrived: the search finds nothing and the same start is sent
	r = newRig(t)
	_ = putAttempt(r.kv, attempt{Event: "e", At: r.clk.now().Unix()})
	if o := r.pay("e", termRef, 500, "GBP"); !o.approved || len(r.f.reqs) != 1 || r.b.log[0] != opPaymentList {
		t.Fatalf("%+v %v", o, r.b.log)
	}
}

func (r *rig) finder() *charger {
	return &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "e"}}
}

func TestFindRequestTakesOnlyOurExactReference(t *testing.T) {
	r := newRig(t)
	r.f.ignoreRef = true
	for _, ref := range []string{"ours-2", "our", "OURS", ""} {
		r.f.reqs["pr_"+ref] = &fakeRequest{ID: "pr_" + ref, Terminal: termUUID, Ref: ref, Status: "SUCCESSFUL", Amount: 500, Created: r.clk.now()}
	}
	if id := r.finder().findRequest("ours"); id != "" {
		t.Fatalf("took the payment of another sale: %s", id)
	}
	r.f.reqs["pr_x"] = &fakeRequest{ID: "pr_x", Terminal: termUUID, Ref: "ours", Status: "NEW", Created: r.clk.now()}
	if id := r.finder().findRequest("ours"); id != "pr_x" {
		t.Fatalf("got %q", id)
	}
}

func TestFindRequestAPaidOneWins(t *testing.T) {
	for i := 0; i < 20; i++ { // the fake lists in map order: either may come first
		r := newRig(t)
		r.f.tapAfter = 0
		for id, st := range map[string]string{"pr_1": "CANCELLED", "pr_2": "SUCCESSFUL", "pr_3": "NEW"} {
			r.f.reqs[id] = &fakeRequest{ID: id, Terminal: termUUID, Ref: "ours", Status: st, Created: r.clk.now()}
		}
		if id := r.finder().findRequest("ours"); id != "pr_2" {
			t.Fatalf("got %q, want the paid one", id)
		}
	}
}

func TestUnsettledSalesAreNeverPushedOut(t *testing.T) {
	r := newRig(t)
	at := r.clk.now().Unix()
	_ = putAttempt(r.kv, attempt{Event: "unknown", At: at})
	for i := 0; i < 3*maxAttempts; i++ {
		if err := putAttempt(r.kv, attempt{Event: "over-" + strconv.Itoa(i), ID: "x", At: at, Done: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := findAttempt(r.kv, "unknown"); !ok {
		t.Fatal("a sale that may be paid was forgotten")
	}
	for i := 0; i < maxOpenAttempts; i++ {
		_ = putAttempt(r.kv, attempt{Event: "open-" + strconv.Itoa(i), At: at})
	}
	if o := r.pay("new", termRef, 500, "GBP"); o.reason != "terminal_start_failed" || len(r.b.log) != 0 {
		t.Fatalf("no place left: refuse and send nothing, got %+v", o)
	}
	if _, ok := findAttempt(r.kv, "unknown"); !ok {
		t.Fatal("forgotten when full")
	}
	r.clk.sleep(attemptKeep + time.Hour)
	if o := r.pay("new", termRef, 500, "GBP"); !o.approved {
		t.Fatalf("a week later the old ones make room: %+v", o)
	}
}

func TestSaleWithAnUnreadableRecordIsNotSent(t *testing.T) {
	r := newRig(t)
	r.kv.m[attemptsKey] = "{damaged"
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown || len(r.b.log) != 0 || r.kv.m[attemptsKey] != "{damaged" {
		t.Fatalf("got %+v log %v", o, r.b.log)
	}
	r.kv.broken = true
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown || len(r.b.log) != 0 {
		t.Fatalf("got %+v", o)
	}
}

func TestUnrecordedSaleRefusedIsUnknown(t *testing.T) {
	r := newRig(t)
	r.kv.refuse = true
	r.b.refusals = map[string][]string{opPaymentStart: {"rate_limited"}, opPaymentList: {"rate_limited"}}
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("the till kept no record, so it cannot say this was the first call: %+v", o)
	}
}

func TestAValueThatGrewWhileReadIsNotMissing(t *testing.T) {
	n := int32(5000)
	if _, rc := readGrow(func([]byte) int32 { n += 1000; return n }); rc == -1 || rc >= 0 {
		t.Fatalf("rc %d reads as \"no such key\"", rc)
	}
}

// ---- manifest ----

func TestPairingCodeIsShownNoLongerThanTeyaKeepsIt(t *testing.T) {
	raw, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Connect struct {
			Pairing struct {
				TTL int `json:"ttl_s"`
			} `json:"pairing"`
			Relay map[string]relayOpSpec `json:"relay"`
		} `json:"connect"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	// Teya: expires_in 300, no expires_at any more; "Never show a code after it
	// has expired" is a mandatory certification test (docs.teya.com/poslink/test).
	if m.Connect.Pairing.TTL != 300 {
		t.Errorf("the pairing code lives 300 s at Teya, the manifest lets it show for %d s", m.Connect.Pairing.TTL)
	}
	for name, op := range m.Connect.Relay { // pkg/manifest/connect.go: a ninth name refuses the whole block
		if len(op.Query) > 8 {
			t.Errorf("%s: %d query names, the cloud allows 8", name, len(op.Query))
		}
	}
	if !contains(m.Connect.Relay[opPaymentList].Query, "merchant_reference") {
		t.Error("payment_list must allow the merchant_reference filter")
	}
}

type hookBroker struct {
	*fakeBroker
	before func(op string)
}

func (h *hookBroker) providerCall(p, op string, in []byte) ([]byte, int32) {
	h.before(op)
	return h.fakeBroker.providerCall(p, op, in)
}
