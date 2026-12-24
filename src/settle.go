package main

// Settling what we are not sure about (ut-docs#8548).
//
//   - A refusal only says "nothing was sent" about the call it answers. When an
//     EARLIER call of the same payment or refund may have reached Teya, a later
//     refusal proves nothing: the outcome stays unknown.
//   - A sale whose request id we never got is looked for by our own
//     merchant_reference (GET /poslink/v2/payment-requests, exact match).
//   - A refund is recorded as open BEFORE it is sent and stays open until Teya
//     said SUCCESS or FAILURE. Teya has no call to read a refund: the same key
//     and body is the only safe question.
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
	id := c.findRequest(ref)
	if id == "" {
		return refused(declineUnknown), false
	}
	if err := putAttempt(c.kv, attempt{Event: c.req.Event, Seq: c.seq, ID: id, At: c.clk.now().Unix()}); err != nil {
		logf("teya: found request not recorded: %v", err)
	}
	return outcome{ref: id}, true
}

// findRequest is the id of the request that carries ref, "" when none is
// known. Our reference is unique per try, so there is at most one; should Teya
// list several, a paid one wins.
func (c *charger) findRequest(ref string) string {
	if !c.canCall() {
		return ""
	}
	raw, ok := call(c.b, opPaymentList, map[string]string{"merchant_reference": ref, "limit": "10"})
	if !ok || errCode(raw) != "" {
		return ""
	}
	var r struct {
		Items []struct {
			ID     string `json:"id"`
			Ref    string `json:"merchant_reference"`
			Status string `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return ""
	}
	found := ""
	for _, it := range r.Items {
		// Checked again here: a service that ignored the filter would list the
		// payments of other sales.
		if it.Ref != ref || it.ID == "" {
			continue
		}
		if it.Status == stSuccessful {
			return it.ID
		}
		if found == "" {
			found = it.ID
		}
	}
	return found
}

// merchantRef is our reference of one try (one payment request).
func (r request) merchantRef(seq int) string {
	if r.Kind == kindRefundCard {
		return idemKey("ref", r.Event, fmt.Sprint(seq), kindRefundCard)
	}
	return idemKey("ref", r.Event, fmt.Sprint(seq))
}

// ---- refunds that were sent and have no final word yet ----

const (
	openRefundsKey = "openrefunds" // ONE bounded key, the oldest record out first
	maxOpenRefunds = 64
	// declineRefundNotSent: the refund could not be recorded, so it was not sent.
	declineRefundNotSent = "refund_not_sent"
)

// loadOpenRefunds lists the Idempotency-Keys (hashes, no payment id) of open refunds.
func loadOpenRefunds(kv kvStore) []string {
	var l []string
	_ = json.Unmarshal([]byte(kv.get(openRefundsKey)), &l)
	if len(l) == 0 {
		return nil
	}
	return l
}

func refundOpen(kv kvStore, key string) bool {
	for _, k := range loadOpenRefunds(kv) {
		if k == key {
			return true
		}
	}
	return false
}

func setRefundOpen(kv kvStore, key string, open bool) error {
	list := []string{}
	for _, k := range loadOpenRefunds(kv) {
		if k != key {
			list = append(list, k)
		}
	}
	if open {
		list = append(list, key)
	}
	if len(list) > maxOpenRefunds {
		list = list[len(list)-maxOpenRefunds:]
	}
	b, _ := json.Marshal(list) // never empty text: the host may refuse an empty value
	return kv.put(openRefundsKey, b)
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
		id = c.findRequest(c.req.merchantRef(a.Seq))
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
