package main

// payment.teya.readers (ADR-0261 s3; contract: payment-provider-contract.md).
// Read-only. Ops "list" (the store's card machines, so a manager adds one
// without typing an id) and "state". No per-plugin reader-ID setting exists:
// the core Card readers page owns the readers (ut-docs#8253). "busy" only
// while a payment request is in progress on that machine (never from a
// finished one, the Stripe v1.11.2 rule); anything unclear is "unknown",
// which stays selectable: a health check never declines a sale.

import (
	"encoding/json"
	"regexp"
)

const (
	maxReaders           = 16
	declineInvalidReader = "invalid_reader"
)

// reasonNotReported: the machine is listed for this shop, but Teya has no
// field saying it is switched on. Not a failed check, and never "ready". A till
// that does not know the word drops it.
const reasonNotReported = "state_not_reported"

var readerIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validReaderID(id string) bool { return readerIDRe.MatchString(id) }

type readerState struct {
	ReaderID string `json:"reader_id"`
	State    string `json:"state"` // ready | busy | offline | needs_setup | unknown
	Reason   string `json:"reason,omitempty"`
}

type listedReader struct {
	ReaderID string `json:"reader_id"`
	Label    string `json:"label"`
	State    string `json:"state"`
}

// terminalInfo is the translated terminal (broker.go): the registry id and the
// shop's own name for the machine. No serial number, TID, model or merchant id.
type terminalInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Teya says nothing about a machine being on or off line (the terminals list
// has no such field), so a listed machine is "unknown" (stays selectable)
// unless a payment request is in progress on it: then it is "busy".
func stateOf(busy bool) string {
	if busy {
		return "busy"
	}
	return "unknown"
}

// stateReason maps a broker error to a reader state and reason.
func stateReason(code string) (state, reason string) {
	switch code {
	case "not_onboarded", "not_configured":
		return "needs_setup", code
	case "":
		return "unknown", ""
	}
	return "unknown", code
}

// activeStatuses: a payment request in one of these is still on the machine.
var activeStatuses = []string{"NEW", "IN_PROGRESS", "CANCELLING"}

// busyTerminals: the store's machines with a payment request in progress
// (payment_list by status, one call per status, the store id added by the
// cloud). A failed read marks nothing busy: busy is never guessed.
func busyTerminals(b brokerAPI) map[string]bool {
	busy := map[string]bool{}
	for _, st := range activeStatuses {
		raw, ok := call(b, opPaymentList, map[string]string{"status": st, "transaction_type": "SALE", "limit": "50"})
		if !ok || errCode(raw) != "" {
			continue
		}
		var r struct {
			Items []struct {
				TerminalID string `json:"terminal_id"`
			} `json:"items"`
		}
		if json.Unmarshal(raw, &r) == nil {
			for _, it := range r.Items {
				busy[it.TerminalID] = true
			}
		}
	}
	return busy
}

// readerStates answers with ONE terminals_list call for all refs (core gives
// the hook about 3 s in total), not one call per reader.
func readerStates(b brokerAPI, refs []string) []readerState {
	if len(refs) > maxReaders {
		refs = refs[:maxReaders]
	}
	out := make([]readerState, 0, len(refs))
	var terms, busy map[string]bool
	listed, listErr := false, ""
	for _, ref := range refs {
		rs := readerState{ReaderID: ref, State: "unknown"}
		if _, ok := teyaTerminal(ref); !ok {
			rs.Reason = declineInvalidReader
			out = append(out, rs)
			continue
		}
		if !listed {
			listed = true
			terms = map[string]bool{}
			raw, ok := call(b, opTerminalsList, struct{}{})
			switch {
			case !ok:
				logf("teya: readers: broker unreachable")
			case errCode(raw) != "":
				listErr = errCode(raw)
			default:
				var r struct {
					Terminals []terminalInfo `json:"terminals"`
				}
				if json.Unmarshal(raw, &r) == nil {
					for _, t := range r.Terminals {
						terms[t.ID] = true
					}
				}
				busy = busyTerminals(b)
			}
		}
		switch {
		case listErr != "":
			rs.State, rs.Reason = stateReason(listErr)
		case terms[ref]:
			rs.State = stateOf(busy[ref])
			if rs.State == "unknown" {
				rs.Reason = reasonNotReported
			}
		}
		out = append(out, rs)
	}
	return out
}

func listReaders(b brokerAPI) ([]listedReader, string) {
	raw, ok := call(b, opTerminalsList, struct{}{})
	if !ok {
		return nil, "network_error"
	}
	if c := errCode(raw); c != "" {
		return nil, c
	}
	var r struct {
		Terminals []terminalInfo `json:"terminals"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return nil, "teya_error"
	}
	rows := []listedReader{}
	for _, t := range r.Terminals {
		if len(rows) >= maxReaders {
			break
		}
		if !validReaderID(t.ID) {
			continue
		}
		rows = append(rows, listedReader{ReaderID: t.ID, Label: t.Label, State: stateOf(false)})
	}
	return rows, ""
}

// readersAnswer is the stdout JSON of the hook. Any other op answers an empty
// list.
func readersAnswer(b brokerAPI, p eventPayload) []byte {
	switch p.Op {
	case "list":
		rows, reason := listReaders(b)
		resp := map[string]any{"readers": rows}
		if reason != "" {
			resp = map[string]any{"readers": []listedReader{}, "error": reason}
		}
		out, _ := json.Marshal(resp)
		return out
	case "state":
		out, _ := json.Marshal(map[string]any{"readers": readerStates(b, p.Readers)})
		return out
	}
	return []byte(`{"readers":[]}`)
}
