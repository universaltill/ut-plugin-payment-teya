package main

// The flows beyond sale / refund / readers / pairing (matrix card #8547):
// tip, unreferenced card refund, receipt text, customer display, print on the
// machine, store config, store read, Pay at Table tabs. Run against the fake
// POSLink's DOCUMENTED shapes; none of it is sandbox-proven.

import (
	"encoding/json"
	"strings"
	"testing"
)

func (r *rig) extra(kind string, p map[string]any) map[string]any {
	j, _ := json.Marshal(p) // the host hands the plugin decoded JSON, never Go ints
	var dec map[string]any
	_ = json.Unmarshal(j, &dec)
	out := extraAnswer(r.b, kind, dec)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		panic("bad json " + string(out))
	}
	return m
}

func wantErr(t *testing.T, m map[string]any, code string) {
	t.Helper()
	if m["ok"] != false || m["error"] != code {
		t.Fatalf("want error %q, got %v", code, m)
	}
}

func wantOK(t *testing.T, m map[string]any) {
	t.Helper()
	if m["ok"] != true {
		t.Fatalf("want ok, got %v", m)
	}
}

// capture the log: nothing Teya-shaped may reach it.
func captureLog(t *testing.T) *[]string {
	var l []string
	logHook = func(m string) { l = append(l, m) }
	t.Cleanup(func() { logHook = nil })
	return &l
}

func noLeak(t *testing.T, log []string, secrets ...string) {
	t.Helper()
	for _, line := range log {
		for _, s := range secrets {
			if s != "" && strings.Contains(line, s) {
				t.Fatalf("log leaks %q: %s", s, line)
			}
		}
	}
}

// ---- tip ----

func TestTipIsSentOnTheStart(t *testing.T) {
	r := newRig(t)
	r.b.bindAuthorize(1000, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "e-tip", Reader: termRef, Amount: 1000, Currency: "GBP", Tip: 150}}
	o := c.run()
	if !o.approved || o.tip != 0 { // our 150 is inside the amount: nothing extra to report
		t.Fatalf("want approved with no extra tip, got %+v", o)
	}
	if !strings.Contains(strings.Join(r.b.sent, "|"), `"tip":150`) {
		t.Fatalf("tip not sent: %v", r.b.sent)
	}
}

// Amount is inclusive of the tip (Teya spec): a tip already inside the amount is
// never reported back as an extra tip (core adds a reported tip on top), only a
// tip the customer added on the machine beyond ours is.
func TestTipAlreadyInTheAmountIsNotReportedTwice(t *testing.T) {
	r := newRig(t)
	r.b.bindAuthorize(1000, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "e-tip3", Reader: termRef, Amount: 1000, Currency: "GBP", Tip: 150}}
	o := c.run()
	if !o.approved || o.tip != 0 {
		t.Fatalf("our own tip must not come back as an extra tip, got %+v", o)
	}
	if !strings.Contains(strings.Join(r.b.sent, "|"), `"amount":1000`) {
		t.Fatalf("amount must stay the tender total (inclusive of the tip): %v", r.b.sent)
	}
}

func TestTipAddedOnTheMachineBeyondOursIsReportedOnce(t *testing.T) {
	r := newRig(t)
	r.f.tip = 200
	r.b.bindAuthorize(1000, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "e-tip4", Reader: termRef, Amount: 1000, Currency: "GBP", Tip: 150}}
	if o := c.run(); !o.approved || o.tip != 50 {
		t.Fatalf("want an extra tip of 50, got %+v", o)
	}
}

func TestTipLargerThanTheAmountIsRefusedNothingSent(t *testing.T) {
	r := newRig(t)
	r.b.bindAuthorize(1000, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "e-tip5", Reader: termRef, Amount: 1000, Currency: "GBP", Tip: 1001}}
	if o := c.run(); o.approved || o.reason != declineInvalidAmt || len(r.f.reqs) != 0 {
		t.Fatalf("got %+v reqs=%d", o, len(r.f.reqs))
	}
}

func TestNegativeTipIsRefusedNothingSent(t *testing.T) {
	r := newRig(t)
	r.b.bindAuthorize(1000, "GBP")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "e-tip2", Reader: termRef, Amount: 1000, Currency: "GBP", Tip: -1}}
	if o := c.run(); o.approved || o.reason != declineInvalidAmt || len(r.f.reqs) != 0 {
		t.Fatalf("got %+v reqs=%d", o, len(r.f.reqs))
	}
}

// ---- receipt text ----

func TestApprovedSaleCarriesTheCardSlipText(t *testing.T) {
	r := newRig(t)
	o := r.pay("e-slip", termRef, 1000, "GBP")
	if !o.approved || !strings.Contains(o.receipt, "MERCHANT COPY") {
		t.Fatalf("want slip text, got %+v", o)
	}
}

func TestSlipTextFailureNeverChangesTheOutcome(t *testing.T) {
	r := newRig(t)
	r.b.lose = opReceiptText
	o := r.pay("e-slip2", termRef, 1000, "GBP")
	if !o.approved || o.receipt != "" {
		t.Fatalf("a lost slip must leave a paid sale paid: %+v", o)
	}
}

func TestCleanSlipBoundsAndStripsControlChars(t *testing.T) {
	got := cleanSlip("A\x00B\x1b[31m\r\nC\tD" + strings.Repeat("x", 5000))
	if strings.ContainsAny(got, "\x00\x1b\r") || len(got) > 4096 || !strings.HasPrefix(got, "AB[31m\nC\tD") {
		t.Fatalf("got %q", got[:30])
	}
}

// ---- unreferenced card refund ----

func (r *rig) refundCard(event string, amount int64) outcome {
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Kind: kindRefundCard, Event: event, Reader: termRef, Amount: amount, Currency: "GBP"}}
	return c.run()
}

func TestCardRefundIsARefundRequestOnTheMachine(t *testing.T) {
	r := newRig(t)
	r.b.bindRefund(5000)
	o := r.refundCard("e-rc", 1200)
	if !o.approved || o.ref == "" {
		t.Fatalf("got %+v", o)
	}
	if got := strings.Join(r.b.sent, "|"); !strings.Contains(got, `"transaction_type":"REFUND"`) || !strings.Contains(got, `"tip":0`) {
		t.Fatalf("sent %s", got)
	}
	for _, rq := range r.f.reqs {
		if rq.Type != "REFUND" {
			t.Fatalf("type %s", rq.Type)
		}
	}
	if o.receipt != "" {
		// the slip is fetched for a sale only: [U] the REFUND slip text is not documented
		t.Fatalf("no slip for a card refund: %q", o.receipt)
	}
}

func TestCardRefundOverTheCoreCeilingMakesNothing(t *testing.T) {
	r := newRig(t)
	r.b.bindRefund(1000)
	o := r.refundCard("e-rc2", 5000)
	if o.approved || o.reason != declineInvalidAmt || len(r.f.reqs) != 0 {
		t.Fatalf("got %+v reqs=%d", o, len(r.f.reqs))
	}
}

func TestCardRefundCancelledOrFailedIsNotApproved(t *testing.T) {
	r := newRig(t)
	r.b.bindRefund(5000)
	r.f.outcome, r.f.reason = "FAILED", "CARD_DECLINED"
	if o := r.refundCard("e-rc3", 100); o.approved {
		t.Fatalf("%+v", o)
	}
}

func TestCardRefundNoAnswerIsUnknownNeverGuessed(t *testing.T) {
	r := newRig(t)
	r.b.bindRefund(5000)
	r.b.down = true
	if o := r.refundCard("e-rc4", 100); o.approved || o.reason != declineUnknown {
		t.Fatalf("%+v", o)
	}
}

func TestCardRefundKeyDiffersFromASaleOfTheSameEvent(t *testing.T) {
	r := newRig(t)
	r.b.bindRefund(5000)
	r.refundCard("e-same", 100)
	if len(r.b.keys) != 1 || r.b.keys[0] == idemKey("e-same", "0") {
		t.Fatalf("a card refund must never share a sale's key: %v", r.b.keys)
	}
}

// ---- customer display ----

func basketOf(n int) map[string]any {
	lines := []any{}
	for i := 0; i < n; i++ {
		lines = append(lines, map[string]any{"name": "Iced mocha Medium", "quantity": 2, "unit_gross_price_amount": 650,
			"line_total_amount": 1300, "modifiers": []any{map[string]any{"name": "Oat milk", "unit_gross_price_amount": 50}},
			"customer_name": "Jane Roe"}) // not a Teya field: must never be forwarded
	}
	return map[string]any{"currency": "gbp", "lines": lines, "total_amount": 1300 * n}
}

func disp(op string, b map[string]any) map[string]any {
	return map[string]any{"op": op, "reader_id": termRef, "basket_reference": "ORDER-1", "basket": b}
}

func TestDisplayStartUpdateReadClear(t *testing.T) {
	r := newRig(t)
	wantOK(t, r.extra("display", disp("start", basketOf(1))))
	if r.f.ex().displays[termUUID].Ref != "ORDER-1" {
		t.Fatal("not held")
	}
	wantOK(t, r.extra("display", disp("update", basketOf(2))))
	m := r.extra("display", disp("get", nil))
	wantOK(t, m)
	if m["basket_reference"] != "ORDER-1" {
		t.Fatalf("%v", m)
	}
	wantOK(t, r.extra("display", map[string]any{"op": "clear", "reader_id": termRef}))
	if len(r.f.ex().displays) != 0 {
		t.Fatal("not cleared")
	}
	// the clear of nothing is still fine (204 always)
	wantOK(t, r.extra("display", map[string]any{"op": "clear", "reader_id": termRef}))
}

func TestDisplaySendsOnlyDocumentedFieldsAndUpperCurrency(t *testing.T) {
	r := newRig(t)
	log := captureLog(t)
	wantOK(t, r.extra("display", disp("start", basketOf(1))))
	sent := strings.Join(r.b.sent, "|")
	if strings.Contains(sent, "Jane") || strings.Contains(sent, "customer_name") || !strings.Contains(sent, `"currency":"GBP"`) ||
		!strings.Contains(sent, `"epos_instance_id":"universal-till"`) {
		t.Fatalf("sent %s", sent)
	}
	noLeak(t, *log, "Oat milk", termUUID, "ORDER-1")
}

func TestDisplayRepeatIsIdempotentChangeGetsAFreshKey(t *testing.T) {
	r := newRig(t)
	wantOK(t, r.extra("display", disp("start", basketOf(1))))
	wantOK(t, r.extra("display", disp("start", basketOf(1))))  // same body, same key: no 409
	wantOK(t, r.extra("display", disp("update", basketOf(2)))) // other body: other key
	if len(r.b.keys) != 3 || r.b.keys[0] != r.b.keys[1] || r.b.keys[1] == r.b.keys[2] {
		t.Fatalf("keys %v", r.b.keys)
	}
}

func TestDisplayErrorsAreNamed(t *testing.T) {
	r := newRig(t)
	wantErr(t, r.extra("display", disp("update", basketOf(1))), "basket_not_found") // 404 DISPLAY_NOT_FOUND
	wantOK(t, r.extra("display", disp("start", basketOf(1))))
	other := disp("update", basketOf(1))
	other["basket_reference"] = "ORDER-2"
	wantErr(t, r.extra("display", other), "basket_replaced") // 409 BASKET_REFERENCE_MISMATCH
	r.f.ex().displayBusy = true
	wantErr(t, r.extra("display", disp("start", basketOf(1))), "in_progress")
}

func TestDisplayValidatesBeforeAnyCall(t *testing.T) {
	r := newRig(t)
	bad := func(m map[string]any, code string) {
		before := len(r.b.log)
		wantErr(t, r.extra("display", m), code)
		if len(r.b.log) != before {
			t.Fatalf("%s: a call was made", code)
		}
	}
	bad(map[string]any{"op": "start", "reader_id": "nope", "basket_reference": "O", "basket": basketOf(1)}, "invalid_reader")
	bad(disp("start", basketOf(201)), "invalid_basket")
	bad(disp("start", map[string]any{"currency": "GB", "lines": []any{}, "total_amount": 0}), "invalid_basket")
	bad(disp("start", map[string]any{"currency": "GBP", "lines": []any{}}), "invalid_basket") // no total
	bad(disp("start", map[string]any{"currency": "GBP", "total_amount": -1, "lines": []any{}}), "invalid_basket")
	bad(disp("start", map[string]any{"currency": "GBP", "total_amount": 1, "lines": []any{
		map[string]any{"name": "", "quantity": 1, "unit_gross_price_amount": 1, "line_total_amount": 1}}}), "invalid_basket")
	bad(disp("start", map[string]any{"currency": "GBP", "total_amount": 1, "lines": []any{
		map[string]any{"name": "x", "quantity": 0, "unit_gross_price_amount": 1, "line_total_amount": 1}}}), "invalid_basket")
	noRef := disp("start", basketOf(1))
	noRef["basket_reference"] = ""
	bad(noRef, "invalid_basket")
	bad(map[string]any{"op": "weird", "reader_id": termRef}, "unsupported_op")
}

func TestDisplayLongNamesAreCutNotRefused(t *testing.T) {
	r := newRig(t)
	b := basketOf(1)
	b["lines"].([]any)[0].(map[string]any)["name"] = strings.Repeat("n", 300)
	wantOK(t, r.extra("display", disp("start", b)))
	if strings.Contains(strings.Join(r.b.sent, "|"), strings.Repeat("n", 101)) {
		t.Fatal("name not cut to 100")
	}
}

func TestDisplayBrokerDownIsOffline(t *testing.T) {
	r := newRig(t)
	r.b.down = true
	wantErr(t, r.extra("display", disp("start", basketOf(1))), "offline")
}

// ---- print on the machine ----

func rowsOf(texts ...string) []any {
	out := []any{}
	for _, s := range texts {
		out = append(out, map[string]any{"kind": "text", "text": s, "align": "center", "bold": true})
	}
	return append(out, map[string]any{"kind": "divider"}, map[string]any{"kind": "spacer"})
}

func TestPrintSendsTextRowsAndReadsTheStatus(t *testing.T) {
	r := newRig(t)
	m := r.extra("print", map[string]any{"op": "print", "reader_id": termRef, "rows": rowsOf("Thank you", "Total 10.00")})
	wantOK(t, m)
	id, _ := m["receipt_id"].(string)
	if id == "" || len(r.f.ex().prints) != 1 {
		t.Fatalf("%v prints=%d", m, len(r.f.ex().prints))
	}
	pm := r.f.ex().prints[0]["print_model"].(map[string]any)["rows"].([]any)
	if len(pm) != 4 || pm[0].(map[string]any)["type"] != "Items" || pm[2].(map[string]any)["type"] != "Divider" || pm[3].(map[string]any)["type"] != "Spacer" {
		t.Fatalf("rows %v", pm)
	}
	st := r.extra("print", map[string]any{"op": "status", "receipt_id": id})
	wantOK(t, st)
	if st["status"] != "PRINTED" {
		t.Fatalf("%v", st)
	}
	r.f.ex().printStatus = "FAILED"
	if st := r.extra("print", map[string]any{"op": "status", "receipt_id": id}); st["status"] != "FAILED" {
		t.Fatalf("%v", st)
	}
}

func TestPrintValidatesBeforeAnyCall(t *testing.T) {
	r := newRig(t)
	many := []any{}
	for i := 0; i < 151; i++ {
		many = append(many, map[string]any{"kind": "text", "text": "x"})
	}
	for name, p := range map[string]map[string]any{
		"too many rows": {"op": "print", "reader_id": termRef, "rows": many},
		"no rows":       {"op": "print", "reader_id": termRef, "rows": []any{}},
		"empty text":    {"op": "print", "reader_id": termRef, "rows": []any{map[string]any{"kind": "text", "text": ""}}},
		"unknown kind":  {"op": "print", "reader_id": termRef, "rows": []any{map[string]any{"kind": "image"}}},
		"bad align":     {"op": "print", "reader_id": termRef, "rows": []any{map[string]any{"kind": "text", "text": "a", "align": "MIDDLE"}}},
		"bad reader":    {"op": "print", "reader_id": "x", "rows": rowsOf("a")},
		"bad receipt":   {"op": "status", "receipt_id": "a/b"},
	} {
		before := len(r.b.log)
		if m := r.extra("print", p); m["ok"] != false || len(r.b.log) != before {
			t.Fatalf("%s: %v", name, m)
		}
	}
}

func TestPrintLostReplyIsNotRepeatedNeverADoublePrintByGuess(t *testing.T) {
	r := newRig(t)
	r.b.lose = opReceiptPrint
	wantErr(t, r.extra("print", map[string]any{"op": "print", "reader_id": termRef, "rows": rowsOf("a")}), "offline")
	if len(r.f.ex().prints) != 1 || len(r.b.log) != 1 {
		t.Fatalf("prints=%d calls=%v: a print has no idempotency key, so it is never repeated", len(r.f.ex().prints), r.b.log)
	}
}

func TestPrintRowTextIsNeverLogged(t *testing.T) {
	r := newRig(t)
	log := captureLog(t)
	r.extra("print", map[string]any{"op": "print", "reader_id": termRef, "rows": rowsOf("SECRET LINE")})
	noLeak(t, *log, "SECRET LINE", termUUID)
}

// ---- store config ----

func TestConfigSetsOnlyPayAtTableSwitch(t *testing.T) {
	r := newRig(t)
	wantOK(t, r.extra("config", map[string]any{"key": "PAT_ENABLED", "value": "true"}))
	if r.f.ex().configs["PAT_ENABLED"] != "true" {
		t.Fatal("not set")
	}
	wantOK(t, r.extra("config", map[string]any{"key": "PAT_ENABLED", "value": false}))
	if r.f.ex().configs["PAT_ENABLED"] != "false" {
		t.Fatal("bool not set")
	}
	for _, p := range []map[string]any{
		{"key": "OTHER", "value": "true"}, {"key": "PAT_ENABLED", "value": "yes"}, {"key": "../x", "value": "true"}, {"key": "PAT_ENABLED"},
	} {
		before := len(r.b.log)
		if m := r.extra("config", p); m["ok"] != false || len(r.b.log) != before {
			t.Fatalf("%v: %v", p, m)
		}
	}
}

// ---- store read ----

func TestStoreReadGivesTheNameOnly(t *testing.T) {
	r := newRig(t)
	m := r.extra("store", map[string]any{})
	wantOK(t, m)
	if m["name"] != "Test Store" {
		t.Fatalf("%v", m)
	}
	if j, _ := json.Marshal(m); strings.Contains(string(j), "Leeds") || strings.Contains(string(j), "Street") {
		t.Fatalf("address leaked: %s", j)
	}
}

func TestStoreReadToleratesAListAndNeverGuessesAmongSeveral(t *testing.T) {
	r := newRig(t)
	r.f.ex().storeRaw = map[string]any{"stores": []any{map[string]any{"id": "a", "name": "Only"}}}
	if m := r.extra("store", map[string]any{}); m["name"] != "Only" {
		t.Fatalf("%v", m)
	}
	r.f.ex().storeRaw = map[string]any{"stores": []any{map[string]any{"name": "A"}, map[string]any{"name": "B"}}}
	if m := r.extra("store", map[string]any{}); m["ok"] != true || m["name"] != "" {
		t.Fatalf("%v", m)
	}
}

// ---- tabs ----

func newTab(t *testing.T, r *rig, ref string) string {
	t.Helper()
	m := r.extra("tab", map[string]any{"op": "create", "name": "Table 4", "reference": ref, "currency": "gbp"})
	wantOK(t, m)
	id, _ := m["tab_id"].(string)
	if id == "" {
		t.Fatalf("%v", m)
	}
	return id
}

func TestTabLifecycle(t *testing.T) {
	r := newRig(t)
	id := newTab(t, r, "SALE-1")
	if again := newTab(t, r, "SALE-1"); again != id || len(r.f.ex().tabs) != 1 {
		t.Fatalf("the same reference must replay the same tab, not make a second")
	}
	m := r.extra("tab", map[string]any{"op": "update", "tab_id": id, "total": 2500, "currency": "GBP", "name": "Table 4A",
		"items": []any{map[string]any{"name": "Pie", "quantity": 1, "amount": 2500}}})
	wantOK(t, m)
	g := r.extra("tab", map[string]any{"op": "get", "tab_id": id})
	wantOK(t, g)
	if g["status"] != "OPEN" || g["total"].(float64) != 2500 || g["remaining"].(float64) != 2500 || g["name"] != "Table 4A" {
		t.Fatalf("%v", g)
	}
	l := r.extra("tab", map[string]any{"op": "list", "status": "OPEN", "limit": 20})
	wantOK(t, l)
	if len(l["tabs"].([]any)) != 1 || l["next"] == "" {
		t.Fatalf("%v", l)
	}
	wantOK(t, r.extra("tab", map[string]any{"op": "bill", "tab_id": id, "reader_id": termRef, "total": 2500, "currency": "GBP", "rows": rowsOf("Pie 25.00")}))
	if r.f.ex().tabs[id].Bill == nil {
		t.Fatal("bill not held")
	}
	wantOK(t, r.extra("tab", map[string]any{"op": "error", "tab_id": id, "reader_id": termRef, "code": "TABLE_NOT_FOUND", "message": "No such table"}))
	wantOK(t, r.extra("tab", map[string]any{"op": "close", "tab_id": id}))
	wantErr(t, r.extra("tab", map[string]any{"op": "close", "tab_id": id}), "tab_state")
}

func TestTabErrorsAndValidation(t *testing.T) {
	r := newRig(t)
	wantErr(t, r.extra("tab", map[string]any{"op": "get", "tab_id": "00000000-0000-4000-8000-0000000b9999"}), "not_found")
	for name, p := range map[string]map[string]any{
		"create no ref":    {"op": "create", "name": "T", "currency": "GBP"},
		"create no name":   {"op": "create", "reference": "r", "currency": "GBP"},
		"create bad cur":   {"op": "create", "name": "T", "reference": "r", "currency": "GB"},
		"bad id":           {"op": "get", "tab_id": "a/b"},
		"bad error code":   {"op": "error", "tab_id": "x1", "reader_id": termRef, "code": "WHATEVER", "message": "m"},
		"error no msg":     {"op": "error", "tab_id": "x1", "reader_id": termRef, "code": "EPOS_ERROR"},
		"bill no total":    {"op": "bill", "tab_id": "x1", "reader_id": termRef, "currency": "GBP"},
		"bill bad reader":  {"op": "bill", "tab_id": "x1", "reader_id": "z", "total": 1, "currency": "GBP"},
		"update 101 items": {"op": "update", "tab_id": "x1", "total": 1, "currency": "GBP", "items": make([]any, 101)},
		"list bad status":  {"op": "list", "status": "a b"},
		"list bad cursor":  {"op": "list", "after": "a b"},
		"unknown op":       {"op": "nope"},
	} {
		before := len(r.b.log)
		if m := r.extra("tab", p); m["ok"] != false || len(r.b.log) != before {
			t.Fatalf("%s: %v (calls %v)", name, m, r.b.log[before:])
		}
	}
}

func TestTabCloseWhilePayingIsNamed(t *testing.T) {
	r := newRig(t)
	id := newTab(t, r, "SALE-2")
	r.f.ex().tabs[id].Status = "PAYING"
	wantErr(t, r.extra("tab", map[string]any{"op": "close", "tab_id": id}), "tab_state")
}

func TestTabIdsAndNamesAreNeverLogged(t *testing.T) {
	r := newRig(t)
	log := captureLog(t)
	id := newTab(t, r, "SALE-3")
	r.extra("tab", map[string]any{"op": "close", "tab_id": id})
	noLeak(t, *log, id, "Table 4", "SALE-3")
}

// ---- cross-cutting ----

func TestEveryExtraOpIsDeclaredWithNoUrlAndOnlySeededOnesInTheManifest(t *testing.T) {
	seeded := manifestRelay(t)
	for op := range unseededRelay(t) {
		if _, ok := seeded[op]; ok {
			t.Fatalf("unseeded op %s is in the manifest", op)
		}
	}
	ops := testRelay(t)
	raw, _ := json.Marshal(ops)
	if strings.Contains(string(raw), "http") {
		t.Fatalf("a relay op names a host: %s", raw)
	}
	for _, op := range []string{opRefundCard, opReceiptText, opDisplayStart, opDisplayUpdate, opDisplayGet, opDisplayClear, opReceiptPrint,
		opReceiptStatus, opConfigSet, opStoreGet, opTabCreate, opTabList, opTabGet, opTabUpdate, opTabClose, opTabBill, opTabError} {
		s, ok := ops[op]
		if !ok {
			t.Fatalf("op %s missing from the manifest and the unseeded list", op)
		}
		if !strings.HasPrefix(s.Path, "/poslink/") {
			t.Fatalf("%s path %s", op, s.Path)
		}
	}
	// a refund of money needs core's binding, the tip never replaces the amount's
	if ops[opRefundCard].Binding != "refund" || ops[opPaymentStart].Binding != "authorize" {
		t.Fatal("bindings")
	}
	// only the main till moves money out or changes the store
	for _, op := range []string{opRefundCard, opConfigSet} {
		if r := ops[op]; len(r.Roles) != 1 {
			t.Fatalf("%s roles %v", op, r.Roles)
		}
	}
}

func TestExtraAnswerRefusesAnUnknownKind(t *testing.T) {
	r := newRig(t)
	wantErr(t, r.extra("who", map[string]any{}), "unsupported_op")
}

// A body the cloud's connect block would refuse (body_max 16384) is refused
// here first, before any call, for every array-bearing op.
func TestOversizeRelayBodyIsRefusedBeforeAnyCall(t *testing.T) {
	r := newRig(t)
	// 200 lines, each with a 100-character name and 20 modifiers: far over 16 KiB.
	long := strings.Repeat("x", 100)
	mods := make([]any, 20)
	for i := range mods {
		mods[i] = map[string]any{"name": long, "unit_gross_price_amount": 1}
	}
	lines := make([]any, 200)
	for i := range lines {
		lines[i] = map[string]any{"name": long, "quantity": 1, "unit_gross_price_amount": 1, "line_total_amount": 1, "modifiers": mods}
	}
	before := len(r.b.log)
	big := disp("start", map[string]any{"currency": "GBP", "total_amount": 1, "lines": lines})
	wantErr(t, r.extra("display", big), "too_large")
	if len(r.b.log) != before {
		t.Fatalf("a call was made for an oversize basket: %v", r.b.log[before:])
	}
	// A normal basket still goes through.
	wantOK(t, r.extra("display", disp("start", basketOf(5))))
}
