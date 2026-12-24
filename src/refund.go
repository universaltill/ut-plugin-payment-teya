package main

// payment.teya.refund (ADR-0261 s5; contract: payment-provider-contract.md,
// "Finding the original payment"). A refund goes by transaction_ref through the
// broker (a referenced refund); the reader an original leg was paid on is
// context only and never blocks it. Everything is validated before any call.

import (
	"encoding/json"
	"strconv"
	"time"
)

const (
	maxLegs             = 16
	declineUnknownOrig  = "unknown_original_payment"
	declineTooManyLegs  = "too_many_original_payments"
	declineBadRefundAmt = "invalid_refund_amount"
	declineRefundPart   = "refund_partial"
	declineRefundFailed = "refund_failed"
	declineRefundDenied = "refund_denied"
)

type refundLeg struct {
	ref    string
	amount int64
}

// planLegs decides what to refund. reason != "" means decline, no call made.
func planLegs(p eventPayload) ([]refundLeg, string) {
	if p.Amount <= 0 {
		return nil, declineBadRefundAmt
	}
	legs := p.OriginalPayments
	if len(legs) > maxLegs {
		return nil, declineTooManyLegs
	}
	split := false
	for _, l := range legs {
		if l.RefundAmount != nil {
			split = true
		}
	}
	if split { // core's split: refund exactly that per leg, never pick a leg
		var plan []refundLeg
		var sum int64
		for _, l := range legs {
			if l.RefundAmount == nil {
				continue
			}
			ra := *l.RefundAmount
			if l.TransactionRef == "" || len(l.TransactionRef) > maxRefLen {
				return nil, declineUnknownOrig
			}
			if ra <= 0 || ra > l.Amount+l.TipAmount {
				return nil, declineBadRefundAmt
			}
			sum += ra
			plan = append(plan, refundLeg{l.TransactionRef, ra})
		}
		if sum != p.Amount {
			return nil, declineBadRefundAmt
		}
		return plan, ""
	}
	ref := ""
	switch {
	case len(legs) == 1:
		ref = legs[0].TransactionRef
		if p.Amount > legs[0].Amount+legs[0].TipAmount {
			return nil, declineBadRefundAmt
		}
	case len(legs) == 0:
		ref = p.TransactionRef
	default: // several legs and no split: never guess by amount or time
		ref = p.TransactionRef
	}
	if ref == "" || len(ref) > maxRefLen {
		return nil, declineUnknownOrig
	}
	return []refundLeg{{ref, p.Amount}}, ""
}

// Teya's refund answer is synchronous but may say PENDING; there is no
// endpoint to read a refund later, so the SAME request (same key, same body) is
// repeated until it says SUCCESS or FAILURE (documented, createRefundV2).
const (
	refundRepeats = 5
	refundWait    = 2 * time.Second
)

// refundMain runs the plan. A refund failing after an earlier leg went through
// is refund_partial; a retry with the same event id replays the done legs
// (Idempotency-Key is per event + leg + amount). Each leg is recorded as open
// before it is sent (settle.go): once a call may have reached Teya, a later
// refusal is outcome_unknown, so nobody is told "not refunded" and refunds again.
func refundMain(b brokerAPI, clk clock, kv kvStore, ev event) (string, string) {
	p := ev.Payload
	legs, reason := planLegs(p)
	if reason != "" {
		return "", reason
	}
	done := 0
	last := ""
	for _, l := range legs {
		key := idemKey("refund", ev.ID, l.ref, strconv.FormatInt(l.amount, 10))
		maybeSent := refundOpen(kv, key)
		if !maybeSent {
			if err := setRefundOpen(kv, key, true); err != nil {
				logf("teya: refund not sent, it could not be recorded: %v", err)
				if done > 0 {
					return "", declineRefundPart
				}
				return "", declineRefundNotSent
			}
		}
		req := map[string]any{
			"idempotency_key":    key,
			"merchant_reference": shortRef("refund", ev.ID, l.ref, strconv.FormatInt(l.amount, 10)),
			"transaction_ref":    l.ref, // the payment's gateway_payment_id
			"amount_minor":       l.amount,
			"currency":           p.Currency,
		}
		raw, ok := call(b, opRefund, req)
		for i := 1; i < refundRepeats && ok && errCode(raw) == "" && refundStatus(raw) == "PENDING"; i++ {
			maybeSent = true
			clk.sleep(refundWait)
			raw, ok = call(b, opRefund, req)
		}
		fail, final := "", false // final: Teya's last word, or proof that nothing was sent
		switch code := errCode(raw); {
		case !ok:
			fail = declineUnknown // a lost reply: the refund may have happened
		case code != "":
			if fail = refundDecline(code); maybeSent {
				fail = declineUnknown // true of this call only, not of the one before
			}
			final = fail != declineUnknown
		default:
			var r struct {
				Status string `json:"status"`
				ID     string `json:"id"`
			}
			switch {
			case json.Unmarshal(raw, &r) != nil:
				fail = declineUnknown
			// Teya's refund words (sandbox-proven 2026-12-16): SUCCESS, FAILURE,
			// PENDING; never the payment words.
			case r.Status == "FAILURE":
				fail, final = declineRefundFailed, true
			case r.Status != "SUCCESS": // PENDING or unclear: money may move
				fail = declineUnknown
			default:
				last, final = r.ID, true
			}
		}
		if final {
			if err := setRefundOpen(kv, key, false); err != nil {
				logf("teya: refund record not closed: %v", err) // harmless: asked again under the same key
			}
		}
		if fail != "" {
			if done > 0 {
				return "", declineRefundPart
			}
			return "", fail
		}
		done++
	}
	if last == "" {
		last = "refund-" + maskRef(legs[0].ref)
	}
	return last, ""
}

// refundStatus is the status word of a refund answer.
func refundStatus(raw []byte) string {
	var r struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(raw, &r)
	return r.Status
}

func refundDecline(code string) string {
	switch code {
	case "refund_denied", "card_required", "not_refundable", "foreign_payment", "no_dispatch":
		return declineRefundDenied
	case "invalid_amount":
		return declineBadRefundAmt // core's or the cloud's ceiling: nothing was sent
	case "unauthorized", "unauthenticated":
		return declineAuthFailed
	case "device_role_forbidden", "not_onboarded", "not_configured", "disabled", "mode_mismatch", "provider_unavailable":
		return code
	}
	return declineUnknown // offline/failed/5xx: never claim "failed" without proof
}
