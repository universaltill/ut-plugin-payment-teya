package main

import (
	"strings"
	"testing"
)

// Extra fields (credentials) in a happy broker answer are dropped; a broker
// error code carrying a secret or the pairing code is never logged or echoed;
// an empty/garbage reply is unknown, never failed.
func TestPairingExtraFieldsDroppedAndGarbageIsUnknown(t *testing.T) {
	var logs []string
	logHook = func(m string) { logs = append(logs, m) }
	defer func() { logHook = nil }()
	now := newRig(t).clk.now()
	cases := map[string]string{
		"start":  `{"pairing_id":"pair_1","pairing_code":"654321","expires_in":600,"api_key":"CANARY","store_token":"CANARY"}`,
		"status": `{"state":"paired","terminal_id":"T-1","api_key":"CANARY","secret":"CANARY"}`,
	}
	for op, body := range cases {
		out := string(pairingAnswer(&fixedBroker{out: body}, now, eventPayload{Op: op, EventID: "e", PairingID: "pair_1"}))
		if strings.Contains(out, "CANARY") || strings.Contains(out, "api_key") {
			t.Errorf("%s leaked: %s", op, out)
		}
	}
	for _, body := range []string{``, `not json`, `[]`, `{"error":{"code":"CANARY654321"}}`} {
		for _, op := range []string{"start", "status"} {
			out := string(pairingAnswer(&fixedBroker{out: body}, now, eventPayload{Op: op, EventID: "e", PairingID: "pair_1"}))
			if strings.Contains(out, "CANARY") || strings.Contains(out, "654321") {
				t.Errorf("%s %q echoed broker text: %s", op, body, out)
			}
			if !strings.Contains(out, `"unknown"`) {
				t.Errorf("%s %q must be unknown, got %s", op, body, out)
			}
		}
	}
	for _, l := range logs {
		if strings.Contains(l, "654321") || strings.Contains(l, "CANARY") || strings.Contains(l, "pair_1") {
			t.Errorf("log leak: %q", l)
		}
	}
}
