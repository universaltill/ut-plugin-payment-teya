package main

import "testing"

// POSLink, as this plugin uses it, has no call that reads a refund. So the plugin
// cannot check a manager's decision about an unknown refund (closed_refunds,
// ut-docs payment-provider-contract.md): it follows it, and README.md says so.
// This pins what that means: the new refund is a separate one with its own key,
// sent whatever was decided, and never answered from the older one.
func TestANewRefundFollowsTheManagersChoice(t *testing.T) {
	for _, closed := range []string{`[{"refund_id":"e1","decision":"refunded"}]`, `[{"refund_id":"e1","decision":"not_refunded"}]`, `[]`} {
		r := newRig(t)
		r.b.lose = opRefund
		if _, why := r.refund("e1"); why != declineUnknown {
			t.Fatalf("setup: %q", why)
		}
		ev := parseEvent([]byte(`{"id":"e2","type":"payment.teya.refund","payload":{"amount":500,"currency":"GBP",
			"closed_refunds":` + closed + `,"original_payments":[{"transaction_ref":"gw_pr_1","amount":1000,"refunded_amount":0}]}}`))
		first := r.f.refunds[r.b.keys[0]]
		id, why := refundMain(r.b, r.clk, r.kv, ev)
		if why != "" || len(r.f.refunds) != 2 || id == first {
			t.Errorf("%s: %q %q, %d refunds at Teya", closed, id, why, len(r.f.refunds))
		}
		if _, why := r.refund("e1"); why != "" || len(r.f.refunds) != 2 {
			t.Errorf("%s: the first one asked again: %q, %d refunds", closed, why, len(r.f.refunds))
		}
	}
}
