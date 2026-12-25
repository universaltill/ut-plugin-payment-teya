package main

// payment.teya.authorize (ADR-0261 s3, s5, s7): start a POSLink payment
// request on the chosen machine through the broker, follow it to a final
// status, and never decline by guess. The till stops an authorize call at its
// deadline, so: poll to the budget's poll time, then ask for a cancel (only a
// request: `SUCCESSFUL` over `CANCELLING` is paid), re-read to its hard time.
// The deadline is what the till sends in the payload (ut-docs#8740): the
// entry's own `authorize_wait_seconds` (manifest.json, 285 s), or less when
// the shop chose a shorter wait on the till (165 s or 225 s); a till that
// sends none stops the call at 30 s (ut-docs#6304).

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	// A till that sends no wait kills authorize at 30 s and a broker call can
	// take seconds: poll to 12 s, ask for a cancel, and start no call at or
	// after 17 s (ADR-0261 s3).
	pollBudget   = 12 * time.Second
	hardDeadline = 17 * time.Second
	pollInterval = time.Second
	// After the first seconds the customer is reading the machine: ask less often.
	slowPollAfter    = 15 * time.Second
	slowPollInterval = 2 * time.Second
	// The till bounds one relay call at 15 s. A call is made only when a whole
	// one still fits before the budget's gate; otherwise the outcome is unknown
	// at once (review P1).
	relayCallMax = 15 * time.Second
	gateLimit    = 29 * time.Second
	// recancelWait: how long Pay again waits for the end of an old request that
	// it asked to cancel once more.
	recancelWait = 30 * time.Second
	// A declared wait below this is treated as the 30 s till.
	minDeclaredWait = 60 * time.Second

	attemptsKey = "attempts" // ONE bounded key (host cap 1,024 keys, no delete)
	maxAttempts = 8          // settled sales kept
	// Sales whose end the till was not told are never pushed out by newer ones.
	maxOpenAttempts = 250
	maxPaidAttempts = 50 // found paid by a lookup, the till not told
	attemptKeep     = 7 * 24 * time.Hour
	maxRefLen       = 128
	maxMerchRef     = 100

	declineUnknown      = "outcome_unknown"
	declineTransport    = "transport_unavailable"
	declineCancelled    = "cancelled"
	declineTimeout      = "reader_timeout"
	declineNoReader     = "reader_not_bound"
	declineCurrency     = "currency_unsupported"
	declineInvalidAmt   = "invalid_amount"
	declineAuthFailed   = "auth_failed" // core's own word (its message: sign in to the provider again)
	declineBusy         = "reader_busy" // core's own word
	declineOffline      = "reader_offline"
	declineCardDeclined = "card_declined"
	// declineFailed: Teya ended the request FAILED for a reason that is not the
	// card's (or gave none). Nothing was charged.
	declineFailed = "payment_failed"
)

// budget is the time plan of one authorize call.
type budget struct {
	poll time.Duration // follow the request until here, then ask for a cancel
	hard time.Duration // no read starts at or after this
	gate time.Duration // no call may still run here (the till stops us just after)
}

// budgetFor: wait is the deadline the till gave this call (0 = none sent).
// After the poll time come one cancel call (at most relayCallMax) and about
// 15 s of reads of its result; the last read starts at hard and still fits
// before the gate. Teya always ends a request, so the reads go on as long as
// the till allows.
func budgetFor(wait time.Duration) budget {
	if wait < minDeclaredWait {
		return budget{poll: pollBudget, hard: hardDeadline, gate: gateLimit}
	}
	if wait > maxDeclaredWait {
		wait = maxDeclaredWait
	}
	// The till's clock starts before ours (it waits for a call slot and loads
	// the module first): keep 5 s, not 1 s, before its deadline.
	return budget{poll: wait - 45*time.Second, hard: wait - 20*time.Second, gate: wait - 5*time.Second}
}

// maxDeclaredWait is the longest deadline the till ever gives (its own upper
// bound); a larger value in the payload is not believed.
const maxDeclaredWait = 5 * time.Minute

// reasonByUser is Teya's status_reason of a request the customer (or the
// cashier) cancelled on the machine itself (poslink-openapi.yaml).
const reasonByUser = "CANCELLED_BY_USER"

// cancelledCode names a request that ended CANCELLED. Teya saying the user did
// it, the cashier's Cancel, or an end we never asked for is "cancelled"; only
// our own cancel at the end of the wait is "reader_timeout".
func cancelledCode(reason string, byCashier, timedOut bool) string {
	if byCashier || !timedOut || strings.EqualFold(reason, reasonByUser) {
		return declineCancelled
	}
	return declineTimeout
}

// failedCode names a request that ended FAILED. Teya may give a FAILED request
// a CANCELLED_BY_* reason: who cancelled decides, as for CANCELLED.
func failedCode(reason string, byCashier, timedOut bool) string {
	if code := declineReason(reason); code != declineCancelled {
		return code
	}
	return cancelledCode(reason, byCashier, timedOut)
}

// Teya payment-request statuses we rely on (sandbox-proven 2026-12-16: NEW >
// IN_PROGRESS > SUCCESSFUL, CANCELLING > CANCELLED, FAILED). Everything else
// is "not final yet".
const (
	stSuccessful = "SUCCESSFUL"
	stFailed     = "FAILED"
	stCancelled  = "CANCELLED"
)

type payStatus struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	Reason         string `json:"status_reason"`
	AmountMinor    int64  `json:"amount_minor"`
	TipMinor       int64  `json:"tip_minor"`
	TransactionRef string `json:"transaction_ref"`
	AuthCode       string `json:"auth_code"`
}

type outcome struct {
	approved bool
	ref      string
	auth     string
	tip      int64
	reason   string
	receipt  string // the card slip text, when Teya gave one (best effort, never part of the verdict)
}

func refused(reason string) outcome { return outcome{reason: reason} }

// brokerDecline maps a broker refusal. ONLY a code that proves nothing was
// started may decline; every other code (offline, failed, http_5xx, a new one)
// is outcome_unknown: core reports a lost reply as {"error":{"code":"offline"}},
// not as a host error, and the request may already be on the machine.
func brokerDecline(code string) string {
	switch code {
	case "terminal_busy":
		return declineBusy
	case "terminal_offline":
		return declineOffline
	case "unauthorized", "unauthenticated":
		return declineAuthFailed
	case "mode_mismatch":
		return "reader_mode_mismatch"
	case "not_onboarded", "not_configured", "disabled", "provider_unavailable",
		"invalid_amount", "currency_mismatch", "currency_unsupported",
		"device_role_forbidden", "device_role_unrecorded", "insecure_endpoint",
		"invalid_reader":
		return code
	}
	return declineUnknown
}

// declineReason maps a final FAILED status to a standard decline code. The
// exact words are the status_reason enum of poslink-openapi.yaml
// (RetrievePaymentRequestResponse); which of them the machines really send is
// UNVERIFIED beyond the mock (ADR-0261 [U], question 7). EXPIRED and
// NOTIFICATION_EXPIRED are read as "the request ran out of time" (a card the
// issuer refuses is DECLINED_*). Anything else is "payment_failed": Teya said
// FAILED, so nothing was charged, but we do not claim it was the card (never
// decline on silence; that is outcome_unknown).
func declineReason(r string) string {
	switch strings.ToUpper(strings.TrimSpace(r)) {
	case "DECLINED_ONLINE", "DECLINED_OFFLINE":
		return declineCardDeclined
	case "TIMEOUT", "EXPIRED", "NOTIFICATION_EXPIRED":
		return declineTimeout
	case "TERMINAL_UNREACHABLE":
		return declineOffline
	case "SUPERSEDED_BY_NEW_TRANSACTION", "TRANSACTION_ALREADY_IN_PROGRESS":
		return declineBusy
	case "UNSUPPORTED_CURRENCY":
		return declineCurrency
	case "CANCELLED_BY_USER", "CANCELLED_BY_EPOS":
		return declineCancelled
	case "CONNECTION_ERROR", "COMM_TIMEOUT", "CARD_PROCESSING_ERROR", "UNKNOWN",
		"FEATURE_NOT_ACTIVATED_UNREFERENCED_REFUNDS", "":
		return declineFailed
	}
	r = strings.ToLower(r)
	switch {
	case strings.Contains(r, "insufficient"):
		return "insufficient_funds"
	case strings.Contains(r, "card_expired"), strings.Contains(r, "expired_card"):
		return "expired_card"
	case strings.Contains(r, "pin"):
		return "pin_required"
	case strings.Contains(r, "declin"):
		return declineCardDeclined
	}
	return declineFailed
}

// ---- attempt records: one bounded key ----

type attempt struct {
	Event string `json:"e"`
	Seq   int    `json:"s"`
	ID    string `json:"id,omitempty"` // Teya payment request id once acknowledged
	At    int64  `json:"at"`
	// Done: the request ended without a payment AND the till was told so. Only
	// then is the next call of the same event a new try (a new request).
	Done bool `json:"d,omitempty"`
	// Clean: the start was refused before anything reached Teya. A record with
	// neither a request id nor this flag means a request MAY exist (the answer
	// was lost, the till stopped the call, or an older plugin wrote it).
	Clean bool `json:"c,omitempty"`
	// Paid: the till was told "approved". A later call of the event still asks Teya.
	Paid bool `json:"p,omitempty"`
	// Kind is the request's kind ("" = a sale): it is part of our reference.
	Kind string `json:"k,omitempty"`
	// Cancel: the wait ran out and we asked Teya to cancel. The answer may have
	// been lost, so Pay again asks once more while the request still waits.
	Cancel bool `json:"x,omitempty"`
	// Over: what a later sale's look at Teya found (lookup.go); the till was NOT told.
	Over string `json:"o,omitempty"`
}

var (
	errAttemptsUnreadable = errors.New("the sale records cannot be read")
	errAttemptsFull       = errors.New("too many sales without an end")
	errAttemptNotKept     = errors.New("the sale record was not kept")
)

func readAttempts(kv kvStore) ([]attempt, error) {
	v, err := kv.read(attemptsKey)
	if err != nil {
		return nil, errAttemptsUnreadable
	}
	var l []attempt
	if v != "" && json.Unmarshal([]byte(v), &l) != nil {
		return nil, errAttemptsUnreadable
	}
	return l, nil
}

func loadAttempts(kv kvStore) []attempt {
	l, _ := readAttempts(kv)
	return l
}

func findAttempt(kv kvStore, event string) (attempt, bool) {
	for _, a := range loadAttempts(kv) {
		if a.Event == event && event != "" {
			return a, true
		}
	}
	return attempt{}, false
}

// putAttempt records a. It keeps the newest maxAttempts settled sales, the newest
// maxPaidAttempts that a lookup found paid, and every open one (younger than
// attemptKeep). It never overwrites what it cannot read and never forgets an
// open sale to make room (lookup.go makes room).
func putAttempt(kv kvStore, a attempt) error {
	old, err := readAttempts(kv)
	if err != nil {
		return err
	}
	settled, open, paid, known := 0, 0, 0, false
	keep := []attempt{a}
	for i := len(old) - 1; i >= 0; i-- { // newest first
		o := old[i]
		switch {
		case o.Event == a.Event:
			known = true
			continue
		case time.Duration(a.At-o.At)*time.Second > attemptKeep && (o.open() || o.Over == overPaid):
			logf("teya: a sale of unknown outcome was never settled in %d days, no longer kept (%s)", int(attemptKeep.Hours()/24), maskRef(o.ID))
			continue
		case o.open():
			open++
		case o.Over == overPaid && !o.Paid:
			if paid++; paid > maxPaidAttempts {
				logf("teya: a paid sale the till was not told about is no longer kept (%s)", maskRef(o.ID))
				continue
			}
		default:
			if settled++; settled >= maxAttempts {
				continue
			}
		}
		keep = append(keep, o)
	}
	if open >= maxOpenAttempts && a.open() && !known {
		return errAttemptsFull
	}
	list := make([]attempt, 0, len(keep))
	for i := len(keep) - 1; i >= 0; i-- {
		list = append(list, keep[i])
	}
	b, _ := json.Marshal(list)
	return kv.put(attemptsKey, b)
}

// recordAttempt is putAttempt that is sure: it reads the record back, because
// another sale may write the same key at the same moment.
func recordAttempt(kv kvStore, a attempt) error {
	for i := 0; i < 3; i++ {
		if err := putAttempt(kv, a); err != nil {
			return err
		}
		if now, ok := findAttempt(kv, a.Event); ok && now == a {
			return nil
		}
	}
	return errAttemptNotKept
}

// ---- the flow ----

type request struct {
	Event    string // the till's authorize event id (stable across a re-tap of Pay)
	Reader   string
	Amount   int64
	Currency string
	Kind     string // "" = a sale; kindRefundCard = an unreferenced refund on the machine
	Tip      int64  // minor units INSIDE Amount (Amount includes the tip), sent as requested_amount.tip
	// Wait is the deadline the till gave this call (payload
	// authorize_wait_seconds); 0 = a till that sends none (30 s).
	Wait time.Duration
}

// kindRefundCard: the customer taps the card to be refunded (Teya REFUND
// payment request), no original sale referenced.
const kindRefundCard = "refund_card"

type charger struct {
	b     brokerAPI
	clk   clock
	kv    kvStore
	req   request
	start time.Time
	seq   int // the try of this event the request in hand belongs to
	// noSlip: do not read the card slip of a paid request (payment.teya.status).
	noSlip bool
	// running: this is the authorize call itself; it leaves the progress note
	// that payment.teya.status answers the waiting panel from (status.go).
	running bool
	noted   string
	notedAt time.Time
}

func (c *charger) elapsed() time.Duration { return c.clk.now().Sub(c.start) }

func (c *charger) plan() budget { return budgetFor(c.req.Wait) }

// canCall: a whole relay call still fits before the till's gate kill.
func (c *charger) canCall() bool { return c.elapsed()+relayCallMax <= c.plan().gate }

// ended reports a request that finished without a payment and records that the
// till was told: the next call of the same event is then a new try.
func (c *charger) ended(id, reason string) outcome {
	if id != "" {
		if err := putAttempt(c.kv, attempt{Event: c.req.Event, Seq: c.seq, ID: id, At: c.clk.now().Unix(), Kind: c.req.Kind, Done: true}); err != nil {
			// The next Pay then reports this same end once more and stores it
			// again; it never starts a second payment by itself.
			logf("teya: ended record refused: %v", err)
		}
	}
	return refused(reason)
}

func (c *charger) status(id string) (*payStatus, string) {
	if !c.canCall() {
		return nil, ""
	}
	raw, ok := call(c.b, opPaymentStatus, map[string]string{"id": id})
	if !ok {
		return nil, ""
	}
	if code := errCode(raw); code != "" {
		return nil, code
	}
	var s payStatus
	if json.Unmarshal(raw, &s) != nil || s.Status == "" {
		return nil, ""
	}
	c.note(progressWord(s.Status))
	return &s, ""
}

// isLostReply: the broker could not get Teya's answer (core's own codes).
func isLostReply(raw []byte) bool {
	switch errCode(raw) {
	case "offline", "failed", "timeout":
		return true
	}
	return strings.HasPrefix(errCode(raw), "http_5")
}

func (c *charger) paid(s *payStatus) outcome {
	ref := s.TransactionRef
	if ref == "" {
		ref = s.ID
	}
	if len(ref) > maxRefLen {
		ref = ref[:maxRefLen]
	}
	// Teya's amount is inclusive of the tip (poslink-openapi.yaml, amount): a
	// capture below the sale is never approved as the full amount.
	if s.AmountMinor != 0 && s.AmountMinor < c.req.Amount {
		// Teya captured less than the sale: never approve the full amount, never
		// decline money that moved. Pending: a manager settles it.
		logf("teya: amount_mismatch for %s", maskRef(ref))
		return refused(declineUnknown)
	}
	// The tip the till already sent is inside the requested amount: core adds a
	// reported tip ON TOP of the amount, so only a tip the customer added on the
	// machine beyond ours is reported (never the whole tip twice).
	extra := s.TipMinor - c.req.Tip
	if extra < 0 {
		extra = 0
	}
	o := outcome{approved: true, ref: ref, auth: s.AuthCode, tip: extra}
	if c.req.Kind == "" && !c.noSlip && s.ID != "" && c.canCall() {
		// [U] the slip text of a REFUND request is not documented: sales only.
		o.receipt = c.slip(s.ID)
	}
	return o
}

// slip reads the card slip text of a finished sale. Any failure is "no slip":
// the money moved, the verdict never depends on this.
func (c *charger) slip(id string) string {
	raw, ok := call(c.b, opReceiptText, map[string]any{"params": map[string]any{"id": id}})
	if !ok || errCode(raw) != "" {
		return ""
	}
	var r struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &r)
	return r.Text
}

// cleanSlip bounds the text to Teya's documented 4096 characters and drops
// control characters (an escape sequence must never reach a printer or a page).
func cleanSlip(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f) {
			if sb.Len()+len(string(r)) > 4096 {
				break
			}
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// run takes the payment and marks a paid one as told.
func (c *charger) run() outcome {
	o := c.settle()
	if a, ok := findAttempt(c.kv, c.req.Event); ok && o.approved && !a.Paid {
		a.Paid = true
		if err := putAttempt(c.kv, a); err != nil {
			logf("teya: paid record refused: %v", err) // it is kept as unsettled
		}
	}
	return o
}

// refusal is why this call may not start a payment ("" = it may).
func (r request) refusal() string {
	if r.Amount <= 0 || r.Tip < 0 || r.Tip > r.Amount || (r.Kind == kindRefundCard && r.Tip != 0) {
		return declineInvalidAmt
	}
	if strings.TrimSpace(r.Currency) == "" || unsupportedCurrency(r.Currency) {
		return declineCurrency
	}
	if r.Reader == "" {
		return declineNoReader // no setting to fall back to
	}
	if _, ok := teyaTerminal(r.Reader); !ok {
		return declineInvalidReader // not a machine id this plugin listed
	}
	return ""
}

// settle looks at an earlier try of this sale BEFORE it checks the reader and
// the amount of this call: such a refusal says nothing about the earlier try.
func (c *charger) settle() outcome {
	r := c.req
	if r.Event == "" {
		return refused("terminal_start_failed") // a constant key would replay an old sale
	}

	if r.Kind == "" {
		c.running = true
		c.note("")
		defer func() { // over: from now on payment.teya.status asks Teya
			c.running = false
			_ = c.kv.put(progressKey, []byte("{}"))
		}()
	}
	if _, err := readAttempts(c.kv); err != nil {
		logf("teya: nothing sent: %v", err)
		return refused(declineUnknown) // an earlier call of this sale may be paid: we cannot see it
	}
	seq := 0
	id := ""
	if a, ok := findAttempt(c.kv, r.Event); ok {
		// The till re-sends the same event id when the cashier taps Pay again:
		// settle the earlier request before creating another (ut-docs#1762).
		seq, id = a.Seq, a.ID
		c.seq = seq
		switch {
		case id != "" && a.Done:
			// That request ended and the till was told. The till re-sends the SAME
			// event id for the cashier's next try: a new key, a new request. A
			// Cancel pressed on the finished request must not cancel the new one
			// (found on the real sandbox, 2026-12-18: every retry after a Cancel
			// was cancelled at once).
			seq++
			id = ""
			_ = c.kv.put(cancelKey, []byte(cancelNone)) // never an empty value: the host may refuse it
		case id != "":
			s, _ := c.status(id)
			switch {
			case s == nil:
				return refused(declineUnknown) // no answer is never a decline
			case r.Amount <= 0:
				return refused(declineUnknown) // nothing to compare the payment with
			case s.Status == stSuccessful:
				return c.paid(s)
			case s.Status == stFailed:
				// "Pay again" after an unknown answer SETTLES: the old request is
				// reported, no new prompt is put on the machine (ut-docs#8740).
				return c.ended(id, failedCode(s.Reason, cancelAsked(c.kv, r.Event), true))
			case s.Status == stCancelled:
				return c.ended(id, cancelledCode(s.Reason, cancelAsked(c.kv, r.Event), true))
			case a.Cancel || cancelAsked(c.kv, r.Event):
				// The cashier was told that this payment did not come. It must not
				// be taken later: cancel it (again) and read what happened.
				if c.canCall() {
					_, _ = call(c.b, opPaymentCancel, map[string]string{"id": id})
				}
				return c.finish(id, cancelAsked(c.kv, r.Event), min(c.plan().hard, c.elapsed()+recancelWait))
			}
		}
	}
	c.seq = seq
	if id == "" {
		o, started := c.startRequest(seq)
		if !started {
			return o
		}
		id = o.ref
	}
	return c.follow(id)
}

// startRequest creates the payment request. started=false carries the final
// outcome (nothing charged, or unknown); started=true carries the request id in
// outcome.ref.
func (c *charger) startRequest(seq int) (outcome, bool) {
	r := c.req
	prior, had := findAttempt(c.kv, r.Event)
	// maybeSent: an earlier start of this same try may be at Teya. From then on
	// a refusal is not proof that nothing was started.
	maybeSent := had && prior.Seq == seq && prior.ID == "" && !prior.Clean
	ref := r.merchantRef(seq)
	notSent := func(why string) (outcome, bool) { // by THIS call
		if maybeSent {
			why = declineUnknown
		}
		return refused(why), false
	}
	if maybeSent && r.Amount > 0 {
		// Search before starting: the request may be on the machine or paid.
		if id, _ := c.findRequest(ref); id != "" {
			return c.found(id)
		}
	}
	if why := r.refusal(); why != "" {
		return notSent(why)
	}
	c.lookupOld()
	if !c.canCall() {
		return notSent("terminal_start_failed") // no time for a whole call: never start one
	}
	if err := recordAttempt(c.kv, attempt{Event: r.Event, Seq: seq, At: c.clk.now().Unix(), Kind: r.Kind}); err != nil {
		// Never send what is not written down: an older record of this sale
		// would speak for the new request, and a lost answer would be forgotten.
		logf("teya: nothing sent: %v", err)
		return notSent("terminal_start_failed")
	}
	body := map[string]any{
		"idempotency_key":    idemKey(r.Event, strconv.Itoa(seq)),
		"terminal_id":        r.Reader,
		"amount_minor":       r.Amount,
		"currency":           strings.ToUpper(r.Currency),
		"merchant_reference": ref,
		"tip_minor":          r.Tip,
	}
	op := opPaymentStart
	if r.Kind == kindRefundCard { // its own keys: never the replay of a sale
		op = opRefundCard
		body["idempotency_key"] = idemKey(r.Event, strconv.Itoa(seq), kindRefundCard)
	}
	raw, ok := call(c.b, op, body)
	if !ok || isLostReply(raw) {
		// The reply was lost: Teya may hold the request. Repeat the SAME start
		// once: the Idempotency-Key makes Teya replay the request it already
		// has (or create it if it never arrived). No second answer = unknown
		// (pending), never a decline.
		maybeSent = true
		if !c.canCall() {
			return refused(declineUnknown), false // the repeat must fit before the gate kill
		}
		raw, ok = call(c.b, op, body)
		if !ok || isLostReply(raw) {
			return refused(declineUnknown), false
		}
	}
	if code := errCode(raw); code != "" {
		reason := brokerDecline(code)
		if maybeSent || code == errKeyReused {
			return c.recoverRequest(ref)
		}
		if reason != declineUnknown { // refused before anything was created
			_ = putAttempt(c.kv, attempt{Event: r.Event, Seq: seq, At: c.clk.now().Unix(), Kind: r.Kind, Clean: true})
		}
		return refused(reason), false
	}
	var created struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &created) != nil || created.ID == "" {
		return c.recoverRequest(ref) // accepted, but the answer has no id
	}
	_ = putAttempt(c.kv, attempt{Event: r.Event, Seq: seq, ID: created.ID, At: c.clk.now().Unix(), Kind: r.Kind})
	return outcome{ref: created.ID}, true
}

func (c *charger) follow(id string) outcome {
	plan := c.plan()
	cancelSent := false // we have asked Teya to cancel (cashier or timeout)
	byCashier := false
	for c.elapsed() < plan.poll {
		if s, code := c.status(id); s != nil {
			switch s.Status {
			case stSuccessful:
				return c.paid(s)
			case stFailed:
				return c.ended(id, failedCode(s.Reason, byCashier, false))
			case stCancelled:
				// Ended while we were still waiting: the customer or the cashier
				// (on the machine or on the till), never our timeout.
				return c.ended(id, cancelledCode(s.Reason, byCashier, false))
			}
		} else if code != "" {
			logf("teya: status poll error %s", code) // transient: keep polling
		}
		if !cancelSent && cancelAsked(c.kv, c.req.Event) && c.canCall() {
			// The cashier pressed Cancel before the request had an id (or the
			// cancel hook could not reach it): send it now. The answer is read
			// from the status, never guessed.
			_, _ = call(c.b, opPaymentCancel, map[string]string{"id": id})
			cancelSent, byCashier = true, true
		}
		if c.elapsed() >= slowPollAfter {
			c.clk.sleep(slowPollInterval)
		} else {
			c.clk.sleep(pollInterval)
		}
	}
	// Out of time: ask for a cancel (only a request), then read what happened.
	if !cancelSent && c.canCall() {
		if a, ok := findAttempt(c.kv, c.req.Event); ok && a.ID == id {
			a.Cancel = true
			if err := putAttempt(c.kv, a); err != nil {
				logf("teya: cancel not recorded: %v", err)
			}
		}
		_, _ = call(c.b, opPaymentCancel, map[string]string{"id": id})
	}
	return c.finish(id, byCashier, plan.hard)
}

// finish reads the end of a request we asked to cancel, until hard.
func (c *charger) finish(id string, byCashier bool, hard time.Duration) outcome {
	for {
		if !c.canCall() {
			return refused(declineUnknown) // pending: a read could outlive the gate
		}
		if s, _ := c.status(id); s != nil {
			// The cashier may press Cancel while we read: look each time.
			byCashier = byCashier || cancelAsked(c.kv, c.req.Event)
			switch s.Status {
			case stSuccessful:
				return c.paid(s) // paid wins over cancel
			case stFailed:
				return c.ended(id, failedCode(s.Reason, byCashier, true))
			case stCancelled:
				return c.ended(id, cancelledCode(s.Reason, byCashier, true))
			}
		}
		if c.elapsed() >= hard {
			return refused(declineUnknown) // pending, never declined by guess
		}
		c.clk.sleep(pollInterval)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
