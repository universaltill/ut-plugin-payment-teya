package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// payment.teya.status against the core contract (ut-docs#6577,
// payment-provider-contract.md section A, Proposed).

func (r *rig) statusOf(p eventPayload) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(statusAnswer(r.b, r.clk, r.kv, p), &m)
	return m
}

func ask(event string, amount, tip int64) eventPayload {
	return eventPayload{Op: "status", Kind: "authorize", AuthorizeRequestID: event, Amount: amount, TipAmount: tip, Currency: "GBP", ReaderID: termRef}
}

func (r *rig) status(event string, amount, tip int64) map[string]any {
	return r.statusOf(ask(event, amount, tip))
}

// put places a finished or waiting request of event at Teya and on this till.
func (r *rig) have(event, status, reason string, amount int64) *fakeRequest {
	q := &fakeRequest{ID: "pr_1", Terminal: termUUID, Status: status, Reason: reason, Amount: amount, Created: r.clk.now()}
	r.f.reqs[q.ID] = q
	_ = putAttempt(r.kv, attempt{Event: event, ID: q.ID})
	return q
}

func TestStatusIsDeclared(t *testing.T) {
	raw, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Hooks []struct {
			Event  string `json:"event"`
			Action string `json:"action"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, h := range m.Hooks {
		if h.Event == "payment.teya.status" && h.Action != "" {
			return
		}
	}
	t.Fatal("payment.teya.status is not declared: the till never asks it")
}

func TestStatusPayloadOfCore(t *testing.T) {
	ev := parseEvent([]byte(`{"id":"x","type":"payment.teya.status","payload":{"op":"status","method":"teya","kind":"capture","authorize_request_id":"e","amount":1250,"tip":150,"currency":"GBP","reader_id":"` + termRef + `"}}`))
	p := ev.Payload
	if p.Kind != "capture" || p.AuthorizeRequestID != "e" || p.Amount != 1250 || p.TipAmount != 150 || p.ReaderID != termRef {
		t.Fatalf("payload = %+v", p)
	}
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
		{"CANCELLED", "CANCELLED_BY_EPOS", "declined", "reader_timeout", ""},
		{"FAILED", "CANCELLED_BY_USER", "cancelled", "cancelled", ""},
		{"FAILED", "DECLINED_ONLINE", "declined", "card_declined", ""},
		{"FAILED", "CONNECTION_ERROR", "declined", "payment_failed", ""},
	}
	for _, c := range cases {
		r := newRig(t)
		r.have("e", c.status, c.reason, 500)
		before := r.kv.puts
		m := r.status("e", 500, 0)
		got := []any{m["outcome"], m["decline_code"], m["progress"]}
		for i, want := range []string{c.outcome, c.code, c.progress} {
			if s, _ := got[i].(string); s != want {
				t.Errorf("%s/%s: field %d = %q, want %q (%v)", c.status, c.reason, i, s, want, m)
			}
		}
		if c.outcome == "approved" && (m["transaction_ref"] != "gw_pr_1" || m["amount"] != float64(500)) {
			t.Errorf("approved needs the refund reference and the asked amount: %v", m)
		}
		if (c.outcome == "pending" && r.kv.puts != before) || len(r.f.reqs) != 1 || contains(r.b.log, opPaymentStart) || contains(r.b.log, opPaymentCancel) {
			t.Errorf("%s: status must change nothing at Teya, and here only close an ended try: puts %d>%d log %v", c.status, before, r.kv.puts, r.b.log)
		}
	}
}

func TestStatusApprovedAmountAndTip(t *testing.T) {
	cases := []struct {
		name          string
		teya, teyaTip int64
		asked, tip    int64
		outcome       string
		wantTip       float64
	}{
		{"no tip", 500, 0, 500, 0, "approved", 0},
		{"the till's tip is inside the amount", 600, 100, 600, 100, "approved", 0},
		{"tip added on the machine", 650, 150, 500, 0, "approved", 150},
		{"till tip and more on the machine", 650, 150, 600, 100, "approved", 50},
		{"less than the sale", 400, 0, 500, 0, "pending", 0},
		{"more than the sale, no tip says why", 700, 0, 500, 0, "pending", 0},
		{"Teya gave no amount", 0, 0, 500, 0, "pending", 0},
		{"the till gave no amount", 500, 0, 0, 0, "pending", 0},
	}
	for _, c := range cases {
		r := newRig(t)
		r.have("e", "SUCCESSFUL", "", c.teya).Tip = c.teyaTip
		m := r.status("e", c.asked, c.tip)
		if m["outcome"] != c.outcome {
			t.Errorf("%s: want %s, got %v", c.name, c.outcome, m)
			continue
		}
		if c.outcome != "approved" {
			continue
		}
		tip, _ := m["tip_amount"].(float64)
		if m["amount"] != float64(c.asked) || tip != c.wantTip {
			t.Errorf("%s: want amount %d tip_amount %v, got %v", c.name, c.asked, c.wantTip, m)
		}
	}
}

func TestStatusOtherKindsArePending(t *testing.T) {
	for _, kind := range []string{"capture", "release", "something"} {
		r := newRig(t)
		r.have("e", "SUCCESSFUL", "", 500)
		p := ask("e", 500, 0)
		p.Kind = kind
		if m := r.statusOf(p); m["outcome"] != "pending" || len(r.b.log) != 0 {
			t.Errorf("%s: this plugin has no holds: pending, no call, got %v", kind, m)
		}
	}
}

// not_found lets the till send the SAME request id again: only Teya's own empty
// answer to a search for our reference may say it.
func TestStatusNotFoundOnlyWhenTeyaSaysSo(t *testing.T) {
	r := newRig(t)
	if m := r.status("e", 500, 0); m["outcome"] != "not_found" {
		t.Fatalf("Teya searched and has nothing: %v", m)
	}
	r = newRig(t)
	_ = putAttempt(r.kv, attempt{Event: "e"}) // the start was lost before Teya got it
	if m := r.status("e", 500, 0); m["outcome"] != "not_found" {
		t.Fatalf("recorded, never arrived: %v", m)
	}
	for _, code := range []string{"invalid_request", "rate_limited", "needs_reconnect", "offline"} {
		r = newRig(t)
		r.b.refusals = map[string][]string{opPaymentList: {code}}
		if m := r.status("e", 500, 0); m["outcome"] != "pending" {
			t.Errorf("%s is no answer from Teya: want pending, got %v", code, m)
		}
	}
	r = newRig(t)
	r.b.down = true
	if m := r.status("e", 500, 0); m["outcome"] != "pending" {
		t.Fatalf("no answer: %v", m)
	}
	if m := newRig(t).status("", 500, 0); m["outcome"] != "pending" {
		t.Fatalf("no request id: %v", m)
	}
}

func TestListWithOtherPaymentsIsNotNotFound(t *testing.T) {
	// A filter that was ignored, or a row this plugin cannot read, proves nothing.
	for _, body := range []string{
		`{"payment_requests":[{"payment_request_id":"x","merchant_reference":"other","terminal_id":"T1","status":"NEW"}]}`,
		`{"payment_requests":[{"payment_request_id":"x","terminal_id":"no such/shape"}]}`,
		`{}`, `{"payment_requests":null}`,
	} {
		out := fromRelay(opPaymentList, 200, json.RawMessage(body))
		if _, none := readFound(out, "ours"); none {
			t.Errorf("%s: read as an empty list", body)
		}
	}
	if _, none := readFound(fromRelay(opPaymentList, 200, json.RawMessage(`{"payment_requests":[]}`)), "ours"); !none {
		t.Error("an empty list is Teya's no")
	}
}

// The till forgot the attempt (only the newest 8 are kept). A later try of the
// same sale may exist, so an ended FIRST try decides nothing.
func TestStatusForgottenAttempt(t *testing.T) {
	for status, want := range map[string]string{"SUCCESSFUL": "approved", "CANCELLED": "pending", "FAILED": "pending", "NEW": "pending"} {
		r := newRig(t)
		r.have("e", status, "", 500).Ref = idemKey("ref", "e", "0")
		r.kv.m[attemptsKey] = "[]"
		if m := r.status("e", 500, 0); m["outcome"] != want {
			t.Errorf("%s: want %s, got %v", status, want, m)
		}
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
	if m := r.status("e", 500, 0); m["outcome"] != "approved" || m["transaction_ref"] != "gw_pr_1" || m["amount"] != float64(500) {
		t.Fatalf("want the paid request, got %v", m)
	}
}

func TestStatusWithUnreadableRecordsIsPending(t *testing.T) {
	r := newRig(t)
	r.kv.m[attemptsKey] = "{damaged"
	if m := r.status("e", 500, 0); m["outcome"] != "pending" || len(r.b.log) != 0 {
		t.Fatalf("the till cannot see which try it was: %v", m)
	}
}

// ---- the look every 3 seconds while authorize runs ----

// lookBroker asks payment.teya.status before every relay call of the running
// authorize, as the till's waiting panel does in between.
type lookBroker struct {
	*rig
	looks []map[string]any
	calls int // relay calls made by looks
	puts  int // storage writes made by looks
}

func (l *lookBroker) providerCall(p, op string, in []byte) ([]byte, int32) {
	raw, rc := l.b.providerCall(p, op, in)
	calls, puts := len(l.b.log), l.kv.puts
	l.looks = append(l.looks, l.status("e", 500, 0))
	l.calls += len(l.b.log) - calls
	l.puts += l.kv.puts - puts
	return raw, rc
}

func TestLooksDuringAuthorizeNeverReachTeyaOrChangeAnything(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 100 * time.Second
	l := &lookBroker{rig: r}
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: l, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "e", Reader: termRef, Amount: 500, Currency: "GBP", Wait: 285 * time.Second}}
	if o := c.run(); !o.approved || o.ref != "gw_pr_1" {
		t.Fatalf("the looks disturbed the payment: %+v", o)
	}
	if l.calls != 0 || l.puts != 0 {
		t.Fatalf("looks made %d relay calls and %d writes, want none", l.calls, l.puts)
	}
	seen := map[string]bool{}
	for _, m := range l.looks {
		if m["outcome"] != "pending" {
			t.Fatalf("a look during authorize decides nothing: %v", m)
		}
		w, _ := m["progress"].(string)
		seen[w] = true
	}
	if !seen["not_on_machine"] {
		t.Fatalf("the panel never heard where the payment is: %v", seen)
	}
}

func TestLookSaysCancellingAfterTheCashiersCancel(t *testing.T) {
	r := newRig(t)
	noteProgress(r.kv, r.clk, "e", "on_machine")
	markCancel(r.kv, "e")
	if m := r.status("e", 500, 0); m["progress"] != "cancelling" || len(r.b.log) != 0 {
		t.Fatalf("got %v", m)
	}
}

func TestStatusAsksTeyaOnceAuthorizeIsOver(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	for _, q := range r.f.reqs { // the customer paid at the last moment
		q.Status = "SUCCESSFUL"
	}
	if m := r.status("e", 500, 0); m["outcome"] != "approved" { // core asks at once
		t.Fatalf("authorize ended, the note must not answer: %v", m)
	}
}

func TestStatusAsksTeyaWhenAuthorizeWasKilled(t *testing.T) {
	r := newRig(t)
	r.have("e", "SUCCESSFUL", "", 500)
	noteProgress(r.kv, r.clk, "e", "on_machine") // and then the till stopped it
	if m := r.status("e", 500, 0); m["outcome"] != "pending" || len(r.b.log) != 0 {
		t.Fatalf("a fresh note answers: %v", m)
	}
	r.clk.sleep(noteLife + time.Second)
	if m := r.status("e", 500, 0); m["outcome"] != "approved" {
		t.Fatalf("an old note is not a running authorize: %v", m)
	}
	noteProgress(r.kv, r.clk, "another sale", "on_machine")
	if m := r.status("e", 500, 0); m["outcome"] != "approved" {
		t.Fatalf("a note of another sale: %v", m)
	}
}

func TestProgressNoteIsWrittenSparingly(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 200 * time.Second
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "e", Reader: termRef, Amount: 500, Currency: "GBP", Wait: 285 * time.Second}}
	if o := c.run(); !o.approved {
		t.Fatalf("%+v", o)
	}
	if r.kv.puts > 35 { // about one in 10 s, never one a poll
		t.Fatalf("%d storage writes for one payment", r.kv.puts)
	}
}

func TestStorageRefusingTheNoteNeverStopsAPayment(t *testing.T) {
	r := newRig(t)
	r.kv.refuseK = progressKey
	if o := r.pay("e", termRef, 500, "GBP"); !o.approved {
		t.Fatalf("%+v", o)
	}
}

// ---- after the verdict (second review M7, M8) ----

func TestPayAfterStatusSaidItEndedIsANewPayment(t *testing.T) {
	for _, st := range []string{"CANCELLED", "FAILED"} {
		r := newRig(t)
		r.have("e", st, "CANCELLED_BY_USER", 500)
		r.f.seq = 1 // pr_1 is taken
		if m := r.status("e", 500, 0); m["outcome"] != "cancelled" {
			t.Fatalf("setup: %v", m)
		}
		if o := r.pay("e", termRef, 500, "GBP"); !o.approved || o.ref == "gw_pr_1" || len(r.f.reqs) != 2 {
			t.Errorf("%s: the till was told, the next Pay is a new payment: %+v requests=%d", st, o, len(r.f.reqs))
		}
		if m := r.status("e", 500, 0); m["outcome"] != "approved" {
			t.Errorf("%s: status is about the new try now: %v", st, m)
		}
	}
}

func TestStatusNeverClosesANewerTry(t *testing.T) {
	r := newRig(t)
	r.have("e", "CANCELLED", "CANCELLED_BY_USER", 500)
	hb := &hookBroker{fakeBroker: r.b, before: func(string) { // Pay starts a new try meanwhile
		_ = putAttempt(r.kv, attempt{Event: "e", Seq: 1, ID: "pr_new"})
	}}
	_ = statusAnswer(hb, r.clk, r.kv, ask("e", 500, 0))
	if a, _ := findAttempt(r.kv, "e"); a.Seq != 1 || a.Done {
		t.Fatalf("the newer try was closed: %+v", a)
	}
}

func TestStatusPaidIsRemembered(t *testing.T) {
	r := newRig(t)
	r.have("e", "SUCCESSFUL", "", 500)
	_ = r.status("e", 500, 0)
	if a, _ := findAttempt(r.kv, "e"); !a.Paid || a.open() {
		t.Fatalf("the till was told it is paid: %+v", a)
	}
}

func TestPayAgainSendsALostCancelAgain(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.cancelWins = 0, true
	r.b.refusals = map[string][]string{opPaymentCancel: {"offline"}} // the cancel at the end of the wait is lost
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	start := r.clk.now()
	if o := r.payLong("e"); o.reason != declineTimeout || len(r.f.reqs) != 1 {
		t.Fatalf("want the old request cancelled, got %+v", o)
	}
	if d := r.clk.now().Sub(start); d > 35*time.Second {
		t.Fatalf("the cashier waited %v for a cancel", d)
	}
	r.f.tapAfter = time.Second
	if o := r.payLong("e"); !o.approved || len(r.f.reqs) != 2 {
		t.Fatalf("then a new payment: %+v", o)
	}
}

func TestPayAgainWithACancelThatNeverEndsIsUnknownSoon(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter = 0
	_ = r.pay("e", termRef, 500, "GBP")
	start := r.clk.now()
	if o := r.payLong("e"); o.reason != declineUnknown || len(r.f.reqs) != 1 {
		t.Fatalf("%+v", o)
	}
	if d := r.clk.now().Sub(start); d > 35*time.Second {
		t.Fatalf("waited %v", d)
	}
}

// New sale: the till asks .cancel for a payment whose start answer was lost.
func TestCancelFindsALostStartWhenNoAuthorizeRuns(t *testing.T) {
	r := newRig(t)
	r.f.tapAfter, r.f.cancelWins = 0, true
	r.b.refusals = map[string][]string{opPaymentStart: {"", "offline"}}
	r.b.lose = opPaymentStart
	_ = r.pay("e", termRef, 500, "GBP")
	var m map[string]string
	_ = json.Unmarshal(cancelAnswer(r.b, r.clk, r.kv, eventPayload{AuthorizeRequestID: "e"}), &m)
	if m["outcome"] != cancelRequested || !contains(r.b.log, opPaymentCancel) {
		t.Fatalf("got %v log %v", m, r.b.log)
	}
}
