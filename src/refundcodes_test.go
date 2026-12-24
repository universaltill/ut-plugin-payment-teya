package main

import "testing"

// The till counts a refund as refused only for the reasons on a fixed list
// (payment-provider-contract.md, "decline_code" of a refund): anything else
// keeps the refund open. The part of that list this plugin uses:
var tillRefusals = map[string]bool{
	"refund_denied": true, "refund_not_sent": true, "unknown_original_payment": true,
	"too_many_original_payments": true, "invalid_refund_amount": true, "currency_unsupported": true,
}

// Till v0.45.0 has it the other way round: these are unknown, all else is refused.
var till0450Unknown = map[string]bool{"outcome_unknown": true, "refund_outcome_unknown": true, "refund_partial": true}

func TestRefundCodesSayWhatTheTillMayDo(t *testing.T) {
	teya := func(status int, code string) func(*rig) {
		return func(r *rig) { r.f.refundCode, r.f.refundErr = status, code }
	}
	relay := func(code string) func(*rig) {
		return func(r *rig) { r.b.refusals = map[string][]string{opRefund: {code}} }
	}
	cases := []struct {
		name  string
		setup func(*rig)
		want  string
	}{
		// Teya's final word
		{"FAILURE", func(r *rig) { r.f.refundStatus = "FAILURE" }, "refund_denied"},
		{"FAILURE after PENDING", func(r *rig) { r.f.refundStatus, r.f.refundPend = "FAILURE", 2 }, "refund_denied"},
		{"400 bad request", teya(400, "BAD_REQUEST"), "refund_denied"},
		{"400 not allowed", teya(400, "TRANSACTION_NOT_ALLOWED"), "refund_denied"},
		{"401", teya(401, "UNAUTHORIZED"), "refund_denied"},
		{"403", teya(403, "FORBIDDEN"), "refund_denied"},
		{"404", teya(404, "TRANSACTION_NOT_FOUND"), "refund_denied"},
		{"422", teya(422, "X"), "refund_denied"},
		{"429", teya(429, "X"), "refund_denied"},
		// nothing left the till or the cloud
		{"relay rate limit", relay("rate_limited"), "refund_not_sent"},
		{"relay no token", relay("token_unavailable"), "refund_not_sent"},
		{"relay bad request", relay("invalid_request"), "refund_not_sent"},
		{"reconnect", relay("needs_reconnect"), "refund_not_sent"},
		{"device role", relay("device_role_forbidden"), "refund_not_sent"},
		{"store token", relay("unauthorized"), "refund_not_sent"},
		{"not this payment", relay("foreign_payment"), "refund_not_sent"},
		{"no dispatch", relay("no_dispatch"), "refund_not_sent"},
		{"mode", relay("mode_mismatch"), "refund_not_sent"},
		{"not connected", func(r *rig) { r.b.connect = false }, "refund_not_sent"},
		{"over the ceiling", relay("binding_mismatch"), "invalid_refund_amount"},
		// any doubt
		{"400 UNKNOWN", teya(400, "UNKNOWN"), "outcome_unknown"},
		{"400 with a code we do not know", teya(400, "SOMETHING_NEW"), "outcome_unknown"},
		{"409 conflict", teya(409, "CONFLICT"), "outcome_unknown"}, // "already refunded": maybe by us
		{"400 with no code", teya(400, "-"), "outcome_unknown"},    // could be UNKNOWN
		{"409 in progress", teya(409, "REQUEST_IN_PROGRESS"), "outcome_unknown"},
		{"400 key reused", teya(400, "IDEMPOTENCY_KEY_REUSED"), "outcome_unknown"},
		{"409 key reused", teya(409, "IDEMPOTENCY_KEY_REUSED"), "outcome_unknown"},
		{"409 with no code", teya(409, "-"), "outcome_unknown"},
		{"408", teya(408, "X"), "outcome_unknown"},
		{"500", teya(500, "INTERNAL_SERVER_ERROR"), "outcome_unknown"},
		{"503", teya(503, "SERVICE_UNAVAILABLE"), "outcome_unknown"},
		{"523", teya(523, "ORIGIN_UNAVAILABLE"), "outcome_unknown"},
		{"cloud got no answer", relay("provider_unavailable"), "outcome_unknown"},
		{"offline", relay("offline"), "outcome_unknown"},
		{"a code we do not know", relay("something_new"), "outcome_unknown"},
		{"still PENDING", func(r *rig) { r.f.refundPend = 100 }, "outcome_unknown"},
		{"a new status word", func(r *rig) { r.f.refundStatus = "A_NEW_WORD" }, "outcome_unknown"},
		{"answer lost", func(r *rig) { r.b.lose = opRefund }, "outcome_unknown"},
		{"no line", func(r *rig) { r.b.down = true }, "outcome_unknown"},
	}
	for _, c := range cases {
		r := newRig(t)
		c.setup(r)
		_, why := r.refund("e")
		if why != c.want {
			t.Errorf("%s: want %s, got %q", c.name, c.want, why)
		}
		if refused := c.want != "outcome_unknown"; tillRefusals[why] != refused || till0450Unknown[why] == refused {
			t.Errorf("%s: %q must be refused=%v on both tills", c.name, why, refused)
		}
	}
}

// A definite 4xx answers only the call it was given to.
func TestRefundDeniedAfterALostAnswerIsUnknown(t *testing.T) {
	r := newRig(t)
	r.b.lose = opRefund
	if _, why := r.refund("e"); why != declineUnknown {
		t.Fatal(why)
	}
	r.f.refundCode, r.f.refundErr = 409, "CONFLICT" // already refunded: by our own first call
	if _, why := r.refund("e"); why != declineUnknown {
		t.Fatalf("want outcome_unknown, got %q", why)
	}
}
