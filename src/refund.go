package main

// payment.teya.refund (ADR-0261 s5; contract: payment-provider-contract.md,
// "Finding the original payment"). A refund goes by transaction_ref through the
// broker (a referenced refund); the reader an original leg was paid on is
// context only and never blocks it. Everything is validated before any call.

import (
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

const (
	maxLegs             = 16
	declineUnknownOrig  = "unknown_original_payment"
	declineTooManyLegs  = "too_many_original_payments"
	declineBadRefundAmt = "invalid_refund_amount"
	declineRefundPart   = "refund_partial"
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
// (Idempotency-Key is per event + leg + amount). A decline is said only when no
// leg of this refund can have reached Teya, in this call or an earlier one
// (refundlog.go); otherwise it is outcome_unknown, so nobody refunds again.
func refundMain(b brokerAPI, clk clock, kv kvStore, ev event) (string, string) {
	p := ev.Payload
	legs, reason := planLegs(p)
	if reason != "" {
		return "", reason
	}
	// A refund of an earlier payment carries the sale's own currency (none:
	// Teya uses the original's). Off the list, HUF included, it is refused
	// before any call: nothing is refunded.
	if upperCode(p.Currency) != "" && unsupportedCurrency(p.Currency) {
		return "", declineCurrency
	}
	slot, before, err := claimRefund(kv, clk, ev.ID)
	if err != nil {
		logf("teya: refund not sent: %v", err)
		if errors.Is(err, errRefundUnreadable) {
			return "", declineUnknown // an earlier call may have been sent: we cannot see it
		}
		return "", declineRefundNotSent
	}
	if before == refundFailed {
		return "", declineRefundDenied // Teya's final word on this refund: not asked again
	}
	sent := before != "" // a call of this refund may have reached Teya
	mark := func(state string) {
		if ok, err := putRefund(kv, clk, slot, refundHash(ev.ID), state); err != nil || !ok {
			logf("teya: refund record not updated: %v", err) // it stays open: the safe side
		}
	}
	done := 0
	last := ""
	for _, l := range legs {
		req := map[string]any{
			"idempotency_key":    refundKey(ev.ID, l),
			"merchant_reference": shortRef("refund", ev.ID, l.ref, strconv.FormatInt(l.amount, 10)),
			"transaction_ref":    l.ref, // the payment's gateway_payment_id
			"amount_minor":       l.amount,
			"currency":           upperCode(p.Currency),
		}
		raw, ok := call(b, opRefund, req)
		for i := 1; i < refundRepeats && ok && errCode(raw) == "" && refundStatus(raw) == "PENDING"; i++ {
			sent = true
			clk.sleep(refundWait)
			raw, ok = call(b, opRefund, req)
		}
		fail := ""
		switch code := errCode(raw); {
		case !ok:
			fail = declineUnknown // a lost reply: the refund may have happened
		case code != "":
			if fail = refundDecline(code); sent {
				fail = declineUnknown // true of this call only, not of the ones before
			} else if fail != declineUnknown {
				mark(refundClean) // refused at the very first call: nothing was sent
			}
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
				switch fail = declineRefundDenied; {
				case done > 0: // refund_partial below; the record stays open
				case before != "" && len(legs) > 1:
					fail = declineUnknown // an earlier call may have refunded a later part
				default: // no other part was ever sent
					mark(refundFailed)
				}
			case r.Status != "SUCCESS": // PENDING or unclear: money may move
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
		sent = true
		done++
	}
	mark(refundDone)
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

// refundDecline words a refusal for the till, which counts a refund as refused
// only for the reasons on a fixed list (payment-provider-contract.md):
// refund_denied = Teya refused it for good, refund_not_sent = nothing left the
// till or the cloud. Everything else, also a code we do not know, is unknown.
func refundDecline(code string) string {
	switch code {
	case "refund_denied":
		return declineRefundDenied
	case "invalid_amount":
		return declineBadRefundAmt // core's or the cloud's ceiling: nothing was sent
	case "foreign_payment", "no_dispatch", "unauthorized", "unauthenticated", "device_role_forbidden",
		"not_onboarded", "not_configured", "disabled", "mode_mismatch", "provider_unavailable":
		logf("teya: refund not sent: %s", code)
		return declineRefundNotSent
	}
	return declineUnknown // offline/failed/5xx: never claim a refusal without proof
}
