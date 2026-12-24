package main

// Settling what we are not sure about (ut-docs#8548).
//
//   - A refusal only says "nothing was sent" about the call it answers. When an
//     EARLIER call of the same payment or refund may have reached Teya, a later
//     refusal proves nothing: the outcome stays unknown.
//   - A sale whose request id we never got is looked for by our own
//     merchant_reference (GET /poslink/v2/payment-requests, exact match).
//   - Refunds: refundlog.go. Teya has no call to read a refund: the same key and
//     body is the only safe question.
//   - payment.teya.status reads the verdict of one authorize call and changes
//     nothing.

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

// ---- payment.teya.status ----

// statusAnswer is the stdout JSON of payment.teya.status (ADR-0201 s3, card
// ut-docs#6577): the verdict of the authorize call authorize_request_id, whose
// amount and tip the till sends along. outcome is approved, declined, cancelled
// or pending. "pending" is every case without a final word from Teya; progress
// then says where the request is, when Teya said so:
//
//	not_on_machine  Teya has it, the machine has not taken it (is it on, online,
//	                in Integrated mode?)
//	on_machine      the customer or the cashier is busy on the machine
//	cancelling      a cancel was asked and is not confirmed
//
// Read-only: it never starts or cancels a request and writes nothing.
func statusAnswer(b brokerAPI, clk clock, kv kvStore, p eventPayload) []byte {
	out := func(m map[string]any) []byte {
		j, _ := json.Marshal(m)
		return j
	}
	pending := func(progress string) []byte {
		m := map[string]any{"outcome": "pending"}
		if progress != "" {
			m["progress"] = progress
		}
		return out(m)
	}
	a, ok := findAttempt(kv, p.AuthorizeRequestID)
	if !ok || p.Amount <= 0 {
		return pending("")
	}
	c := &charger{b: b, clk: clk, kv: kv, start: clk.now(), seq: a.Seq, noSlip: true,
		req: request{Event: p.AuthorizeRequestID, Amount: p.Amount, Tip: p.TipAmount}}
	id := a.ID
	if id == "" {
		id, _ = c.findRequest(c.req.merchantRef(a.Seq))
	}
	if id == "" {
		return pending("")
	}
	s, _ := c.status(id)
	if s == nil {
		return pending("")
	}
	verdict := func(code string) []byte {
		word := "declined"
		if code == declineCancelled {
			word = "cancelled"
		}
		return out(map[string]any{"outcome": word, "decline_code": code})
	}
	asked := cancelAsked(kv, p.AuthorizeRequestID)
	switch s.Status {
	case stSuccessful:
		o := c.paid(s)
		if !o.approved { // less than the sale was captured: a person settles it
			return pending("")
		}
		m := map[string]any{"outcome": "approved", "transaction_ref": o.ref}
		if o.auth != "" {
			m["auth_code"] = o.auth
		}
		if o.tip > 0 {
			m["tip_amount"] = o.tip
		}
		return out(m)
	case stFailed:
		return verdict(failedCode(s.Reason, asked, true))
	case stCancelled:
		return verdict(cancelledCode(s.Reason, asked, true))
	case "NEW":
		return pending("not_on_machine")
	case "IN_PROGRESS":
		return pending("on_machine")
	case "CANCELLING":
		return pending("cancelling")
	}
	return pending("")
}
