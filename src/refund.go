package main

// payment.teya.refund (ADR-0261 s5; contract: payment-provider-contract.md,
// "Finding the original payment"). A refund goes by transaction_ref through the
// broker (a referenced refund); the reader an original leg was paid on is
// context only and never blocks it. Everything is validated before any call.

import (
	"encoding/json"
	"strconv"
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

// refundMain runs the plan. A refund failing after an earlier leg went through
// is refund_partial; a retry with the same event id replays the done legs
// (Idempotency-Key is per event + leg + amount).
func refundMain(b brokerAPI, ev event) (string, string) {
	p := ev.Payload
	legs, reason := planLegs(p)
	if reason != "" {
		return "", reason
	}
	done := 0
	last := ""
	for _, l := range legs {
		raw, ok := call(b, opRefund, map[string]any{
			"idempotency_key": idemKey("refund", ev.ID, l.ref, strconv.FormatInt(l.amount, 10)),
			"transaction_ref": l.ref,
			"amount_minor":    l.amount,
			"currency":        p.Currency,
		})
		fail := ""
		switch code := errCode(raw); {
		case !ok:
			fail = declineUnknown // a lost reply: the refund may have happened
		case code != "":
			fail = refundDecline(code)
		default:
			var r struct {
				Status string `json:"status"`
				ID     string `json:"id"`
			}
			switch {
			case json.Unmarshal(raw, &r) != nil:
				fail = declineUnknown
			case r.Status == "FAILED" || r.Status == "DECLINED":
				fail = declineRefundFailed
			case r.Status != stSuccessful: // pending or unclear: money may move
				fail = declineUnknown
			default:
				last = r.ID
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

func refundDecline(code string) string {
	switch code {
	case "refund_denied", "card_required", "not_refundable":
		return declineRefundDenied
	case "unauthorized", "unauthenticated":
		return declineAuthFailed
	case "device_role_forbidden", "not_onboarded", "not_configured", "disabled", "mode_mismatch":
		return code
	}
	return declineUnknown // offline/failed/5xx: never claim "failed" without proof
}
