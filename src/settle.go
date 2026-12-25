package main

// Settling what we are not sure about (ut-docs#8548).
//
//   - A refusal only says "nothing was sent" about the call it answers. When an
//     EARLIER call of the same payment or refund may have reached Teya, a later
//     refusal proves nothing: the outcome stays unknown.
//   - A sale whose request id we never got is looked for by our own
//     merchant_reference (GET /poslink/v2/payment-requests, exact match). The
//     query parameter is documented on getPaymentsV2: "merchant_reference:
//     The merchant reference to filter requests by", 1..100 characters
//     (docs.teya.com/apis/poslink/openapi.yaml, saved 2026-12-25 as
//     records/teya/poslink-openapi-2026-12-25.yaml; the older saved copy did
//     not list it). The cloud allows it from Teya seed train C on.
//   - Refunds: refundlog.go. Teya has no call to read a refund: the same key and
//     body is the only safe question.

import (
	"encoding/json"
	"fmt"
)

// ---- a start whose answer we do not have ----

// recoverRequest looks for the payment request this try may have created.
// Found: started=true with its id, to be followed like any other. Not found or
// no answer: outcome_unknown. "Not in the list" is not proof that nothing was
// started, so it never becomes a decline.
func (c *charger) recoverRequest(ref string) (outcome, bool) {
	id, _ := c.findRequest(ref)
	if id == "" {
		return refused(declineUnknown), false
	}
	return c.found(id)
}

// found records the request id and goes on with it like with our own start.
func (c *charger) found(id string) (outcome, bool) {
	if err := putAttempt(c.kv, attempt{Event: c.req.Event, Seq: c.seq, ID: id, At: c.clk.now().Unix(), Kind: c.req.Kind}); err != nil {
		logf("teya: found request not recorded: %v", err)
	}
	return outcome{ref: id}, true
}

// findRequest is the id of the request that carries ref, "" when none is
// known. none is Teya's own no: it searched and has no such request.
func (c *charger) findRequest(ref string) (id string, none bool) {
	if !c.canCall() {
		return "", false
	}
	raw, ok := call(c.b, opPaymentList, map[string]string{"merchant_reference": ref, "limit": "10"})
	if !ok || errCode(raw) != "" {
		return "", false
	}
	return readFound(raw, ref)
}

// readFound reads a payment_list answer. Our reference is unique per try, so
// there is at most one; should Teya list several, a paid one wins.
func readFound(raw []byte, ref string) (id string, none bool) {
	var r struct {
		Empty bool `json:"empty"`
		Items []struct {
			ID     string `json:"id"`
			Ref    string `json:"merchant_reference"`
			Status string `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return "", false
	}
	for _, it := range r.Items {
		// Checked again here: a service that ignored the filter would list the
		// payments of other sales.
		if it.Ref != ref || it.ID == "" {
			continue
		}
		if it.Status == stSuccessful {
			return it.ID, false
		}
		if id == "" {
			id = it.ID
		}
	}
	return id, id == "" && r.Empty
}

// merchantRef is our reference of one try (one payment request).
func (r request) merchantRef(seq int) string {
	if r.Kind == kindRefundCard {
		return idemKey("ref", r.Event, fmt.Sprint(seq), kindRefundCard)
	}
	return idemKey("ref", r.Event, fmt.Sprint(seq))
}
