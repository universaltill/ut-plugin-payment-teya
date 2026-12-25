package main

// Old sales whose end this till does not know (ut-docs#8548, review M6). They
// are never dropped to make room. Instead a new sale asks Teya about one of
// them once places run short, so an unknown sale leaves the list with an answer.

import "time"

const (
	// lookupFrom: from this many open sales on, each new sale looks one up.
	lookupFrom = 32
	// lookupAge: a younger sale may still be running on another machine.
	lookupAge = 10 * time.Minute

	// lookupTime is what a lookup may take; a payment start must still fit after it.
	lookupTime = 10 * time.Second

	overPaid  = "paid"  // Teya: paid. Kept: the till was not told.
	overEnded = "ended" // Teya: ended without a payment
	overNone  = "none"  // Teya has no request with our reference
)

// open: the end is not known, neither told to the till nor looked up.
func (a attempt) open() bool { return !a.Done && !a.Clean && !a.Paid && a.Over == "" }

// lookupOld settles old open sales when places run short: one a sale, up to
// three when there is no place left. A till that gives only 30 s spends no time
// on it before the last place is taken.
func (c *charger) lookupOld() {
	long := c.plan().gate > gateLimit
	for try := 0; try < 3 && c.elapsed()+lookupTime+relayCallMax <= c.plan().gate; try++ {
		n := 0
		var old *attempt
		for _, a := range loadAttempts(c.kv) {
			if !a.open() {
				continue
			}
			n++
			if a.Event == c.req.Event || c.clk.now().Sub(time.Unix(a.At, 0)) < lookupAge {
				continue
			}
			if old == nil { // the list is oldest first, and a looked up sale moves to its end
				a := a
				old = &a
			}
		}
		full := n >= maxOpenAttempts
		if old == nil || n < lookupFrom || (!full && (!long || try > 0)) || (!long && try > 0) {
			return
		}
		c.lookup(*old)
	}
}

// lookup asks Teya about a and writes down what it said.
func (c *charger) lookup(a attempt) {
	read := a
	o := &charger{b: c.b, clk: c.clk, kv: c.kv, start: c.start, seq: a.Seq,
		req: request{Event: a.Event, Kind: a.Kind, Wait: c.req.Wait}}
	if a.ID == "" {
		id, none := o.findRequest(o.req.merchantRef(a.Seq))
		if a.ID = id; none {
			a.Over = overNone
		}
	}
	if a.ID != "" {
		if s, _ := o.status(a.ID); s != nil {
			switch s.Status {
			case stSuccessful:
				a.Over = overPaid
				logf("teya: an older sale of unknown outcome was paid (%s): a manager settles it", maskRef(a.ID))
			case stFailed, stCancelled:
				a.Over = overEnded
			}
		}
	}
	// Pay again may have written a newer try of that sale while we asked.
	if now, ok := findAttempt(c.kv, a.Event); !ok || now != read {
		return
	}
	if err := putAttempt(c.kv, a); err != nil {
		logf("teya: looked up, not recorded: %v", err)
	}
}
