package main

import (
	"sort"
	"strings"
	"testing"
)

// ut-docs#8548: the cloud's validator now needs a closed list of body fields on
// every refund-bound op. The list is exactly the fields the plugin sends, so the
// same manifest passes the cloud's old and new validator.
func TestRefundBodyFieldsAreClosedAndMatchWhatIsSent(t *testing.T) {
	ops := manifestRelay(t)
	got := append([]string(nil), ops[opRefund].BodyFields...)
	sort.Strings(got)
	want := []string{"/amount", "/currency", "/merchant_reference", "/transaction_id"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("refund body_fields = %v, want %v", got, want)
	}
	env, code := toRelay(opRefund, map[string]any{"transaction_ref": "gw_1", "amount_minor": 100, "currency": "gbp",
		"merchant_reference": "r1", "idempotency_key": "k1"})
	if code != "" {
		t.Fatalf("refund request refused: %s", code)
	}
	body := env.Body
	for k := range body {
		found := false
		for _, f := range want {
			found = found || f == "/"+k
		}
		if !found {
			t.Errorf("the plugin sends %q, which the manifest does not list", k)
		}
	}
}
