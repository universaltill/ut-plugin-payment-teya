package main

import (
	"encoding/json"
	"os"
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
	seen := false
	kb := &hookBroker{fakeBroker: r.b, before: func(op string) {
		if op == opRefund && r.kv.get(openRefundsKey) != "" && r.kv.get(openRefundsKey) != "[]" {
			seen = true // the till may stop the plugin from here on
		}
	}}
	if _, why := refundMain(kb, r.clk, r.kv, refundEv("e", eventPayload{Amount: 500, OriginalPayments: oneLeg()})); why != "" {
		t.Fatal(why)
	}
	if !seen {
		t.Fatal("the refund must be recorded as open BEFORE it is sent")
	}
	if loadOpenRefunds(r.kv) != nil {
		t.Fatalf("a finished refund must not stay open: %s", r.kv.get(openRefundsKey))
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
	if loadOpenRefunds(r.kv) != nil {
		t.Fatal("Teya said FAILURE: that refund is not open any more")
	}
}

func TestOpenRefundRecordIsBounded(t *testing.T) {
	r := newRig(t)
	for i := 0; i < maxOpenRefunds+20; i++ {
		if err := setRefundOpen(r.kv, idemKey("refund", string(rune('a'+i%26)), time.Duration(i).String()), true); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(loadOpenRefunds(r.kv)); n != maxOpenRefunds {
		t.Fatalf("want %d records, got %d", maxOpenRefunds, n)
	}
	if n := len(r.kv.get(openRefundsKey)); n > 64*1024 {
		t.Fatalf("over the host's value cap: %d", n)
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
	r.b.refusals = map[string][]string{opPaymentStart: {"", "offline", "rate_limited"}, opPaymentList: {"rate_limited"}}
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
