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

// terminalInfo is the broker's neutral terminal view. No serial number, TID
// or merchant id is carried: the broker drops them.
type terminalInfo struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Online bool   `json:"online"`
	Busy   bool   `json:"busy"` // a payment request is in progress on it
}

func stateOf(t terminalInfo) string {
	switch {
	case !t.Online:
		return "offline"
	case t.Busy:
		return "busy"
	}
	return "ready"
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

// readerStates answers with ONE terminals_list call for all refs (core gives
// the hook about 3 s in total), not one call per reader.
func readerStates(b brokerAPI, refs []string) []readerState {
	if len(refs) > maxReaders {
		refs = refs[:maxReaders]
	}
	out := make([]readerState, 0, len(refs))
	var terms map[string]terminalInfo
	listed, listErr := false, ""
	for _, ref := range refs {
		rs := readerState{ReaderID: ref, State: "unknown"}
		if !validReaderID(ref) {
			rs.Reason = declineInvalidReader
			out = append(out, rs)
			continue
		}
		if !listed {
			listed = true
			terms = map[string]terminalInfo{}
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
						terms[t.ID] = t
					}
				}
			}
		}
		if listErr != "" {
			rs.State, rs.Reason = stateReason(listErr)
		} else if t, ok := terms[ref]; ok {
			rs.State = stateOf(t)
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
		rows = append(rows, listedReader{ReaderID: t.ID, Label: t.Label, State: stateOf(t)})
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
