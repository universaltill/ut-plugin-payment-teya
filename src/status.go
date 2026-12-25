package main

// payment.teya.status: what happened to one payment (ut-docs#6577,
// payment-provider-contract.md section A, Proposed). Read-only at Teya:
// it never starts or cancels a request. The only thing it writes is that the
// till now knows the end of a try; a look during the authorize writes nothing.
//
// The till asks it in two ways with the SAME payload:
//
//   - every 3 s while the authorize call runs (at most 4 s an answer), only for
//     the words on the waiting panel. One status read through the cloud takes 4
//     to 6 s, so asking Teya would mostly be cut off, and it would share the
//     relay's rate limit, the shop's token and the plugin's call slots with the
//     payment itself. The running authorize already reads the status, so it
//     leaves a small note and the look is answered from that: no call at all.
//   - to settle an unknown payment (at most 10 s). Then no authorize runs: the
//     note is closed or old, and Teya is asked.
//
// For the till's caller of this hook (NOT BUILT yet, ut-docs#6577): when the
// answer is `pending` (the request may still be on the machine and can still
// be paid) and the cashier chooses Pay again or another method, the till must
// first call payment.teya.cancel for that sale. Only then may it start a new
// try or take another method; otherwise the old request can still be paid
// on the machine and the customer pays twice. This hook never cancels.

import (
	"encoding/json"
	"time"
)

const (
	progressKey = "progress" // ONE bounded key, written only by the running authorize
	noteEvery   = 10 * time.Second
	// noteLife: an older note is not from a running authorize. The longest gap
	// between two notes is noteEvery, one relay call and one pause.
	noteLife = 30 * time.Second
)

type progressNote struct {
	Event string `json:"e"`
	Word  string `json:"w,omitempty"`
	At    int64  `json:"at"`
}

func noteProgress(kv kvStore, clk clock, event, word string) {
	b, _ := json.Marshal(progressNote{Event: event, Word: word, At: clk.now().Unix()})
	if err := kv.put(progressKey, b); err != nil {
		logf("teya: progress note refused: %v", err) // the panel says less, the payment goes on
	}
}

// runningNote is the note of an authorize of this event that still runs.
func runningNote(kv kvStore, clk clock, event string) (progressNote, bool) {
	var n progressNote
	if json.Unmarshal([]byte(kv.get(progressKey)), &n) != nil || n.Event != event || event == "" {
		return n, false
	}
	age := clk.now().Sub(time.Unix(n.At, 0))
	return n, age >= -time.Second && age <= noteLife
}

// progressWord is the contract's word for a Teya status ("" = none fits).
//
//	not_on_machine  Teya has it, the machine has not taken it (off, offline, not
//	                in Integrated mode)
//	on_machine      the customer or the cashier is busy on the machine
//	cancelling      a cancel was asked and is not confirmed
func progressWord(status string) string {
	switch status {
	case "NEW":
		return "not_on_machine"
	case "IN_PROGRESS":
		return "on_machine"
	case "CANCELLING":
		return "cancelling"
	}
	return ""
}

// note keeps the running authorize's note fresh: at once when the word changes,
// otherwise every noteEvery.
func (c *charger) note(word string) {
	if !c.running {
		return
	}
	now := c.clk.now()
	if !c.notedAt.IsZero() && word == c.noted && now.Sub(c.notedAt) < noteEvery {
		return
	}
	c.noted, c.notedAt = word, now
	noteProgress(c.kv, c.clk, c.req.Event, word)
}

// statusAnswer is the stdout JSON of payment.teya.status.
func statusAnswer(b brokerAPI, clk clock, kv kvStore, p eventPayload) []byte {
	say := func(m map[string]any) []byte {
		j, _ := json.Marshal(m)
		return j
	}
	pending := func(progress string) []byte {
		m := map[string]any{"outcome": "pending"}
		if progress != "" {
			m["progress"] = progress
		}
		return say(m)
	}
	ev := p.AuthorizeRequestID
	// No holds in this plugin: a capture or release was never made by it.
	if ev == "" || p.Amount <= 0 || p.TipAmount < 0 || (p.Kind != "" && p.Kind != "authorize") {
		return pending("")
	}
	if n, ok := runningNote(kv, clk, ev); ok {
		if cancelAsked(kv, ev) {
			return pending("cancelling")
		}
		return pending(n.Word)
	}

	if _, err := readAttempts(kv); err != nil {
		return pending("") // which try it was, and whether there was one, is unknown
	}
	a, known := findAttempt(kv, ev)
	c := &charger{b: b, clk: clk, kv: kv, start: clk.now(), seq: a.Seq, noSlip: true,
		req: request{Event: ev, Amount: p.Amount, Tip: p.TipAmount}}
	id := a.ID
	if id == "" {
		found, none := c.findRequest(c.req.merchantRef(a.Seq))
		if none {
			return say(map[string]any{"outcome": "not_found"})
		}
		id = found
	}
	if id == "" {
		return pending("")
	}
	// told closes the try this answer is about, unless a newer one was started.
	told := func(set func(*attempt)) {
		if now, ok := findAttempt(kv, ev); !ok || now != a {
			return
		}
		next := a
		next.ID = id
		set(&next)
		if next == a {
			return
		}
		if err := putAttempt(kv, next); err != nil {
			logf("teya: status: end not recorded: %v", err) // the next Pay reports it once more
		}
	}
	s, _ := c.status(id)
	if s == nil {
		return pending("")
	}
	if s.Status == stSuccessful {
		// The till records exactly the amount it asked about, so Teya's must be
		// that amount, or that amount plus the tip added on the machine.
		o := c.paid(s)
		if !o.approved || (s.AmountMinor != p.Amount && s.AmountMinor != p.Amount+o.tip) {
			logf("teya: status: paid, but not the asked amount (%s): a person settles it", maskRef(id))
			return pending("")
		}
		m := map[string]any{"outcome": "approved", "amount": p.Amount, "transaction_ref": o.ref}
		if o.auth != "" {
			m["auth_code"] = o.auth
		}
		if o.tip > 0 {
			m["tip_amount"] = o.tip
		}
		told(func(a *attempt) { a.Paid = true })
		return say(m)
	}
	if !known && (s.Status == stFailed || s.Status == stCancelled) {
		// The first try ended, but this till no longer knows whether a later try
		// of the same sale was made.
		return pending("")
	}
	code := ""
	switch asked := cancelAsked(kv, ev); s.Status {
	case stFailed:
		code = failedCode(s.Reason, asked, true)
	case stCancelled:
		code = cancelledCode(s.Reason, asked, true)
	default:
		return pending(progressWord(s.Status))
	}
	// The till is told the end here: its next Pay of this sale is a new try, and
	// must not hear the same end again.
	told(func(a *attempt) { a.Done = true })
	word := "declined"
	if code == declineCancelled {
		word = "cancelled"
	}
	return say(map[string]any{"outcome": word, "decline_code": code})
}
