package main

// The till's own records (ut-docs#8548, second review): nothing is sent that is
// not written down, and a busy shop never runs out of places.

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---- sales ----

// onSales runs f after each write of the sale records.
func onSales(f func()) func(string) {
	return func(k string) {
		if k == attemptsKey {
			f()
		}
	}
}

func TestSaleThatCannotBeRecordedIsNotSent(t *testing.T) {
	for name, breakIt := range map[string]func(*memKV){
		"refused":       func(k *memKV) { k.refuse = true },
		"not kept":      func(k *memKV) { k.forget = true },
		"overwritten":   func(k *memKV) { k.afterPut = onSales(func() { k.m[attemptsKey] = "[]" }) },
		"damaged after": func(k *memKV) { k.afterPut = onSales(func() { k.m[attemptsKey] = "{" }) },
	} {
		r := newRig(t)
		breakIt(r.kv)
		if o := r.pay("e", termRef, 500, "GBP"); o.reason != "terminal_start_failed" || contains(r.b.log, opPaymentStart) {
			t.Errorf("%s: want nothing sent, got %+v log %v", name, o, r.b.log)
		}
		// an earlier start may be at Teya: still nothing sent, but unknown
		r = newRig(t)
		r.kv.m[attemptsKey] = `[{"e":"e","s":0,"at":1}]`
		breakIt(r.kv)
		if o := r.pay("e", termRef, 500, "GBP"); o.reason != declineUnknown || contains(r.b.log, opPaymentStart) {
			t.Errorf("%s, sent before: want outcome_unknown and nothing sent, got %+v", name, o)
		}
	}
}

func TestNewTryThatCannotBeRecordedIsNotSent(t *testing.T) {
	r := newRig(t)
	r.f.outcome, r.f.reason = "FAILED", "DECLINED_ONLINE"
	_ = r.pay("e", termRef, 500, "GBP")
	r.kv.refuse = true
	// Were it sent, the old record would say "ended" while a request is live.
	if o := r.pay("e", termRef, 500, "GBP"); o.reason != "terminal_start_failed" || len(r.f.reqs) != 1 {
		t.Fatalf("got %+v requests=%d", o, len(r.f.reqs))
	}
}

func TestAnotherSaleWritingAtTheSameMomentDoesNotStopThisOne(t *testing.T) {
	r := newRig(t)
	n := 0
	r.kv.afterPut = onSales(func() {
		if n++; n == 1 {
			r.kv.m[attemptsKey] = `[{"e":"other","s":0,"at":` + strconv.FormatInt(r.clk.now().Unix(), 10) + `}]`
		}
	})
	if o := r.pay("e", termRef, 500, "GBP"); !o.approved {
		t.Fatalf("%+v", o)
	}
	if _, ok := findAttempt(r.kv, "other"); !ok {
		t.Fatal("the other sale was forgotten")
	}
}

// Nothing about THIS call may free a sale whose earlier start may be at Teya.
func TestOpenTryIsSettledBeforeTheReaderIsChecked(t *testing.T) {
	bad := []struct {
		reader, cur string
		amount      int64
	}{{"", "GBP", 500}, {"no such/shape", "GBP", 500}, {termRef, "HUF", 500}, {termRef, "", 500}, {termRef, "GBP", 0}}
	for _, c := range bad {
		for _, rec := range []string{`[{"e":"e","s":0,"at":1}]`, `[{"e":"e","s":0,"id":"pr_9","at":1}]`} {
			r := newRig(t)
			r.kv.m[attemptsKey] = rec
			r.b.down = true
			if o := r.pay("e", c.reader, c.amount, c.cur); o.reason != declineUnknown {
				t.Errorf("%+v %s: want outcome_unknown, got %+v", c, rec, o)
			}
		}
	}
	r := newRig(t) // the reader was removed, the customer had paid
	r.f.reqs["pr_9"] = &fakeRequest{ID: "pr_9", Terminal: termUUID, Status: "SUCCESSFUL", Amount: 500, Ref: idemKey("ref", "e", "0"), Created: r.clk.now()}
	for _, rec := range []string{`[{"e":"e","s":0,"at":1}]`, `[{"e":"e","s":0,"id":"pr_9","at":1}]`} {
		r.kv.m[attemptsKey] = rec
		if o := r.pay("e", "", 500, "GBP"); !o.approved || o.ref != "gw_pr_9" {
			t.Errorf("%s: want the paid request, got %+v", rec, o)
		}
	}
	r = newRig(t)
	if o := r.pay("e", "", 500, "GBP"); o.reason != declineNoReader || len(r.b.log) != 0 {
		t.Fatalf("a first try with no reader is a plain refusal: %+v", o)
	}
}

// openSales records n sales of unknown outcome, made an hour ago.
func (r *rig) openSales(n int, status string) {
	for i := 0; i < n; i++ {
		e := "open-" + strconv.Itoa(i)
		a := attempt{Event: e, At: r.clk.now().Unix()}
		if status != "" {
			a.ID = "pr_" + e
			r.f.reqs[a.ID] = &fakeRequest{ID: a.ID, Terminal: otherRef, Status: status, Amount: 100, Created: r.clk.now()}
		}
		if err := putAttempt(r.kv, a); err != nil {
			panic(err)
		}
	}
	r.clk.sleep(time.Hour)
}

func (r *rig) openCount() int {
	n := 0
	for _, a := range loadAttempts(r.kv) {
		if a.open() {
			n++
		}
	}
	return n
}

// payLong pays on a till that gives the customer 4 minutes.
func (r *rig) payLong(event string) outcome {
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: event, Reader: termRef, Amount: 500, Currency: "GBP", Wait: 285 * time.Second}}
	return c.run()
}

func TestManyUnknownSalesNeverBlockNewOnes(t *testing.T) {
	for _, status := range []string{"SUCCESSFUL", "CANCELLED", ""} { // "": never arrived at Teya
		r := newRig(t)
		r.openSales(maxOpenAttempts, status)
		for i := 0; i < 20; i++ { // a till that gives 30 s looks only when it must
			if o := r.pay("short-"+strconv.Itoa(i), termRef, 500, "GBP"); !o.approved {
				t.Fatalf("%q, sale %d: %+v", status, i, o)
			}
		}
		for i := 0; i < 20; i++ {
			if o := r.payLong("new-" + strconv.Itoa(i)); !o.approved {
				t.Fatalf("%q, sale %d: %+v", status, i, o)
			}
		}
		if n := r.openCount(); n > maxOpenAttempts-20 {
			t.Errorf("%q: each new sale looks one old sale up, %d still open", status, n)
		}
	}
}

func TestOldSalesAreLookedUpBeforePlacesRunShort(t *testing.T) {
	r := newRig(t)
	r.openSales(lookupFrom, "CANCELLED")
	pay := func(e string) {
		if o := r.payLong(e); !o.approved {
			t.Fatalf("%+v", o)
		}
	}
	pay("a")
	if n := r.openCount(); n != lookupFrom-1 {
		t.Fatalf("want one settled, %d open", n)
	}
	r.b.log = nil
	pay("b")
	if r.b.log[0] != opPaymentStart {
		t.Fatalf("few open sales: no extra call before the payment, log %v", r.b.log)
	}
}

// Pay again on the old sale runs while another sale looks it up.
func TestLookupNeverOverwritesANewerRecord(t *testing.T) {
	r := newRig(t)
	r.openSales(lookupFrom, "CANCELLED")
	newer := attempt{Event: "open-0", Seq: 1, ID: "pr_newer", At: r.clk.now().Unix()}
	hb := &hookBroker{fakeBroker: r.b, before: func(op string) {
		if op == opPaymentStatus {
			_ = putAttempt(r.kv, newer)
		}
	}}
	c := &charger{b: hb, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "new", Wait: 285 * time.Second}}
	c.lookupOld()
	if len(r.b.log) == 0 {
		t.Fatal("setup: nothing was looked up")
	}
	if a, _ := findAttempt(r.kv, "open-0"); a != newer {
		t.Fatalf("the newer try was overwritten: %+v", a)
	}
}

func TestShortTillSkipsTheLookupWhenTimeIsShort(t *testing.T) {
	for used, looks := range map[time.Duration]bool{0: true, 3 * time.Second: true, 8 * time.Second: false} {
		r := newRig(t)
		r.openSales(maxOpenAttempts, "CANCELLED")
		c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(), req: request{Event: "new"}}
		r.clk.sleep(used)
		c.lookupOld()
		if (len(r.b.log) > 0) != looks {
			t.Errorf("%v used: looked up = %v, want %v", used, len(r.b.log) > 0, looks)
		}
	}
}

func TestAYoungSaleIsNotLookedUp(t *testing.T) { // it may be running on another machine
	r := newRig(t)
	r.openSales(lookupFrom, "")
	r.clk.sleep(-55 * time.Minute)
	if o := r.payLong("new"); !o.approved || r.b.log[0] != opPaymentStart || r.openCount() != lookupFrom {
		t.Fatalf("%+v log %v", o, r.b.log)
	}
}

// Teya does not answer about one old sale: the next look is at another one.
func TestAnUnansweredLookupDoesNotHoldUpTheOthers(t *testing.T) {
	r := newRig(t)
	r.openSales(maxOpenAttempts, "CANCELLED")
	r.f.reqs["pr_open-0"].Status = "A_NEW_WORD" // no end yet
	for i := 0; i < 5; i++ {
		_ = r.payLong("new-" + strconv.Itoa(i))
	}
	a, ok := findAttempt(r.kv, "open-0")
	if !ok || !a.open() {
		t.Fatalf("a waiting payment was forgotten: %+v %v", a, ok)
	}
	if n := r.openCount(); n > maxOpenAttempts-3 {
		t.Fatalf("%d open", n)
	}
}

func TestSaleIsNeverForgottenWhenTeyaCannotBeAsked(t *testing.T) {
	r := newRig(t)
	r.openSales(maxOpenAttempts, "")
	r.b.down = true
	if o := r.pay("new", termRef, 500, "GBP"); o.reason != "terminal_start_failed" || contains(r.b.log, opPaymentStart) {
		t.Fatalf("no place and no answer: nothing is sent, got %+v", o)
	}
	if n := r.openCount(); n != maxOpenAttempts {
		t.Fatalf("%d of %d left", n, maxOpenAttempts)
	}
	for i := 0; i < 3*maxAttempts; i++ { // finished sales push none out either
		_ = putAttempt(r.kv, attempt{Event: "over-" + strconv.Itoa(i), ID: "x", At: r.clk.now().Unix(), Done: true})
	}
	if n := r.openCount(); n != maxOpenAttempts {
		t.Fatalf("%d of %d left", n, maxOpenAttempts)
	}
}

func TestPayAgainOnASaleTheLookupSettled(t *testing.T) {
	for status, approved := range map[string]bool{"SUCCESSFUL": true, "CANCELLED": false} {
		r := newRig(t)
		r.openSales(maxOpenAttempts, status)
		_ = r.pay("new", termRef, 500, "GBP")
		reqs := len(r.f.reqs)
		o := r.pay("open-0", termRef, 100, "GBP")
		if o.approved != approved || len(r.f.reqs) != reqs || (!approved && o.reason == declineUnknown) {
			t.Errorf("%s: the old request is reported, no new one: %+v", status, o)
		}
	}
}

func TestDroppedSaleIsLogged(t *testing.T) {
	r := newRig(t)
	var log []string
	logHook = func(m string) { log = append(log, m) }
	defer func() { logHook = nil }()
	r.openSales(1, "")
	r.clk.sleep(attemptKeep)
	if o := r.pay("new", termRef, 500, "GBP"); !o.approved {
		t.Fatalf("%+v", o)
	}
	if !strings.Contains(strings.Join(log, "\n"), "never settled") {
		t.Fatalf("a sale was dropped silently: %q", log)
	}
}

func TestFullSaleRecordsFitOneValue(t *testing.T) {
	r := newRig(t)
	id := strings.Repeat("x", 36)
	for i := 0; i < maxOpenAttempts; i++ {
		e := strconv.Itoa(100000+i) + strings.Repeat("e", 58)
		if err := putAttempt(r.kv, attempt{Event: e, ID: id, At: 1700000000, Seq: 10}); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
}

// ---- refunds ----

func fillRefunds(r *rig, state string, at time.Time, n int) {
	for _, k := range refundSlotsOf(refundHash("e")) {
		var l []refundRec
		for i := 0; i < n; i++ {
			l = append(l, refundRec{Hash: "other-" + k + strconv.Itoa(i), State: state, At: at.Unix()})
		}
		b, _ := json.Marshal(l)
		r.kv.m[k] = string(b)
	}
}

func TestRefundPlacesAreSharedNotRefused(t *testing.T) {
	r := newRig(t)
	fillRefunds(r, refundOpen, r.clk.now(), 1)
	if _, why := r.refund("e"); why != "" {
		t.Fatalf("got %q", why)
	}
	for _, k := range refundSlotsOf(refundHash("e")) {
		if !strings.Contains(r.kv.m[k], "other-"+k) {
			t.Fatal("another refund was forgotten")
		}
	}
}

func TestRefundWithNoPlaceAtAllIsNotSent(t *testing.T) {
	r := newRig(t)
	for _, state := range []string{refundOpen, refundDone, refundFailed} {
		fillRefunds(r, state, r.clk.now(), refundsPerSlot)
		if _, why := r.refund("e"); why != declineRefundNotSent || len(r.b.log) != 0 {
			t.Fatalf("%s: refuse and send nothing, got %q", state, why)
		}
	}
	old := r.clk.now().Add(-refundKeep - time.Hour)
	fillRefunds(r, refundOpen, old, refundsPerSlot)
	if _, why := r.refund("e"); why != declineRefundNotSent {
		t.Fatalf("an open refund is never forgotten, got %q", why)
	}
	fillRefunds(r, refundDone, old, refundsPerSlot)
	if _, why := r.refund("e"); why != "" {
		t.Fatalf("finished long ago makes room, got %q", why)
	}
}

func TestABusyShopNeverRunsOutOfRefundPlaces(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 5000; i++ { // in 14 days, none forgotten
		if _, _, err := claimRefund(r.kv, r.clk, "evt-"+strconv.Itoa(i)); err != nil {
			t.Fatalf("refund %d: %v", i, err)
		}
	}
	if len(r.kv.m) > refundSlots || refundSlots > 900 { // the host allows 1,024 keys a plugin and has no delete
		t.Fatalf("%d keys", len(r.kv.m))
	}
	for i := 0; i < 5000; i += 97 {
		if r.refundState("evt-"+strconv.Itoa(i)) != refundOpen {
			t.Fatalf("refund %d was forgotten", i)
		}
	}
}

func TestTwoRefundsAtOnceKeepBothMarks(t *testing.T) {
	other, _ := json.Marshal([]refundRec{{Hash: "other", State: refundOpen, At: 1790000000}})
	slot := refundSlotsOf(refundHash("e"))[0]
	check := func(name string, r *rig) {
		t.Helper()
		r.b.lose = opRefund
		if _, why := r.refund("e"); why != declineUnknown {
			t.Fatal(why)
		}
		if !strings.Contains(r.kv.m[slot], `"other"`) || r.refundState("e") != refundOpen {
			t.Fatalf("%s: both refunds must stay marked: %q / %q", name, r.kv.m[slot], r.refundState("e"))
		}
	}
	r := newRig(t) // it wrote just after us
	r.kv.afterPut = func(k string) {
		if k == slot {
			r.kv.afterPut = nil
			r.kv.m[slot] = string(other)
		}
	}
	check("after our write", r)
	r2 := newRig(t) // it wrote between our look at all the places and our write
	n := 0
	r2.kv.onRead = func(k string) {
		if k == slot {
			if n++; n == 2 {
				r2.kv.m[slot] = string(other)
			}
		}
	}
	check("before our write", r2)
}

func TestFinalFailureStaysRefused(t *testing.T) {
	r := newRig(t)
	r.f.refundStatus = "FAILURE"
	if _, why := r.refund("e"); why != declineRefundDenied || r.refundState("e") != refundFailed {
		t.Fatalf("got %q, state %q", why, r.refundState("e"))
	}
	n := len(r.b.log)
	r.b.down = true // whatever Teya or the line says now
	if _, why := r.refund("e"); why != declineRefundDenied || len(r.b.log) != n {
		t.Fatalf("asked again: want refund_denied and no call, got %q", why)
	}
}

func twoParts() eventPayload {
	a, b := int64(300), int64(200)
	return eventPayload{Amount: 500, Currency: "GBP", OriginalPayments: []origPayment{
		{TransactionRef: "gw_pr_1", Amount: 300, RefundAmount: &a}, {TransactionRef: "gw_pr_2", Amount: 300, RefundAmount: &b}}}
}

// The second part ended FAILURE after the first went through: the refund as a
// whole is not refused, now or later.
func TestFailureOfALaterPartIsNotARefusal(t *testing.T) {
	r := newRig(t)
	n := 0
	hb := &hookBroker{fakeBroker: r.b, before: func(string) {
		if n++; n == 2 {
			r.f.refundStatus = "FAILURE"
		}
	}}
	if _, why := refundMain(hb, r.clk, r.kv, refundEv("e", twoParts())); why != declineRefundPart {
		t.Fatalf("got %q", why)
	}
	if got := r.refundState("e"); got != refundOpen {
		t.Fatalf("a part was refunded, the record says %q", got)
	}
	// Asked again, and now the FIRST part says FAILURE: the other part was sent before.
	if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e", twoParts())); why != declineUnknown || r.refundState("e") != refundOpen {
		t.Fatalf("want outcome_unknown, got %q", why)
	}
}
