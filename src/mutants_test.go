package main

import (
	"strings"
	"testing"
)

// Review of PR 9 (ut-docs#8548): two mutants the suite let live.

// A start answered with a code that does not prove "nothing created"
// (outcome_unknown) must NOT be recorded as clean: Pay again then looks for
// the request by our reference before it starts another one.
func TestAnUnknownStartIsNeverMarkedClean(t *testing.T) {
	r := newRig(t)
	r.b.refusals = map[string][]string{opPaymentStart: {"something_new"}}
	if o := r.pay("e", termRef, 500, "GBP"); o.approved || o.reason != declineUnknown {
		t.Fatalf("setup: want outcome_unknown, got %+v", o)
	}
	if rec := r.kv.m[attemptsKey]; strings.Contains(rec, `"c":true`) {
		t.Fatalf("an unknown start was recorded as clean: %s", rec)
	}
	r.b.log = nil
	r.pay("e", termRef, 500, "GBP")
	if len(r.b.log) == 0 || r.b.log[0] != opPaymentList {
		t.Fatalf("Pay again must search by reference first, calls %v", r.b.log)
	}
}

// readFound: only Teya's own "empty" with no matching item is a no.
func TestReadFoundNoneOnlyOnTeyasEmptyAnswer(t *testing.T) {
	const ref = "ref-1"
	for _, c := range []struct {
		raw, id string
		none    bool
	}{
		{`{"empty":true,"items":[]}`, "", true},
		{`{"items":[]}`, "", false},               // no "empty": no proof
		{`{"empty":false,"items":[]}`, "", false}, // no proof
		{`{"empty":true,"items":[{"id":"pr_1","merchant_reference":"ref-1","status":"PENDING"}]}`, "pr_1", false},
		{`{"items":[{"id":"pr_2","merchant_reference":"other","status":"SUCCESSFUL"}]}`, "", false},
		{`not json`, "", false},
	} {
		id, none := readFound([]byte(c.raw), ref)
		if id != c.id || none != c.none {
			t.Errorf("%s: got %q %v, want %q %v", c.raw, id, none, c.id, c.none)
		}
	}
}
