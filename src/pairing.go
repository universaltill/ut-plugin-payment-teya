package main

// payment.teya.pairing (ADR-0261 s2): the plugin side of the pairing-code
// flow. Teya makes a six-digit code; the owner types it on the machine under
// Menu, POS integrations. The till shows the code and polls. Everything goes
// through the broker ops pairing_start / pairing_status; the cloud holds the
// store credentials sealed and they never reach this plugin: only a neutral
// whitelist (state, terminal id) is passed on.
//
// Contract ASSUMED, NOT DOCUMENTED (ADR-0261 s2 only names POST
// /poslink/v1/epos/pairings and an events stream at .../pairings/{id}/events;
// the broker ops below, their answers and the states are our assumption for
// ut-docs#8263/#8264, to be proved on staging):
//   pairing_start  {idempotency_key} -> {pairing_id, pairing_code, expires_in}
//   pairing_status {pairing_id}      -> {state: pending|paired|expired|failed, terminal_id}
// The `.pairing` hook is also our own: payment-provider-contract.md has no
// pairing op and the ADR-0261 s3 manifest line does not list it (needs a core
// card, see the notes file).

import (
	"encoding/json"
	"regexp"
	"time"
)

var pairingCodeRe = regexp.MustCompile(`^[0-9]{6}$`)

// pairingFail / pairingUnknown build the neutral answers (never a secret).
func pairingFail(reason string) []byte {
	out, _ := json.Marshal(map[string]any{"state": "failed", "reason": reason})
	return out
}

func pairingUnknown(reason string) []byte {
	out, _ := json.Marshal(map[string]any{"state": "unknown", "reason": reason})
	return out
}

// definitePairingCodes prove the pairing cannot go on. Every other code
// (offline, timeout, http_5xx, rate_limited, a new one) may be a lost reply
// while the owner is typing the code, so it stays unknown (never ends a pairing).
var definitePairingCodes = map[string]bool{"not_found": true, "not_onboarded": true,
	"not_configured": true, "unauthorized": true, "disabled": true, "reader_mode_mismatch": true}

func pairingCodeAnswer(code string) []byte {
	if definitePairingCodes[code] {
		return pairingFail(code)
	}
	return pairingUnknown("transport_unavailable")
}

// pairingAnswer is the stdout JSON of the hook.
func pairingAnswer(b brokerAPI, now time.Time, p eventPayload) []byte {
	switch p.Op {
	case "start":
		return pairingStart(b, now, p)
	case "status":
		return pairingStatus(b, p)
	}
	return pairingUnknown("unsupported_op")
}

func pairingStart(b brokerAPI, now time.Time, p eventPayload) []byte {
	if p.EventID == "" {
		return pairingFail("invalid_request") // a constant key would replay an old pairing
	}
	raw, ok := call(b, opPairingStart, map[string]any{"idempotency_key": idemKey("pairing", p.EventID)})
	if !ok {
		logf("teya: pairing start: broker unreachable")
		return pairingUnknown("transport_unavailable")
	}
	if c := errCode(raw); c != "" {
		logf("teya: pairing start refused")
		if c == "rate_limited" { // definite: nothing started; the UI says "too many tries, wait an hour" (ADR-0261 s2: 5 per shop per hour)
			return pairingFail("rate_limited")
		}
		return pairingCodeAnswer(c)
	}
	var r struct {
		ID        string `json:"pairing_id"`
		Code      string `json:"pairing_code"`
		ExpiresIn int64  `json:"expires_in"`
	}
	if json.Unmarshal(raw, &r) != nil || !validReaderID(r.ID) || !pairingCodeRe.MatchString(r.Code) {
		// A pairing may exist at Teya: unknown, and a retry with the same
		// request id (same Idempotency-Key) returns it.
		return pairingUnknown("teya_error")
	}
	if r.ExpiresIn <= 0 || r.ExpiresIn > 3600 {
		r.ExpiresIn = 600 // ADR-0261 s2: 10 minutes
	}
	out, _ := json.Marshal(map[string]any{"state": "pending", "pairing_id": r.ID, "pairing_code": r.Code,
		"expires_at": now.UTC().Add(time.Duration(r.ExpiresIn) * time.Second).Format(time.RFC3339)})
	logf("teya: pairing started") // fixed text: no part of the id or code is logged
	return out
}

func pairingStatus(b brokerAPI, p eventPayload) []byte {
	if !validReaderID(p.PairingID) {
		return pairingFail(declineInvalidReader)
	}
	raw, ok := call(b, opPairingStatus, map[string]any{"pairing_id": p.PairingID})
	if !ok {
		return pairingUnknown("transport_unavailable") // a lost poll never ends a pairing
	}
	if c := errCode(raw); c != "" {
		return pairingCodeAnswer(c)
	}
	var r struct {
		State      string `json:"state"`
		TerminalID string `json:"terminal_id"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return pairingUnknown("teya_error")
	}
	res := map[string]any{}
	switch r.State {
	case "pending", "expired", "failed":
		res["state"] = r.State
	case "paired":
		res["state"] = "paired"
		if !validReaderID(r.TerminalID) { // paired but nothing usable to show
			return pairingUnknown("teya_error")
		}
		res["reader_id"] = r.TerminalID
		logf("teya: pairing completed")
	default:
		res["state"] = "unknown"
	}
	out, _ := json.Marshal(res)
	return out
}
