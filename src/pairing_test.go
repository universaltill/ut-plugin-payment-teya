package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func pairing(t *testing.T, r *rig, p eventPayload) map[string]any {
	t.Helper()
	out := pairingAnswer(r.b, r.clk.now(), p)
	if strings.Contains(string(out), "CANARY") {
		t.Fatalf("credential reached the till: %s", out)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("bad json %s", out)
	}
	return m
}

func TestPairingStartShowsCodeAndExpiry(t *testing.T) {
	r := newRig(t)
	m := pairing(t, r, eventPayload{Op: "start", EventID: "pairreq-1"})
	if m["state"] != "pending" || m["pairing_code"] != "123451" || m["pairing_id"] != "pair_1" {
		t.Fatalf("got %v", m)
	}
	if m["expires_at"] != "2026-12-15T10:10:00Z" {
		t.Fatalf("expiry %v", m["expires_at"])
	}
}

func TestPairingStartSameRequestSamePairing(t *testing.T) {
	r := newRig(t)
	a := pairing(t, r, eventPayload{Op: "start", EventID: "pairreq-1"})
	b := pairing(t, r, eventPayload{Op: "start", EventID: "pairreq-1"})
	if a["pairing_id"] != b["pairing_id"] {
		t.Fatalf("a retry made a second pairing: %v %v", a, b)
	}
}

func TestPairingStartRefusesEmptyRequestID(t *testing.T) {
	r := newRig(t)
	m := pairing(t, r, eventPayload{Op: "start"})
	if m["state"] != "failed" || m["reason"] != "invalid_request" || len(r.b.log) != 0 {
		t.Fatalf("got %v calls %v", m, r.b.log)
	}
}

func TestPairingStartBrokerCodes(t *testing.T) {
	r := newRig(t)
	r.b.connect = false
	if m := pairing(t, r, eventPayload{Op: "start", EventID: "x"}); m["state"] != "failed" || m["reason"] != "not_onboarded" {
		t.Fatalf("got %v", m)
	}
	r = newRig(t)
	r.b.down = true
	if m := pairing(t, r, eventPayload{Op: "start", EventID: "x"}); m["state"] != "unknown" || m["reason"] != "transport_unavailable" {
		t.Fatalf("got %v", m)
	}
}

func TestPairingStatusPendingPairedExpired(t *testing.T) {
	r := newRig(t)
	m := pairing(t, r, eventPayload{Op: "start", EventID: "pairreq-1"})
	id := m["pairing_id"].(string)
	if s := pairing(t, r, eventPayload{Op: "status", PairingID: id}); s["state"] != "pending" {
		t.Fatalf("got %v", s)
	}
	r.f.pairTapped = true
	r.b.leak = true // even a leaking broker must not reach the till
	s := pairing(t, r, eventPayload{Op: "status", PairingID: id})
	if s["state"] != "paired" || s["reader_id"] != "term_test_1" {
		t.Fatalf("got %v", s)
	}
	if _, bad := s["client_secret"]; bad {
		t.Fatal("secret passed through")
	}
	r.f.pairTapped, r.f.pairExpired = false, true
	if s := pairing(t, r, eventPayload{Op: "status", PairingID: id}); s["state"] != "expired" {
		t.Fatalf("got %v", s)
	}
}

func TestPairingStatusValidatesIDAndNeverFailsOnTransient(t *testing.T) {
	r := newRig(t)
	if s := pairing(t, r, eventPayload{Op: "status", PairingID: "../x"}); s["state"] != "failed" || len(r.b.log) != 0 {
		t.Fatalf("got %v calls %v", s, r.b.log)
	}
	if s := pairing(t, r, eventPayload{Op: "status", PairingID: "pair_9"}); s["state"] != "failed" || s["reason"] != "not_found" {
		t.Fatalf("got %v", s)
	}
	r.b.down = true
	if s := pairing(t, r, eventPayload{Op: "status", PairingID: "pair_1"}); s["state"] != "unknown" {
		t.Fatalf("a lost poll must stay unknown, got %v", s)
	}
}

func TestPairingBadPairedTerminalIsNotListed(t *testing.T) {
	b := &fixedBroker{out: `{"state":"paired","terminal_id":"bad id!"}`}
	out := pairingAnswer(b, newRig(t).clk.now(), eventPayload{Op: "status", PairingID: "pair_1"})
	if strings.Contains(string(out), "bad id") {
		t.Fatalf("got %s", out)
	}
}

func TestPairingBadCodeFromBrokerIsRejected(t *testing.T) {
	b := &fixedBroker{out: `{"pairing_id":"pair_1","pairing_code":"12<script>","expires_in":600}`}
	out := pairingAnswer(b, newRig(t).clk.now(), eventPayload{Op: "start", EventID: "e"})
	if strings.Contains(string(out), "script") {
		t.Fatalf("got %s", out)
	}
}

func TestPairingUnknownOpAndNoCodeInLogs(t *testing.T) {
	r := newRig(t)
	var logs []string
	logHook = func(m string) { logs = append(logs, m) }
	defer func() { logHook = nil }()
	pairing(t, r, eventPayload{Op: "start", EventID: "pairreq-1"})
	b := &fixedBroker{out: `{"pairing_id":"pairing-WXYZ7731","pairing_code":"654321","expires_in":600}`}
	pairingAnswer(b, r.clk.now(), eventPayload{Op: "start", EventID: "e"})
	if len(logs) == 0 {
		t.Fatal("expected a fixed log line")
	}
	for _, l := range logs {
		if strings.Contains(l, "123451") || strings.Contains(l, "pair_1") || strings.Contains(l, "WXYZ7731") {
			t.Fatalf("log leaks code or id: %q", l)
		}
	}
	if s := pairing(t, r, eventPayload{Op: "nope"}); s["state"] != "unknown" {
		t.Fatalf("got %v", s)
	}
}

type fixedBroker struct{ out string }

func (f *fixedBroker) providerCall(p, op string, in []byte) ([]byte, int32) {
	return []byte(f.out), int32(len(f.out))
}

func TestPairingLostReplyCodesAreUnknownNeverFailed(t *testing.T) {
	for _, code := range []string{"offline", "failed", "timeout", "http_503", "provider_unavailable", "something_new"} {
		b := &fixedBroker{out: `{"error":{"code":"` + code + `"}}`}
		now := newRig(t).clk.now()
		if m := pairingAnswer(b, now, eventPayload{Op: "status", PairingID: "pair_1"}); !strings.Contains(string(m), `"unknown"`) {
			t.Errorf("status %s: %s", code, m)
		}
		if m := pairingAnswer(b, now, eventPayload{Op: "start", EventID: "e"}); !strings.Contains(string(m), `"unknown"`) {
			t.Errorf("start %s: %s", code, m)
		}
	}
}

func TestPairingDefiniteCodesFail(t *testing.T) {
	for _, code := range []string{"not_found", "not_onboarded", "unauthorized", "disabled", "reader_mode_mismatch"} {
		b := &fixedBroker{out: `{"error":{"code":"` + code + `"}}`}
		m := pairingAnswer(b, newRig(t).clk.now(), eventPayload{Op: "status", PairingID: "pair_1"})
		if !strings.Contains(string(m), `"failed"`) || !strings.Contains(string(m), code) {
			t.Errorf("%s: %s", code, m)
		}
	}
}

func TestPairingPairedWithBadTerminalIsUnknown(t *testing.T) {
	b := &fixedBroker{out: `{"state":"paired","terminal_id":"bad id!"}`}
	m := pairingAnswer(b, newRig(t).clk.now(), eventPayload{Op: "status", PairingID: "pair_1"})
	if !strings.Contains(string(m), `"unknown"`) {
		t.Fatalf("got %s", m)
	}
}

func TestPairingStartRateLimitedIsDefiniteNotNetworkTrouble(t *testing.T) {
	b := &fixedBroker{out: `{"error":{"code":"rate_limited"}}`}
	m := string(pairingAnswer(b, newRig(t).clk.now(), eventPayload{Op: "start", EventID: "e"}))
	if !strings.Contains(m, `"failed"`) || !strings.Contains(m, `"rate_limited"`) || strings.Contains(m, "transport") {
		t.Fatalf("got %s", m)
	}
}

// Malformed 2xx on start is unknown (a pairing may exist; same request id
// returns it), the same as on status.
func TestPairingMalformedSuccessIsUnknownOnStartAndStatus(t *testing.T) {
	now := newRig(t).clk.now()
	for _, body := range []string{`{"pairing_id":"pair_1"}`, `{"pairing_id":"pair_1","pairing_code":"12"}`, `{"pairing_code":"123456"}`} {
		if m := string(pairingAnswer(&fixedBroker{out: body}, now, eventPayload{Op: "start", EventID: "e"})); !strings.Contains(m, `"unknown"`) {
			t.Errorf("start %s: %s", body, m)
		}
	}
	if m := string(pairingAnswer(&fixedBroker{out: `{"state":"???"}`}, now, eventPayload{Op: "status", PairingID: "pair_1"})); !strings.Contains(m, `"unknown"`) {
		t.Errorf("status: %s", m)
	}
}

func TestPairingExpiryFallsBackTo600sWhenMissingOrAbsurd(t *testing.T) {
	now := newRig(t).clk.now()
	for _, exp := range []string{`0`, `-5`, `999999`} {
		b := &fixedBroker{out: `{"pairing_id":"pair_1","pairing_code":"123456","expires_in":` + exp + `}`}
		if m := string(pairingAnswer(b, now, eventPayload{Op: "start", EventID: "e"})); !strings.Contains(m, `"expires_at":"2026-12-15T10:10:00Z"`) {
			t.Errorf("expires_in %s: %s", exp, m)
		}
	}
	b := &fixedBroker{out: `{"pairing_id":"pair_1","pairing_code":"123456","expires_in":120}`}
	if m := string(pairingAnswer(b, now, eventPayload{Op: "start", EventID: "e"})); !strings.Contains(m, `"expires_at":"2026-12-15T10:02:00Z"`) {
		t.Errorf("120 s: %s", m)
	}
}
