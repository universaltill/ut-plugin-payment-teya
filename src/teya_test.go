package main

import (
	"encoding/json"
	"os"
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
	b := newBroker(f)
	b.ops = manifestRelay(t)
	b.bindRefund(1 << 40) // core's refund ceiling; pay() rebinds to the sale
	return &rig{f: f, b: b, clk: clk, kv: newKV()}
}

func (r *rig) pay(event, reader string, amount int64, cur string) outcome {
	r.b.bindAuthorize(amount, strings.ToUpper(cur))
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: event, Reader: reader, Amount: amount, Currency: cur}}
	return c.run()
}

func TestAuthorizeApprovedWithTip(t *testing.T) {
	r := newRig(t)
	r.f.tip = 150
	o := r.pay("evt-1", termRef, 1250, "GBP")
	if !o.approved || o.ref != "gw_pr_1" || o.auth != "A1B2C3" || o.tip != 150 {
		t.Fatalf("want approved gw_pr_1 A1B2C3 tip 150, got %+v", o)
	}
}

func TestAuthorizeDeclineReasons(t *testing.T) {
	cases := map[string]string{
		"INSUFFICIENT_FUNDS": "insufficient_funds",
		"CARD_EXPIRED":       "expired_card",
		"PIN_REQUIRED":       "pin_required",
		"DECLINED_ONLINE":    "card_declined",
		"some new reason":    "payment_failed",
	}
	for reason, want := range cases {
		r := newRig(t)
		r.f.outcome, r.f.reason = "FAILED", reason
		if o := r.pay("e", termRef, 500, "GBP"); o.approved || o.reason != want {
			t.Errorf("%q: want decline %s, got %+v", reason, want, o)
		}
	}
}

func TestAuthorizeNoTapTimesOutThenPendingNeverDeclinedByGuess(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0 // customer never taps; the machine never answers
	o := r.pay("e", termRef, 500, "GBP")
	if o.approved || o.reason != declineUnknown {
		t.Fatalf("a request still CANCELLING at the deadline is unknown, got %+v", o)
	}
	if got := r.clk.now().Sub(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)); got < gateLimit-relayCallMax || got > hardDeadline+2*time.Second {
		t.Fatalf("must stop once no whole call fits (and by the hard deadline), ran %v", got)
	}
	if !contains(r.b.log, opPaymentCancel) {
		t.Fatal("cancel must be requested")
	}
}

func TestCancelResolvedCancelledIsReaderTimeout(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.cancelWins = 0, true
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineTimeout {
		t.Fatalf("want reader_timeout, got %+v", o)
	}
}

func TestSuccessfulOverCancellingIsPaid(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 14 * time.Second // the tap lands after our 12 s budget, during CANCELLING
	o := r.pay("e", termRef, 500, "GBP")
	if !o.approved {
		t.Fatalf("paid must win over a cancel request, got %+v", o)
	}
}

func TestLostStartReplyFindsTheRequestNeverDoubleCharges(t *testing.T) {
	r := newRig(t)
	r.b.lose = opPaymentStart // reached Teya, the answer was lost
	o := r.pay("e", termRef, 500, "GBP")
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
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown {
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
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: fl, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "e", Reader: termRef, Amount: 500, Currency: "GBP"}}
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
	if o := r.pay("", termRef, 500, "GBP"); o.approved || len(r.f.reqs) != 0 {
		t.Fatalf("an empty event id must refuse, got %+v", o)
	}
}

func TestStartKeyIsHashedPerAttemptAndWithinLimit(t *testing.T) {
	r := newRig(t)
	r.f.outcome, r.f.reason = "FAILED", "declined"
	r.pay("evt:with:colons:"+strings.Repeat("x", 70), termRef, 500, "GBP")
	r.f.outcome = "SUCCESSFUL"
	r.pay("evt:with:colons:"+strings.Repeat("x", 70), termRef, 500, "GBP")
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
	rq := &fakeRequest{ID: "pr_9", Terminal: termUUID, Status: "SUCCESSFUL", Amount: 400, Created: r.clk.now()}
	r.f.reqs["pr_9"] = rq
	r.kv.m[attemptsKey] = `[{"e":"e","s":0,"id":"pr_9"}]`
	if o := r.pay("e", termRef, 500, "GBP"); o.approved || o.reason != declineUnknown {
		t.Fatalf("Teya captured less than the sale: want pending, got %+v", o)
	}
}

func TestSecondTapOfPaySameEventSettlesSamePayment(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	_ = r.pay("e", termRef, 500, "GBP") // times out unknown
	r.f.tapAfter = time.Millisecond     // the tap was real, status now says paid
	o := r.pay("e", termRef, 500, "GBP")
	if !o.approved || len(r.f.reqs) != 1 {
		t.Fatalf("retry must settle the first request, got %+v with %d requests", o, len(r.f.reqs))
	}
}

func TestRetryAfterFailureUsesNewKeyAndNewRequest(t *testing.T) {
	r := newRig(t)
	r.f.outcome, r.f.reason = "FAILED", "declined"
	_ = r.pay("e", termRef, 500, "GBP")
	r.f.outcome = "SUCCESSFUL"
	if o := r.pay("e", termRef, 500, "GBP"); !o.approved || len(r.f.reqs) != 2 {
		t.Fatalf("a finished request is never reused: want 2 requests + approved, got %d %+v", len(r.f.reqs), o)
	}
}

func TestStorageRefusalIsNotFatal(t *testing.T) {
	r := newRig(t)
	r.kv.refuse = true
	if o := r.pay("e", termRef, 500, "GBP"); !o.approved {
		t.Fatalf("a refused attempt record must not block the sale, got %+v", o)
	}
}

func TestAttemptsStayBoundedInOneKey(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 20; i++ {
		r.f.tapAfter = time.Millisecond
		r.pay("evt-"+string(rune('a'+i)), termRef, 100, "GBP")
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
		{"zero amount", func(*rig) {}, termRef, 0, "GBP", declineInvalidAmt},
		{"no currency", func(*rig) {}, termRef, 100, "", declineCurrency},
		{"not connected", func(r *rig) { r.b.connect = false }, termRef, 100, "GBP", "not_configured"},
		{"unauthorised", func(r *rig) { r.f.status401 = true }, termRef, 100, "GBP", declineAuthFailed},
		{"terminal offline or unknown", func(*rig) {}, otherRef, 100, "GBP", declineOffline},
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
	r.f.reqs["x"] = &fakeRequest{ID: "x", Terminal: termUUID, Status: "IN_PROGRESS", Created: r.clk.now()}
	if o := r.pay("e2", termRef, 100, "GBP"); o.reason != declineBusy {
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

func TestReadersStateUnknownBusyNeverGuessed(t *testing.T) {
	r := newRig(t)
	// Teya says nothing about on/off line: a listed idle machine is unknown
	// (selectable), never "ready" by guess.
	if got := stateOfRef(t, r, termRef); got != "unknown" {
		t.Fatalf("idle machine: want unknown, got %s", got)
	}
	r.f.tapAfter = time.Hour
	r.f.reqs["x"] = &fakeRequest{ID: "x", Terminal: termUUID, Status: "IN_PROGRESS", Created: r.clk.now()}
	if got := stateOfRef(t, r, termRef); got != "busy" {
		t.Fatalf("a request in progress is busy, got %s", got)
	}
	r.f.tapAfter = time.Millisecond
	r.clk.sleep(time.Second)
	if got := stateOfRef(t, r, termRef); got != "unknown" {
		t.Fatalf("a FINISHED request must never read busy, got %s", got)
	}
	if got := stateOfRef(t, r, otherRef); got != "unknown" {
		t.Fatalf("a machine the store does not list is unknown, got %s", got)
	}
}

func TestReadersStateEdgeCases(t *testing.T) {
	r := newRig(t)
	if got := stateOfRef(t, r, "../etc"); got != "unknown" {
		t.Fatalf("a malformed ref never reaches a URL and is unknown, got %s", got)
	}
	r.b.connect = false
	if got := stateOfRef(t, r, termRef); got != "needs_setup" {
		t.Fatalf("not connected is needs_setup, got %s", got)
	}
	r.b.connect, r.b.down = true, true
	if got := stateOfRef(t, r, termRef); got != "unknown" {
		t.Fatalf("broker down is unknown (stays selectable), got %s", got)
	}
	refs := make([]string, 40)
	for i := range refs {
		refs[i] = termRef
	}
	r.b.down = false
	if n := len(readers(t, r, "state", refs...)["readers"].([]any)); n != maxReaders {
		t.Fatalf("at most %d refs per call, got %d", maxReaders, n)
	}
}

func TestReadersListDropsSerialAndBadIds(t *testing.T) {
	r := newRig(t)
	r.f.terminals["bad id/../"] = "Bad"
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
	if len(m.Readers) != 1 || m.Readers[0] != (listedReader{termRef, "Counter", "unknown"}) {
		t.Fatalf("want the one valid machine, got %+v", m.Readers)
	}
}

func TestReadersUnknownOpAndNotConnectedList(t *testing.T) {
	r := newRig(t)
	if got := string(readersAnswer(r.b, eventPayload{Op: "clear"})); got != `{"readers":[]}` {
		t.Fatalf("unsupported op answers an empty list, got %s", got)
	}
	r.b.connect = false
	m := readers(t, r, "list")
	if m["error"] != "not_configured" || len(m["readers"].([]any)) != 0 {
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
	id, why := refundMain(r.b, r.clk, r.kv, refundEv("evt-r", p))
	if why != "" || id == "" {
		t.Fatalf("want refunded, got %q %q", id, why)
	}
	id2, why2 := refundMain(r.b, r.clk, r.kv, refundEv("evt-r", p))
	if why2 != "" || id2 != id || len(r.f.refunds) != 1 {
		t.Fatalf("a re-send must replay, not refund twice: %q %q refunds=%d", id2, why2, len(r.f.refunds))
	}
}

func TestRefundSingleLegOverAmountDeclines(t *testing.T) {
	r := newRig(t)
	one := []origPayment{{TransactionRef: "gw", Amount: 500, TipAmount: 100}}
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", eventPayload{Amount: 601, OriginalPayments: one})); why != declineBadRefundAmt {
		t.Fatalf("want invalid_refund_amount, got %q", why)
	}
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", eventPayload{Amount: 600, OriginalPayments: one})); why != "" {
		t.Fatalf("amount + tip is refundable, got %q", why)
	}
}

func TestRefundNeverGuessesAndIgnoresReader(t *testing.T) {
	r := newRig(t)
	two := []origPayment{{TransactionRef: "a", Amount: 500}, {TransactionRef: "b", Amount: 500}}
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", eventPayload{Amount: 300, OriginalPayments: two})); why != declineUnknownOrig {
		t.Fatalf("several legs without a split must not guess, got %q", why)
	}
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", eventPayload{Amount: 300})); why != declineUnknownOrig {
		t.Fatalf("no reference must decline unknown_original_payment, got %q", why)
	}
	one := []origPayment{{TransactionRef: "gw_pr_1", Amount: 500, ReaderID: "removed_reader"}}
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e2", eventPayload{Amount: 300, OriginalPayments: one})); why != "" {
		t.Fatalf("a removed reader must never block a refund, got %q", why)
	}
}

func TestRefundPerLegSplitValidatedBeforeAnyCall(t *testing.T) {
	r := newRig(t)
	a, b := int64(300), int64(200)
	legs := []origPayment{{TransactionRef: "a", Amount: 300, RefundAmount: &a}, {TransactionRef: "b", Amount: 300, RefundAmount: &b}}
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", eventPayload{Amount: 500, OriginalPayments: legs})); why != "" {
		t.Fatalf("valid split: %q", why)
	}
	if len(r.f.refunds) != 2 {
		t.Fatalf("one refund per leg, got %d", len(r.f.refunds))
	}
	r2 := newRig(t)
	big := int64(900)
	bad := []origPayment{{TransactionRef: "a", Amount: 300, RefundAmount: &big}}
	if _, why := refundMain(r2.b, r2.clk, r2.kv, refundEv("e", eventPayload{Amount: 900, OriginalPayments: bad})); why != declineBadRefundAmt {
		t.Fatalf("leg over its amount: want invalid_refund_amount, got %q", why)
	}
	if _, why := refundMain(r2.b, r2.clk, r2.kv, refundEv("e", eventPayload{Amount: 100, OriginalPayments: legs})); why != declineBadRefundAmt {
		t.Fatalf("sum != amount: want invalid_refund_amount, got %q", why)
	}
	many := make([]origPayment, 17)
	if _, why := refundMain(r2.b, r2.clk, r2.kv, refundEv("e", eventPayload{Amount: 1, OriginalPayments: many})); why != declineTooManyLegs {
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
	if _, why := refundMain(rb, r.clk, r.kv, refundEv("e", eventPayload{Amount: 500, OriginalPayments: legs})); why != declineRefundPart {
		t.Fatalf("want refund_partial, got %q", why)
	}
	r2 := newRig(t)
	r2.f.refundCode = 403
	one := []origPayment{{TransactionRef: "a", Amount: 500}}
	if _, why := refundMain(r2.b, r2.clk, r2.kv, refundEv("e", eventPayload{Amount: 100, OriginalPayments: one})); why != declineRefundDenied {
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
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("reversal:auth-1", p)); why != "" {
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

// ---- card 8548: the relay layer ----

func TestPayThenRefundEndToEndThroughTheRelay(t *testing.T) {
	r := newRig(t)
	o := r.pay("evt-sale", termRef, 100, "gbp")
	if !o.approved || o.ref != "gw_pr_1" {
		t.Fatalf("sale: %+v", o)
	}
	// What reached POSLink is its own documented request, built from the
	// manifest's relay op: v3 SALE, the machine's UUID, the store id the cloud
	// added, never the till's registry id.
	if len(r.b.sent) == 0 || !strings.Contains(r.b.sent[0], `"transaction_type":"SALE"`) ||
		!strings.Contains(r.b.sent[0], `"terminal_id":"`+termUUID+`"`) || !strings.Contains(r.b.sent[0], `"store_id":"`+storeTest+`"`) ||
		!strings.Contains(r.b.sent[0], `"currency":"GBP"`) || !strings.Contains(r.b.sent[0], `"epos_instance_id":"universal-till"`) {
		t.Fatalf("start body: %v", r.b.sent)
	}
	r.b.bindRefund(100)
	id, why := refundMain(r.b, r.clk, r.kv, refundEv("evt-refund", eventPayload{Amount: 100, Currency: "GBP",
		OriginalPayments: []origPayment{{TransactionRef: o.ref, Amount: 100}}}))
	if why != "" || id != "rf_1" {
		t.Fatalf("refund: %q %q", id, why)
	}
	last := r.b.sent[len(r.b.sent)-1]
	if !strings.Contains(last, `"transaction_id":"gw_pr_1"`) || !strings.Contains(last, `"amount":100`) {
		t.Fatalf("refund body must name the payment's gateway_payment_id: %s", last)
	}
}

func TestCoreBindingRefusesAnotherAmountNothingCreated(t *testing.T) {
	r := newRig(t)
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "e", Reader: termRef, Amount: 500, Currency: "GBP"}}
	r.b.bindAuthorize(400, "GBP") // core is charging 4.00, not 5.00
	if o := c.run(); o.approved || o.reason != "invalid_amount" {
		t.Fatalf("want invalid_amount, got %+v", o)
	}
	if len(r.f.reqs) != 0 {
		t.Fatal("a refused start reached Teya")
	}
}

func TestRefundPendingRepeatsTheSameRequestUntilFinal(t *testing.T) {
	r := newRig(t)
	r.f.refundPend = 2
	one := []origPayment{{TransactionRef: "gw_pr_1", Amount: 500}}
	id, why := refundMain(r.b, r.clk, r.kv, refundEv("e", eventPayload{Amount: 500, Currency: "GBP", OriginalPayments: one}))
	if why != "" || id == "" {
		t.Fatalf("PENDING then SUCCESS must refund, got %q %q", id, why)
	}
	if len(r.b.keys) != 3 || r.b.keys[0] != r.b.keys[1] || r.b.keys[1] != r.b.keys[2] || len(r.f.refunds) != 1 {
		t.Fatalf("repeats must reuse the key: keys=%v refunds=%d", r.b.keys, len(r.f.refunds))
	}
	r2 := newRig(t)
	r2.f.refundPend = 100
	if _, why := refundMain(r2.b, r2.clk, r2.kv, refundEv("e", eventPayload{Amount: 500, OriginalPayments: one})); why != declineUnknown {
		t.Fatalf("still PENDING is unknown (money may move), got %q", why)
	}
}

func TestRefundWordsAndRefusals(t *testing.T) {
	one := []origPayment{{TransactionRef: "gw_pr_1", Amount: 500}}
	cases := []struct {
		name  string
		setup func(*rig)
		ref   string
		want  string
	}{
		{"FAILURE", func(r *rig) { r.f.refundStatus = "FAILURE" }, "gw_pr_1", declineRefundDenied},
		{"payment not found", func(*rig) {}, "gw_missing", declineRefundDenied},
		{"over core's ceiling", func(r *rig) { r.b.bindRefund(400) }, "gw_pr_1", declineBadRefundAmt},
		{"answer lost after sending", func(r *rig) { r.b.lose = opRefund }, "gw_pr_1", declineUnknown},
		{"not connected", func(r *rig) { r.b.connect = false }, "gw_pr_1", declineRefundNotSent},
	}
	for _, c := range cases {
		r := newRig(t)
		c.setup(r)
		one[0].TransactionRef = c.ref
		if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", eventPayload{Amount: 500, OriginalPayments: one})); why != c.want {
			t.Errorf("%s: want %q, got %q", c.name, c.want, why)
		}
	}
}

func TestRelayRefusalCodes(t *testing.T) {
	for code, want := range map[string]string{
		"provider_unavailable": "offline", "internal_error": "offline",
		"token_unavailable": "provider_unavailable", "rate_limited": "provider_unavailable",
		"binding_mismatch": "invalid_amount", "needs_reconnect": "not_configured", "offline": "offline",
	} {
		if got := relayCode(code); got != want {
			t.Errorf("%s -> %s, want %s", code, got, want)
		}
	}
	// a lost start answer is repeated with the same key, never declined
	if brokerDecline(relayCode("provider_unavailable")) != declineUnknown {
		t.Error("provider_unavailable must stay unknown")
	}
}

func TestReaderRefRoundTripAndRefusals(t *testing.T) {
	ref, ok := readerRef(termUUID)
	if !ok || ref != termRef {
		t.Fatalf("uuid -> %q %v", ref, ok)
	}
	if back, ok := teyaTerminal(ref); !ok || back != termUUID {
		t.Fatalf("back -> %q %v", back, ok)
	}
	if ref, ok := readerRef("T1000"); !ok || ref != "tr_T1000" {
		t.Fatalf("alnum id -> %q %v", ref, ok)
	}
	if back, _ := teyaTerminal("tr_T1000"); back != "T1000" {
		t.Fatal("alnum back")
	}
	for _, bad := range []string{"", "term-001/..", "a b", strings.Repeat("x", 70)} {
		if _, ok := readerRef(bad); ok {
			t.Errorf("%q must not be carried", bad)
		}
	}
	for _, bad := range []string{"term_test_1", "tu_XYZ", "tr_a-b", "../x"} {
		if _, ok := teyaTerminal(bad); ok {
			t.Errorf("%q is not a reader id of this plugin", bad)
		}
	}
}

// Core binds the refund to the tender's payment by the entry's
// connect.relay_refund {op, ref}: it must name a relay op and the field the
// plugin really puts the payment reference in.
func TestManifestEntryDeclaresRelayCustodyAndRefundRef(t *testing.T) {
	raw, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Entries []struct {
			Type   string `json:"type"`
			Key    string `json:"key"`
			Config struct {
				Connect struct {
					Custody     string `json:"custody"`
					RelayRefund struct {
						Op, Ref string
					} `json:"relay_refund"`
				} `json:"connect"`
			} `json:"config"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	ops := manifestRelay(t)
	for _, e := range m.Entries {
		if e.Type != "payment" {
			continue
		}
		c := e.Config.Connect
		if c.Custody != "relay" || c.RelayRefund.Op != opRefund {
			t.Fatalf("entry %s: custody %q refund op %q", e.Key, c.Custody, c.RelayRefund.Op)
		}
		if _, ok := ops[c.RelayRefund.Op]; !ok || ops[c.RelayRefund.Op].Binding != "refund" {
			t.Fatal("the refund op must be a relay op with the refund binding")
		}
		env, _ := toRelay(opRefund, map[string]any{"transaction_ref": "gw_x", "amount_minor": float64(1)})
		if "/"+firstKeyWith(env.Body, "gw_x") != c.RelayRefund.Ref {
			t.Fatalf("relay_refund.ref %q is not where the plugin puts the reference", c.RelayRefund.Ref)
		}
		return
	}
	t.Fatal("no payment entry")
}

func firstKeyWith(m map[string]any, v string) string {
	for k, x := range m {
		if x == v {
			return k
		}
	}
	return ""
}

// slowBroker makes every relay call take `cost` on the fake clock (the till
// bounds one call at 15 s) and loses the reply of the listed ops.
type slowBroker struct {
	*fakeBroker
	clk  *fakeClock
	cost time.Duration
	lost map[string]bool
}

func (s *slowBroker) providerCall(p, op string, in []byte) ([]byte, int32) {
	s.clk.sleep(s.cost)
	if s.lost[op] {
		return errBody("offline"), 20
	}
	return s.fakeBroker.providerCall(p, op, in)
}

// Review P1 (2026-12-17): a lost start is repeated only while a whole relay
// call still fits before the till kills the handler (30 s gate); otherwise the
// outcome is unknown at once, and no further call is made.
func TestLostStartIsNotRepeatedWithoutTimeForAWholeCall(t *testing.T) {
	r := newRig(t)
	sb := &slowBroker{fakeBroker: r.b, clk: r.clk, cost: 15 * time.Second, lost: map[string]bool{opPaymentStart: true}}
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: sb, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "e", Reader: termRef, Amount: 500, Currency: "GBP"}}
	o := c.run()
	if o.approved || o.reason != declineUnknown {
		t.Fatalf("want outcome_unknown, got %+v", o)
	}
	starts := 0
	for _, op := range r.b.log {
		if op == opPaymentStart {
			starts++
		}
	}
	// the fake broker is only reached when the reply is not lost, so count on
	// the clock: two 15 s calls would have pushed it past the gate.
	if starts != 0 {
		t.Fatalf("lost starts must not reach the fake, got %d", starts)
	}
	if got := r.clk.now().Sub(c.start); got > 16*time.Second {
		t.Fatalf("a second 15 s call was made (clock moved %v)", got)
	}
}

// The cancel and every status read are time-checked the same way: with the
// budget used up by slow calls no further call is made.
func TestNoRelayCallIsMadeWithoutTimeForAWholeCall(t *testing.T) {
	r := newRig(t)
	sb := &slowBroker{fakeBroker: r.b, clk: r.clk, cost: 0}
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: sb, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "e", Reader: termRef, Amount: 500, Currency: "GBP"}}
	r.clk.sleep(20 * time.Second) // 20 s gone before the first call
	o := c.run()
	if o.approved || o.reason != declineUnknown {
		t.Fatalf("want outcome_unknown, got %+v", o)
	}
	if len(r.b.log) != 0 {
		t.Fatalf("no call may be made, got %v", r.b.log)
	}
}

// Review P2: core refusing BEFORE it sent anything (host code -2 / -4) is a
// clean refusal, not a lost reply.
func TestHostRefusalCodesAreNothingSentNotUnknown(t *testing.T) {
	for _, rc := range []int32{-2, -4} {
		fb := &rcBroker{rc: rc}
		raw, ok := call(fb, opRefund, map[string]any{"transaction_ref": "gw_1", "amount_minor": 100, "currency": "GBP", "idempotency_key": "k"})
		if !ok || errCode(raw) == "" {
			t.Fatalf("rc %d: want a refusal answer, got ok=%v raw=%s", rc, ok, raw)
		}
		if got := refundDecline(errCode(raw)); got == declineUnknown {
			t.Errorf("rc %d: nothing was sent, must not be unknown", rc)
		}
	}
	if _, ok := call(&rcBroker{rc: -3}, opRefund, map[string]any{"transaction_ref": "gw_1", "amount_minor": 100, "currency": "GBP", "idempotency_key": "k"}); ok {
		t.Error("-3 (internal) stays a lost reply")
	}
}

func TestCoreNoDispatchAnswerIsACleanRefundRefusal(t *testing.T) {
	if got := refundDecline(relayCode("no_dispatch")); got == declineUnknown {
		t.Errorf("no_dispatch (core refused before sending) must not be unknown, got %s", got)
	}
}

type rcBroker struct{ rc int32 }

func (b *rcBroker) providerCall(string, string, []byte) ([]byte, int32) { return nil, b.rc }
