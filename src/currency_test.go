package main

import (
	"strings"
	"testing"
)

// Currency guard (ut-docs#8548, currency review): only the currencies Teya's
// POSLink FAQ "Do you support our currency?" lists AND that this plugin can
// send in 2-decimal minor units: EUR, GBP, CZK. HUF (Teya's unit differs
// between payments and refunds) and ISK (0 decimals) are refused, as is every
// other code. One guard, unsupportedCurrency, used by every path.

var offList = []string{"HUF", "ISK", "RWF", "USD", "CHF", "JPY", "huf", " isk "}

func TestCurrencyGuard_TheList(t *testing.T) {
	for _, c := range []string{"EUR", "GBP", "CZK", "eur", " gbp ", "Czk"} {
		if unsupportedCurrency(c) {
			t.Errorf("%q refused", c)
		}
	}
	for _, c := range append([]string{"", "GB", "GBPX"}, offList...) {
		if !unsupportedCurrency(c) {
			t.Errorf("%q allowed", c)
		}
	}
}

// A NEW sale or card refund in a currency off the list is refused before any
// call: nothing is charged and the answer is not unknown.
func TestCurrencyGuard_ANewStartIsRefusedBeforeAnyCall(t *testing.T) {
	for _, kind := range []string{"", kindRefundCard} {
		for _, cur := range offList {
			r := newRig(t)
			c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
				req: request{Kind: kind, Event: "e", Reader: termRef, Amount: 1000, Currency: cur}}
			o := c.run()
			if o.approved || o.reason != declineCurrency || len(r.b.log) != 0 {
				t.Errorf("%q %q: %+v calls=%v", kind, cur, o, r.b.log)
			}
			if rec := r.kv.m[attemptsKey]; rec != "" && rec != "[]" {
				t.Errorf("%q %q: refused only after an attempt was written: %s", kind, cur, rec)
			}
		}
	}
}

// Fix 1: "Pay again" on an earlier request (made by an older version) settles
// it from Teya's real outcome whatever its currency; the till is never told
// "nothing was charged" for it.
func TestCurrencyGuard_PayAgainSettlesAnEarlierRequestInAnyCurrency(t *testing.T) {
	for _, cur := range []string{"ISK", "HUF", "RWF"} {
		for _, st := range []struct{ status, want string }{{"SUCCESSFUL", ""}, {"FAILED", declineFailed}} {
			r := newRig(t)
			r.f.reqs["pr_9"] = &fakeRequest{ID: "pr_9", Terminal: termUUID, Status: st.status, Amount: 500, Ref: idemKey("ref", "e", "0"), Created: r.clk.now()}
			r.kv.m[attemptsKey] = `[{"e":"e","s":0,"id":"pr_9","at":1}]`
			o := r.pay("e", termRef, 500, cur)
			if st.want == "" && (!o.approved || o.ref != "gw_pr_9") {
				t.Errorf("%s %s: want the paid request, got %+v", cur, st.status, o)
			}
			if st.want != "" && (o.approved || o.reason == declineCurrency) {
				t.Errorf("%s %s: want Teya's own end, got %+v", cur, st.status, o)
			}
		}
		r := newRig(t) // answer lost and Teya unreachable: unknown, never "not charged"
		r.kv.m[attemptsKey] = `[{"e":"e","s":0,"at":1}]`
		r.b.down = true
		if o := r.pay("e", termRef, 500, cur); o.reason != declineUnknown {
			t.Errorf("%s lost start: want outcome_unknown, got %+v", cur, o)
		}
	}
}

// Fix 2: a refund of an earlier payment goes by the sale's own currency; Teya
// uses the original's. EUR, GBP, CZK (or none given) are sent; HUF and every
// other code are refused before any call.
func TestCurrencyGuard_ReferencedRefunds(t *testing.T) {
	for _, c := range []struct{ cur, sent string }{{"GBP", "GBP"}, {"EUR", "EUR"}, {" czk ", "CZK"}, {"", ""}} {
		r := newRig(t)
		p := eventPayload{Amount: 500, Currency: c.cur, OriginalPayments: []origPayment{{TransactionRef: "gw_pr_1", Amount: 1000}}}
		if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e-"+c.sent, p)); why != "" {
			t.Fatalf("%q: refused %q", c.cur, why)
		}
		body := strings.Join(r.b.sent, "\n")
		if c.sent != "" && !strings.Contains(body, `"currency":"`+c.sent+`"`) {
			t.Errorf("%q: sent %s", c.cur, body)
		}
		if c.sent == "" && strings.Contains(body, `"currency"`) {
			t.Errorf("none given: Teya uses the original's, got %s", body)
		}
	}
	for _, cur := range offList {
		r := newRig(t)
		p := eventPayload{Amount: 500, Currency: cur, OriginalPayments: []origPayment{{TransactionRef: "gw_pr_1", Amount: 1000}}}
		if _, why := refundMain(r.b, r.clk, r.kv, refundEv("e-r", p)); why != declineCurrency || len(r.b.log) != 0 {
			t.Errorf("%q: refusal %q calls %v", cur, why, r.b.log)
		}
	}
}

// Fix 3: the code is trimmed and upper-cased when sent.
func TestCurrencyGuard_TheCodeIsSentTrimmedAndUpperCase(t *testing.T) {
	r := newRig(t)
	r.b.bindAuthorize(500, "EUR")
	c := &charger{b: r.b, clk: r.clk, kv: r.kv, start: r.clk.now(),
		req: request{Event: "e", Reader: termRef, Amount: 500, Currency: " eur "}}
	c.run()
	if !strings.Contains(strings.Join(r.b.sent, "\n"), `"currency":"EUR"`) {
		t.Fatalf("sent %v", r.b.sent)
	}
	for _, op := range []string{opPaymentStart, opRefundCard} {
		env, bad := toRelay(op, map[string]any{"terminal_id": termRef, "amount_minor": float64(1), "currency": " gbp ", "idempotency_key": "k"})
		amt, _ := env.Body["requested_amount"].(map[string]any)
		if bad != "" || amt["currency"] != "GBP" {
			t.Errorf("%s: %q %v", op, bad, env.Body)
		}
	}
	env, bad := toRelay(opRefund, map[string]any{"transaction_ref": "gw", "amount_minor": float64(1), "currency": " czk "})
	if bad != "" || env.Body["currency"] != "CZK" {
		t.Errorf("refund: %q %v", bad, env.Body)
	}
}

// The last line before the relay refuses an off-list code on every money op.
func TestCurrencyGuard_TheRelayMappingRefuses(t *testing.T) {
	for _, op := range []string{opPaymentStart, opRefundCard} {
		for _, cur := range append([]string{""}, offList...) {
			m := map[string]any{"terminal_id": termRef, "amount_minor": float64(100), "currency": cur, "idempotency_key": "k"}
			if _, bad := toRelay(op, m); bad != "currency_unsupported" {
				t.Errorf("%s %q: got %q", op, cur, bad)
			}
		}
	}
	for _, cur := range offList {
		if _, bad := toRelay(opRefund, map[string]any{"transaction_ref": "gw", "amount_minor": float64(1), "currency": cur}); bad != "currency_unsupported" {
			t.Errorf("refund %q: %q", cur, bad)
		}
	}
	if _, bad := toRelay(opRefund, map[string]any{"transaction_ref": "gw", "amount_minor": float64(1)}); bad != "" {
		t.Errorf("a refund with no currency refused: %q", bad)
	}
}

// Fix 4: tabs and the customer display refuse an off-list code with no call.
func TestCurrencyGuard_TabsAndDisplay(t *testing.T) {
	for _, cur := range offList {
		r := newRig(t)
		for _, c := range []struct {
			kind string
			p    map[string]any
			code string
		}{
			{"tab", map[string]any{"op": "create", "name": "T", "reference": "r", "currency": cur}, "invalid_tab"},
			{"tab", map[string]any{"op": "update", "tab_id": "x1", "total": 1, "currency": cur}, "invalid_tab"},
			{"tab", map[string]any{"op": "bill", "tab_id": "x1", "reader_id": termRef, "total": 1, "currency": cur}, "invalid_tab"},
			{"display", disp("start", map[string]any{"currency": cur, "total_amount": 1, "lines": []any{}}), "invalid_basket"},
		} {
			before := len(r.b.log)
			wantErr(t, r.extra(c.kind, c.p), c.code)
			if len(r.b.log) != before {
				t.Fatalf("%s %v: a call was made", c.kind, c.p)
			}
		}
	}
}

func TestCurrencyGuard_TabsTakeATrimmedCode(t *testing.T) {
	r := newRig(t)
	wantOK(t, r.extra("tab", map[string]any{"op": "create", "name": "T", "reference": "r", "currency": " eur "}))
	if !strings.Contains(strings.Join(r.b.sent, "\n"), `"currency_code":"EUR"`) {
		t.Fatalf("sent %v", r.b.sent)
	}
}
