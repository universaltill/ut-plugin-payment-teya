package main

// The plugin's only route to Teya: core's payment broker (ADR-0261). The
// plugin holds no Teya credential and builds no Teya URL; every call is
// `payment_provider_call("teya", op, body)` and the cloud talks to POSLink.
// Untagged so `go test` covers it; main.go (wasip1) wires the host.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// brokerAPI: rc < 0 is a host code (-2 not permitted, -3 internal/oversize,
// -4 bad args); otherwise the body is the broker's JSON answer.
type brokerAPI interface {
	providerCall(provider, op string, body []byte) ([]byte, int32)
}

type clock interface {
	now() time.Time
	sleep(time.Duration)
}

// Broker ops (ADR-0261 s1). status_of_connection and receipt_text belong to
// the cloud and my.; the plugin never calls them. pairing_* serves the
// till's Card readers page through the pairing hook (ADR-0261 s2).
const (
	opPairingStart  = "pairing_start"
	opPairingStatus = "pairing_status"
	opTerminalsList = "terminals_list"
	opPaymentStart  = "payment_start"
	opPaymentStatus = "payment_status"
	opPaymentCancel = "payment_cancel"
	opRefund        = "refund"
)

type brokerError struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

// errCode is the code of a broker failure answer, "" for none.
func errCode(raw []byte) string {
	var e brokerError
	if json.Unmarshal(raw, &e) != nil {
		return ""
	}
	return e.Error.Code
}

// call marshals body, calls the broker and reports a transport failure
// (host code < 0 or an empty answer) as ok=false. A broker error answer is
// ok=true with the code in errCode(raw).
func call(b brokerAPI, op string, body any) (raw []byte, ok bool) {
	in, err := json.Marshal(body)
	if err != nil {
		return nil, false
	}
	out, rc := b.providerCall("teya", op, in)
	if rc < 0 || len(out) == 0 {
		return nil, false
	}
	return out, true
}

// idemKey makes a Teya Idempotency-Key (max 64 chars) from any id: the event
// id is ~65 chars and contains ':' for a reversal, so it is hashed, never
// truncated (payment contract, reversal ids).
func idemKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return "ut-" + hex.EncodeToString(h.Sum(nil))[:40]
}
