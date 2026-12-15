package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type rig struct {
	f   *fakePOSLink
	b   *fakeBroker
	clk *fakeClock
	kv  *memKV
}

func newRig(t *testing.T) *rig {
	clk := &fakeClock{t: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)}
	f := newFake(t, clk)
	return &rig{f: f, b: newBroker(f), clk: clk, kv: newKV()}
}

func (r *rig) pay(event, reader string, amount int64, cur string) outcome {
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: event, Reader: reader, Amount: amount, Currency: cur}}
	return c.run()
}

func TestAuthorizeApprovedWithTip(t *testing.T) {
	r := newRig(t)
	r.f.tip = 150
	o := r.pay("evt-1", "term_test_1", 1250, "GBP")
	if !o.approved || o.ref != "gw_pr_1" || o.auth != "A1B2C3" || o.tip != 150 {
		t.Fatalf("want approved gw_pr_1 A1B2C3 tip 150, got %+v", o)
	}
}

func TestAuthorizeDeclineReasons(t *testing.T) {
	cases := map[string]string{
		"INSUFFICIENT_FUNDS": "insufficient_funds",
		"CARD_EXPIRED":       "expired_card",
		"PIN_REQUIRED":       "pin_required",
		"TERMINAL_ERROR":     "terminal_error",
		"some new reason":    "card_declined",
	}
	for reason, want := range cases {
		r := newRig(t)
		r.f.outcome, r.f.reason = "FAILED", reason
		if o := r.pay("e", "term_test_1", 500, "GBP"); o.approved || o.reason != want {
			t.Errorf("%q: want decline %s, got %+v", reason, want, o)
		}
	}
}

func TestAuthorizeNoTapTimesOutThenPendingNeverDeclinedByGuess(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0 // customer never taps; the machine never answers
	o := r.pay("e", "term_test_1", 500, "GBP")
	if o.approved || o.reason != declineUnknown {
		t.Fatalf("a request still CANCELLING at the deadline is unknown, got %+v", o)
	}
	if got := r.clk.now().Sub(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)); got < hardDeadline || got > hardDeadline+2*time.Second {
		t.Fatalf("must stop at the hard deadline, ran %v", got)
	}
	if !contains(r.b.log, opPaymentCancel) {
		t.Fatal("cancel must be requested")
	}
}

func TestCancelResolvedCancelledIsReaderTimeout(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.cancelWins = 0, true
	if o := r.pay("e", "term_test_1", 500, "GBP"); o.reason != declineTimeout {
		t.Fatalf("want reader_timeout, got %+v", o)
	}
}

func TestSuccessfulOverCancellingIsPaid(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 14 * time.Second // the tap lands after our 12 s budget, during CANCELLING
	o := r.pay("e", "term_test_1", 500, "GBP")
	if !o.approved {
		t.Fatalf("paid must win over a cancel request, got %+v", o)
	}
}

func TestLostStartReplyFindsTheRequestNeverDoubleCharges(t *testing.T) {
	r := newRig(t)
	r.f.loseStart = true
	o := r.pay("e", "term_test_1", 500, "GBP")
	if !o.approved {
		t.Fatalf("a lost start reply must be settled by lookup, got %+v", o)
	}
	if len(r.f.reqs) != 1 {
		t.Fatalf("exactly one payment request, got %d", len(r.f.reqs))
	}
}

func TestBrokerDownBeforeAnythingIsUnknownNotDeclined(t *testing.T) {
	r := newRig(t)
	r.b.down = true
	if o := r.pay("e", "term_test_1", 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("no answer at all is unknown (pending), got %+v", o)
	}
}

// Core never returns a negative host code for a lost reply: it answers
// {"error":{"code":"offline"}}. That must never become a decline.
func TestCoreOfflineCodeIsUnknownNeverDeclined(t *testing.T) {
	for _, code := range []string{"offline", "failed", "http_503", "something_new"} {
		if got := brokerDecline(code); got != declineUnknown {
			t.Errorf("%s -> %s, want outcome_unknown", code, got)
		}
	}
	for _, code := range []string{"terminal_busy", "terminal_offline", "unauthorized", "not_onboarded"} {
		if brokerDecline(code) == declineUnknown {
			t.Errorf("%s proves nothing started and must decline", code)
		}
	}
}

func TestPollErrorsDoNotDeclineALiveRequest(t *testing.T) {
	r := newRig(t)
	fl := &flakyStatus{fakeBroker: r.b, failFirst: 3}
	c := &charger{b: fl, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "e", Reader: "term_test_1", Amount: 500, Currency: "GBP"}}
	if o := c.run(); !o.approved {
		t.Fatalf("transient poll errors must not decline, got %+v", o)
	}
}

type flakyStatus struct {
	*fakeBroker
	failFirst, n int
}

func (f *flakyStatus) providerCall(p, op string, in []byte) ([]byte, int32) {
	if op == opPaymentStatus {
		f.n++
		if f.n <= f.failFirst {
			return errBody("offline"), 20
		}
	}
	return f.fakeBroker.providerCall(p, op, in)
}

func TestEmptyEventIDNeverReplaysAnOldSale(t *testing.T) {
	r := newRig(t)
	if o := r.pay("", "term_test_1", 500, "GBP"); o.approved || len(r.f.reqs) != 0 {
		t.Fatalf("an empty event id must refuse, got %+v", o)
	}
}

func TestStartKeyIsHashedPerAttemptAndWithinLimit(t *testing.T) {
	r := newRig(t)
	r.f.outcome, r.f.reason = "FAILED", "declined"
	r.pay("evt:with:colons:"+strings.Repeat("x", 70), "term_test_1", 500, "GBP")
	r.f.outcome = "SUCCESSFUL"
	r.pay("evt:with:colons:"+strings.Repeat("x", 70), "term_test_1", 500, "GBP")
	if len(r.b.keys) != 2 || r.b.keys[0] == r.b.keys[1] {
		t.Fatalf("a retry after a failure needs a new key, got %v", r.b.keys)
	}
	for _, k := range r.b.keys {
		if len(k) > 64 || strings.Contains(k, ":") {
			t.Fatalf("bad key %q", k)
		}
	}
}

func TestShortCaptureIsPendingNotApproved(t *testing.T) {
	r := newRig(t)
	rq := &fakeRequest{ID: "pr_9", Terminal: "term_test_1", Status: "SUCCESSFUL", Amount: 400, Created: r.clk.now()}
	r.f.reqs["pr_9"] = rq
	r.kv.m[attemptsKey] = `[{"e":"e","s":0,"id":"pr_9"}]`
	if o := r.pay("e", "term_test_1", 500, "GBP"); o.approved || o.reason != declineUnknown {
		t.Fatalf("Teya captured less than the sale: want pending, got %+v", o)
	}
}

func TestSecondTapOfPaySameEventSettlesSamePayment(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	_ = r.pay("e", "term_test_1", 500, "GBP") // times out unknown
	r.f.tapAfter = time.Millisecond           // the tap was real, status now says paid
	o := r.pay("e", "term_test_1", 500, "GBP")
	if !o.approved || len(r.f.reqs) != 1 {
		t.Fatalf("retry must settle the first request, got %+v with %d requests", o, len(r.f.reqs))
	}
}

func TestRetryAfterFailureUsesNewKeyAndNewRequest(t *testing.T) {
	r := newRig(t)
	r.f.outcome, r.f.reason = "FAILED", "declined"
	_ = r.pay("e", "term_test_1", 500, "GBP")
	r.f.outcome = "SUCCESSFUL"
	if o := r.pay("e", "term_test_1", 500, "GBP"); !o.approved || len(r.f.reqs) != 2 {
		t.Fatalf("a finished request is never reused: want 2 requests + approved, got %d %+v", len(r.f.reqs), o)
	}
}

func TestStorageRefusalIsNotFatal(t *testing.T) {
	r := newRig(t)
	r.kv.refuse = true
	if o := r.pay("e", "term_test_1", 500, "GBP"); !o.approved {
		t.Fatalf("a refused attempt record must not block the sale, got %+v", o)
	}
}

func TestAttemptsStayBoundedInOneKey(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 20; i++ {
		r.f.tapAfter = time.Millisecond
		r.pay("evt-"+string(rune('a'+i)), "term_test_1", 100, "GBP")
	}
	if n := len(loadAttempts(r.kv)); n != maxAttempts {
		t.Fatalf("want %d attempts kept, got %d", maxAttempts, n)
	}
	if len(r.kv.m) != 1 {
		t.Fatalf("one storage key only, got %d", len(r.kv.m))
	}
}

func TestRefusalsMakeNoCharge(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(*rig)
		reader string
		amount int64
		cur    string
		want   string
	}{
		{"no reader (no setting to fall back to)", func(*rig) {}, "", 100, "GBP", declineNoReader},
		{"reader id with a path", func(*rig) {}, "../x", 100, "GBP", declineInvalidReader},
		{"zero amount", func(*rig) {}, "term_test_1", 0, "GBP", declineInvalidAmt},
		{"no currency", func(*rig) {}, "term_test_1", 100, "", declineCurrency},
		{"not connected", func(r *rig) { r.b.connect = false }, "term_test_1", 100, "GBP", "not_onboarded"},
		{"unauthorised", func(r *rig) { r.f.status401 = true }, "term_test_1", 100, "GBP", declineAuthFailed},
		{"terminal offline or unknown", func(*rig) {}, "term_missing", 100, "GBP", declineOffline},
	}
	for _, c := range cases {
		r := newRig(t)
		c.setup(r)
		o := r.pay("e", c.reader, c.amount, c.cur)
		if o.approved || o.reason != c.want {
			t.Errorf("%s: want %s, got %+v", c.name, c.want, o)
		}
		if len(r.f.reqs) != 0 {
			t.Errorf("%s: a request was created", c.name)
		}
	}
}

func TestTerminalBusyWhileAnotherPaymentInProgress(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	r.f.reqs["x"] = &fakeRequest{ID: "x", Terminal: "term_test_1", Status: "IN_PROGRESS", Created: r.clk.now()}
	if o := r.pay("e2", "term_test_1", 100, "GBP"); o.reason != declineBusy {
		t.Fatalf("want terminal_busy, got %+v", o)
	}
}

func TestIdemKeyIsHashedAndWithinTeyaLimit(t *testing.T) {
	long := "reversal:" + strings.Repeat("a", 60) + ":2"
	k := idemKey(long, "0")
	if len(k) > 64 || strings.Contains(k, ":") {
		t.Fatalf("bad key %q", k)
	}
	if idemKey(long, "0") != k || idemKey(long, "1") == k {
		t.Fatal("key must be stable per (event, seq) and differ per seq")
	}
}

// ---- readers ----

func readers(t *testing.T, r *rig, op string, refs ...string) map[string]any {
	t.Helper()
	out := readersAnswer(r.b, eventPayload{Op: op, Readers: refs})
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("bad json %s", out)
	}
	return m
}

func stateOfRef(t *testing.T, r *rig, ref string) string {
	m := readers(t, r, "state", ref)
	rows := m["readers"].([]any)
	return rows[0].(map[string]any)["state"].(string)
}

func TestReadersStateReadyBusyOffline(t *testing.T) {
	r := newRig(t)
	if got := stateOfRef(t, r, "term_test_1"); got != "ready" {
		t.Fatalf("idle machine must be ready, got %s", got)
	}
	r.f.tapAfter = time.Hour
	r.f.reqs["x"] = &fakeRequest{ID: "x", Terminal: "term_test_1", Status: "IN_PROGRESS", Created: r.clk.now()}
	if got := stateOfRef(t, r, "term_test_1"); got != "busy" {
		t.Fatalf("a request in progress is busy, got %s", got)
	}
	r.f.tapAfter = time.Millisecond
	r.clk.sleep(time.Second)
	if got := stateOfRef(t, r, "term_test_1"); got != "ready" {
		t.Fatalf("a FINISHED request must never read busy, got %s", got)
	}
	r.f.terminals["term_test_1"] = false
	if got := stateOfRef(t, r, "term_test_1"); got != "offline" {
		t.Fatalf("want offline, got %s", got)
	}
}

func TestReadersStateEdgeCases(t *testing.T) {
	r := newRig(t)
	if got := stateOfRef(t, r, "../etc"); got != "unknown" {
		t.Fatalf("a malformed ref never reaches a URL and is unknown, got %s", got)
	}
	r.b.connect = false
	if got := stateOfRef(t, r, "term_test_1"); got != "needs_setup" {
		t.Fatalf("not connected is needs_setup, got %s", got)
	}
	r.b.connect, r.b.down = true, true
	if got := stateOfRef(t, r, "term_test_1"); got != "unknown" {
		t.Fatalf("broker down is unknown (stays selectable), got %s", got)
	}
	refs := make([]string, 40)
	for i := range refs {
		refs[i] = "term_test_1"
	}
	r.b.down = false
	if n := len(readers(t, r, "state", refs...)["readers"].([]any)); n != maxReaders {
		t.Fatalf("at most %d refs per call, got %d", maxReaders, n)
	}
}

func TestReadersListDropsSerialAndBadIds(t *testing.T) {
	r := newRig(t)
	r.f.terminals["bad id/../"] = true
	out := string(readersAnswer(r.b, eventPayload{Op: "list"}))
	if strings.Contains(out, "SECRET-SERIAL") || strings.Contains(out, "serial") {
		t.Fatalf("serial must never be returned: %s", out)
	}
	if strings.Contains(out, "bad id") {
		t.Fatalf("a malformed id must be dropped: %s", out)
	}
	var m struct {
		Readers []listedReader `json:"readers"`
	}
	_ = json.Unmarshal([]byte(out), &m)
	if len(m.Readers) != 1 || m.Readers[0] != (listedReader{"term_test_1", "Counter", "ready"}) {
		t.Fatalf("want the one valid ready machine, got %+v", m.Readers)
	}
}

func TestReadersUnknownOpAndNotConnectedList(t *testing.T) {
	r := newRig(t)
	if got := string(readersAnswer(r.b, eventPayload{Op: "clear"})); got != `{"readers":[]}` {
		t.Fatalf("unsupported op answers an empty list, got %s", got)
	}
	r.b.connect = false
	m := readers(t, r, "list")
	if m["error"] != "not_onboarded" || len(m["readers"].([]any)) != 0 {
		t.Fatalf("not connected: empty list + error, got %v", m)
	}
}

// ---- refunds ----

func refundEv(id string, p eventPayload) event {
	return event{ID: id, Type: "payment.teya.refund", Payload: p}
}

func TestRefundSingleLegAndReplayIsIdempotent(t *testing.T) {
	r := newRig(t)
	p := eventPayload{Amount: 500, Currency: "GBP", OriginalPayments: []origPayment{{TransactionRef: "gw_pr_1", Amount: 1000}}}
	id, why := refundMain(r.b, refundEv("evt-r", p))
	if why != "" || id == "" {
		t.Fatalf("want refunded, got %q %q", id, why)
	}
	id2, why2 := refundMain(r.b, refundEv("evt-r", p))
	if why2 != "" || id2 != id || len(r.f.refunds) != 1 {
		t.Fatalf("a re-send must replay, not refund twice: %q %q refunds=%d", id2, why2, len(r.f.refunds))
	}
}

func TestRefundSingleLegOverAmountDeclines(t *testing.T) {
	r := newRig(t)
	one := []origPayment{{TransactionRef: "gw", Amount: 500, TipAmount: 100}}
	if _, why := refundMain(r.b, refundEv("e", eventPayload{Amount: 601, OriginalPayments: one})); why != declineBadRefundAmt {
		t.Fatalf("want invalid_refund_amount, got %q", why)
	}
	if _, why := refundMain(r.b, refundEv("e", eventPayload{Amount: 600, OriginalPayments: one})); why != "" {
		t.Fatalf("amount + tip is refundable, got %q", why)
	}
}

func TestRefundNeverGuessesAndIgnoresReader(t *testing.T) {
	r := newRig(t)
	two := []origPayment{{TransactionRef: "a", Amount: 500}, {TransactionRef: "b", Amount: 500}}
	if _, why := refundMain(r.b, refundEv("e", eventPayload{Amount: 300, OriginalPayments: two})); why != declineUnknownOrig {
		t.Fatalf("several legs without a split must not guess, got %q", why)
	}
	if _, why := refundMain(r.b, refundEv("e", eventPayload{Amount: 300})); why != declineUnknownOrig {
		t.Fatalf("no reference must decline unknown_original_payment, got %q", why)
	}
	one := []origPayment{{TransactionRef: "gw_pr_1", Amount: 500, ReaderID: "removed_reader"}}
	if _, why := refundMain(r.b, refundEv("e2", eventPayload{Amount: 300, OriginalPayments: one})); why != "" {
		t.Fatalf("a removed reader must never block a refund, got %q", why)
	}
}

func TestRefundPerLegSplitValidatedBeforeAnyCall(t *testing.T) {
	r := newRig(t)
	a, b := int64(300), int64(200)
	legs := []origPayment{{TransactionRef: "a", Amount: 300, RefundAmount: &a}, {TransactionRef: "b", Amount: 300, RefundAmount: &b}}
	if _, why := refundMain(r.b, refundEv("e", eventPayload{Amount: 500, OriginalPayments: legs})); why != "" {
		t.Fatalf("valid split: %q", why)
	}
	if len(r.f.refunds) != 2 {
		t.Fatalf("one refund per leg, got %d", len(r.f.refunds))
	}
	r2 := newRig(t)
	big := int64(900)
	bad := []origPayment{{TransactionRef: "a", Amount: 300, RefundAmount: &big}}
	if _, why := refundMain(r2.b, refundEv("e", eventPayload{Amount: 900, OriginalPayments: bad})); why != declineBadRefundAmt {
		t.Fatalf("leg over its amount: want invalid_refund_amount, got %q", why)
	}
	if _, why := refundMain(r2.b, refundEv("e", eventPayload{Amount: 100, OriginalPayments: legs})); why != declineBadRefundAmt {
		t.Fatalf("sum != amount: want invalid_refund_amount, got %q", why)
	}
	many := make([]origPayment, 17)
	if _, why := refundMain(r2.b, refundEv("e", eventPayload{Amount: 1, OriginalPayments: many})); why != declineTooManyLegs {
		t.Fatalf("want too_many_original_payments, got %q", why)
	}
	if len(r2.f.refunds) != 0 || len(r2.b.log) != 0 {
		t.Fatal("validation failures must make no broker call")
	}
}

func TestRefundPartialAndDenied(t *testing.T) {
	r := newRig(t)
	a, b := int64(300), int64(200)
	legs := []origPayment{{TransactionRef: "a", Amount: 300, RefundAmount: &a}, {TransactionRef: "b", Amount: 300, RefundAmount: &b}}
	r.b.down = false
	// first leg ok, then the provider refuses
	n := 0
	rb := &flakyRefund{fakeBroker: r.b, failFrom: 1, n: &n}
	if _, why := refundMain(rb, refundEv("e", eventPayload{Amount: 500, OriginalPayments: legs})); why != declineRefundPart {
		t.Fatalf("want refund_partial, got %q", why)
	}
	r2 := newRig(t)
	r2.f.refundCode = 403
	one := []origPayment{{TransactionRef: "a", Amount: 500}}
	if _, why := refundMain(r2.b, refundEv("e", eventPayload{Amount: 100, OriginalPayments: one})); why != declineRefundDenied {
		t.Fatalf("want refund_denied, got %q", why)
	}
}

type flakyRefund struct {
	*fakeBroker
	failFrom int
	n        *int
}

func (f *flakyRefund) providerCall(p, op string, in []byte) ([]byte, int32) {
	if op == opRefund {
		*f.n++
		if *f.n > f.failFrom {
			return errBody("provider_unavailable"), 12
		}
	}
	return f.fakeBroker.providerCall(p, op, in)
}

func TestReversalFindsLegByOriginalPayments(t *testing.T) {
	r := newRig(t)
	p := eventPayload{Amount: 650, Reversal: true, AuthorizeRequestID: "auth-1",
		OriginalPayments: []origPayment{{TransactionRef: "gw_pr_1", Amount: 500, TipAmount: 150}}}
	if _, why := refundMain(r.b, refundEv("reversal:auth-1", p)); why != "" {
		t.Fatalf("a reversal of amount + tip must work, got %q", why)
	}
}

// ---- log hygiene ----

func TestMaskAndScrub(t *testing.T) {
	if maskRef("gw_pr_123456") != "...3456" || maskRef("abc") != "***" {
		t.Fatal("maskRef")
	}
	if got := scrubRefs("failed for gw_pr_1234567890 now"); strings.Contains(got, "1234567890") {
		t.Fatalf("scrub left an id: %s", got)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
