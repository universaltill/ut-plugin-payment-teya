package main

// payment.teya.authorize (ADR-0261 s3, s5, s7): start a POSLink payment
// request on the chosen machine through the broker, follow it to a final
// status, and never decline by guess. The till kills an authorize call at 30 s
// (ut-docs#6304), so: poll to pollBudget, then ask for a cancel (only a
// request: `SUCCESSFUL` over `CANCELLING` is paid), re-read to hardDeadline.

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

const (
	// The till kills authorize at 30 s and a broker call can take seconds: poll
	// to 12 s, ask for a cancel, and start no call at or after 17 s (ADR-0261 s3).
	pollBudget   = 12 * time.Second
	hardDeadline = 17 * time.Second
	pollInterval = time.Second
	// The till kills a payment handler at 30 s (gate) and bounds one relay call
	// at 15 s. A call is made only when a whole one still fits before gateLimit;
	// otherwise the outcome is unknown at once (review P1).
	relayCallMax = 15 * time.Second
	gateLimit    = 29 * time.Second

	attemptsKey = "attempts" // ONE bounded key (host cap 1,024 keys, no delete)
	maxAttempts = 8
	maxRefLen   = 128
	maxMerchRef = 100

	declineUnknown      = "outcome_unknown"
	declineTransport    = "transport_unavailable"
	declineCancelled    = "cancelled"
	declineTimeout      = "reader_timeout"
	declineNoReader     = "reader_not_bound"
	declineCurrency     = "currency_unsupported"
	declineInvalidAmt   = "invalid_amount"
	declineAuthFailed   = "teya_auth_failed"
	declineBusy         = "terminal_busy"
	declineOffline      = "reader_offline"
	declineCardDeclined = "card_declined"
)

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
// Teya reason strings are UNVERIFIED (ADR-0261 [U], question 7): matching is
// by substring and anything unmapped is a plain card decline, because Teya
// said the payment failed (never decline on silence; that is outcome_unknown).
func declineReason(r string) string {
	r = strings.ToLower(r)
	switch {
	case strings.Contains(r, "insufficient"):
		return "insufficient_funds"
	case strings.Contains(r, "expired"):
		return "expired_card"
	case strings.Contains(r, "pin"):
		return "pin_required"
	case strings.Contains(r, "terminal"), strings.Contains(r, "communication"), strings.Contains(r, "timeout"):
		return "terminal_error"
	}
	return declineCardDeclined
}

// ---- attempt records: one bounded key ----

type attempt struct {
	Event string `json:"e"`
	Seq   int    `json:"s"`
	ID    string `json:"id,omitempty"` // Teya payment request id once acknowledged
	At    int64  `json:"at"`
}

func loadAttempts(kv kvStore) []attempt {
	var l []attempt
	_ = json.Unmarshal([]byte(kv.get(attemptsKey)), &l)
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

func putAttempt(kv kvStore, a attempt) error {
	list := make([]attempt, 0, maxAttempts)
	for _, o := range loadAttempts(kv) {
		if o.Event != a.Event {
			list = append(list, o)
		}
	}
	list = append(list, a)
	if len(list) > maxAttempts {
		list = list[len(list)-maxAttempts:]
	}
	b, _ := json.Marshal(list)
	return kv.put(attemptsKey, b)
}

// ---- the flow ----

type request struct {
	Event    string // the till's authorize event id (stable across a re-tap of Pay)
	Reader   string
	Amount   int64
	Currency string
	Kind     string // "" = a sale; kindRefundCard = an unreferenced refund on the machine
	Tip      int64  // minor units INSIDE Amount (Amount includes the tip), sent as requested_amount.tip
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
}

func (c *charger) elapsed() time.Duration { return c.clk.now().Sub(c.start) }

// canCall: a whole relay call still fits before the till's gate kill.
func (c *charger) canCall() bool { return c.elapsed()+relayCallMax <= gateLimit }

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
	if c.req.Kind == "" && s.ID != "" && c.canCall() {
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

func (c *charger) run() outcome {
	r := c.req
	if r.Amount <= 0 || r.Tip < 0 || r.Tip > r.Amount || (r.Kind == kindRefundCard && r.Tip != 0) {
		return refused(declineInvalidAmt)
	}
	if strings.TrimSpace(r.Currency) == "" {
		return refused(declineCurrency)
	}
	if r.Reader == "" {
		return refused(declineNoReader) // no setting to fall back to
	}
	if _, ok := teyaTerminal(r.Reader); !ok {
		return refused(declineInvalidReader) // not a machine id this plugin listed
	}

	if r.Event == "" {
		return refused("terminal_start_failed") // a constant key would replay an old sale
	}

	seq := 0
	id := ""
	if a, ok := findAttempt(c.kv, r.Event); ok {
		// The till re-sends the same event id when the cashier taps Pay again:
		// settle the earlier request before creating another (ut-docs#1762).
		seq, id = a.Seq, a.ID
		if id != "" {
			s, code := c.status(id)
			switch {
			case s != nil && s.Status == stSuccessful:
				return c.paid(s)
			case s != nil && (s.Status == stFailed || s.Status == stCancelled):
				seq++ // a finished request is never reused: a new key
				id = ""
				// The till re-sends the SAME event id for the cashier's second try. A
				// Cancel pressed on the finished request must not cancel the new one
				// (found on the real sandbox, 2026-12-18: every retry after a Cancel was
				// cancelled at once).
				_ = c.kv.put(cancelKey, []byte(cancelNone)) // never an empty value: the host may refuse it
			case s == nil:
				_ = code
				return refused(declineUnknown) // no answer is never a decline
			}
		}
	}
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
	if err := putAttempt(c.kv, attempt{Event: r.Event, Seq: seq, At: c.clk.now().Unix()}); err != nil {
		// Not fatal: the key is deterministic, so a retry replays the same request.
		logf("teya: attempt record refused: %v", err)
	}
	body := map[string]any{
		"idempotency_key":    idemKey(r.Event, strconv.Itoa(seq)),
		"terminal_id":        r.Reader,
		"amount_minor":       r.Amount,
		"currency":           strings.ToUpper(r.Currency),
		"merchant_reference": idemKey("ref", r.Event, strconv.Itoa(seq)),
		"tip_minor":          r.Tip,
	}
	op := opPaymentStart
	if r.Kind == kindRefundCard { // its own keys: never the replay of a sale
		op = opRefundCard
		body["idempotency_key"] = idemKey(r.Event, strconv.Itoa(seq), kindRefundCard)
		body["merchant_reference"] = idemKey("ref", r.Event, strconv.Itoa(seq), kindRefundCard)
	}
	if !c.canCall() {
		return refused(declineUnknown), false // no time for a whole call: never start one
	}
	raw, ok := call(c.b, op, body)
	if !ok || isLostReply(raw) {
		// The reply was lost: Teya may hold the request. Repeat the SAME start
		// once: the Idempotency-Key makes Teya replay the request it already
		// has (or create it if it never arrived). No second answer = unknown
		// (pending), never a decline.
		if !c.canCall() {
			return refused(declineUnknown), false // the repeat must fit before the gate kill
		}
		raw, ok = call(c.b, op, body)
		if !ok || isLostReply(raw) {
			return refused(declineUnknown), false
		}
	}
	if code := errCode(raw); code != "" {
		return refused(brokerDecline(code)), false
	}
	var created struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &created) != nil || created.ID == "" {
		return refused(declineUnknown), false
	}
	_ = putAttempt(c.kv, attempt{Event: r.Event, Seq: seq, ID: created.ID, At: c.clk.now().Unix()})
	return outcome{ref: created.ID}, true
}

func (c *charger) follow(id string) outcome {
	cancelSent := false // we have asked Teya to cancel (cashier or timeout)
	byCashier := false
	for c.elapsed() < pollBudget {
		if s, code := c.status(id); s != nil {
			switch s.Status {
			case stSuccessful:
				return c.paid(s)
			case stFailed:
				return refused(declineReason(s.Reason))
			case stCancelled:
				return refused(declineCancelled)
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
		c.clk.sleep(pollInterval)
	}
	// Out of time: ask for a cancel (only a request), then read what happened.
	if !cancelSent && c.canCall() {
		_, _ = call(c.b, opPaymentCancel, map[string]string{"id": id})
	}
	byCashier = byCashier || cancelAsked(c.kv, c.req.Event)
	for {
		if !c.canCall() {
			return refused(declineUnknown) // pending: a read could outlive the gate
		}
		if s, _ := c.status(id); s != nil {
			switch s.Status {
			case stSuccessful:
				return c.paid(s) // paid wins over cancel
			case stFailed:
				return refused(declineReason(s.Reason))
			case stCancelled:
				if byCashier {
					return refused(declineCancelled)
				}
				return refused(declineTimeout)
			}
		}
		if c.elapsed() >= hardDeadline {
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
