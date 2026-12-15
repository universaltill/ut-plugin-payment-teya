package main

// A fake POSLink server (loopback httptest, no real network) that follows the
// DOCUMENTED behaviour of Teya's API (spec v1.2): payment requests with a
// required Idempotency-Key, a status per request, PATCH to CANCELLING,
// terminals per store, referenced refunds. It is NOT a recording of Teya: the
// UNVERIFIED parts (early status names, reason strings, tip field) are marked
// [U] in ADR-0261 and are proved on staging / the mock app.
//
// fakeBroker plays the ut-cloud broker: it turns the plugin's broker ops into
// POSLink HTTP calls against the fake. That mapping is the contract card #8263
// implements in ut-cloud.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time        { return c.t }
func (c *fakeClock) sleep(d time.Duration) { c.t = c.t.Add(d) }

type memKV struct {
	m       map[string]string
	refuse  bool
	puts    int
	maxKeys int
}

func newKV() *memKV                    { return &memKV{m: map[string]string{}} }
func (k *memKV) get(key string) string { return k.m[key] }
func (k *memKV) put(key string, v []byte) error {
	if k.refuse {
		return fmt.Errorf("refused")
	}
	k.puts++
	k.m[key] = string(v)
	return nil
}

type fakeRequest struct {
	ID, Terminal, Ref, Status, Reason string
	Amount, Tip                       int64
	Created                           time.Time
	Key                               string
}

type fakePOSLink struct {
	mu        sync.Mutex
	clk       *fakeClock
	srv       *httptest.Server
	reqs      map[string]*fakeRequest
	byKey     map[string]*fakeRequest
	terminals map[string]bool // id -> online
	refunds   map[string]string
	seq       int
	// behaviour
	tapAfter   time.Duration // customer taps this long after creation (0 = never)
	outcome    string        // final status after tapAfter: SUCCESSFUL | FAILED
	reason     string
	tip        int64
	loseStart  bool // process the start but drop the reply (client sees a failure)
	status401  bool
	refundCode int
	calls      []string
	cancelWins bool // a requested cancel ends the request CANCELLED
	// pairing: POST /poslink/v1/epos/pairings is named by ADR-0261; the GET
	// /pairings/{id} poll, PENDING/COMPLETED/EXPIRED and the answer shapes are
	// ASSUMED, NOT DOCUMENTED (the ADR only names an events stream)
	pairings    map[string]*fakePairing
	pairByKey   map[string]*fakePairing
	pairTapped  bool // the owner typed the code on the machine
	pairExpired bool
}

type fakePairing struct{ ID, Code, Key string }

func newFake(t *testing.T, clk *fakeClock) *fakePOSLink {
	f := &fakePOSLink{clk: clk, reqs: map[string]*fakeRequest{}, byKey: map[string]*fakeRequest{},
		terminals: map[string]bool{"term_test_1": true}, refunds: map[string]string{},
		tapAfter: 3 * time.Second, outcome: "SUCCESSFUL", refundCode: 200}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

// view applies the script to a request lazily, by the fake clock.
func (f *fakePOSLink) view(r *fakeRequest) *fakeRequest {
	if r.Status == "CANCELLING" && f.cancelWins {
		r.Status = "CANCELLED"
	}
	if (r.Status == "IN_PROGRESS" || r.Status == "CANCELLING") && f.tapAfter > 0 && f.clk.now().Sub(r.Created) >= f.tapAfter {
		r.Status, r.Reason, r.Tip = f.outcome, f.reason, f.tip
		if f.outcome != "SUCCESSFUL" {
			r.Tip = 0
		}
	}
	return r
}

func (f *fakePOSLink) busy(term string) bool {
	for _, r := range f.reqs {
		f.view(r)
		if r.Terminal == term && (r.Status == "IN_PROGRESS" || r.Status == "CANCELLING") {
			return true
		}
	}
	return false
}

func (f *fakePOSLink) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	body, _ := io.ReadAll(r.Body)
	if f.status401 {
		http.Error(w, "{}", 401)
		return
	}
	js := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	p := r.URL.Path
	switch {
	case r.Method == "POST" && p == "/poslink/v1/epos/pairings":
		key := r.Header.Get("Idempotency-Key")
		if key == "" || len(key) > 64 {
			js(400, map[string]any{})
			return
		}
		if f.pairings == nil {
			f.pairings, f.pairByKey = map[string]*fakePairing{}, map[string]*fakePairing{}
		}
		pr, ok := f.pairByKey[key]
		if !ok {
			n := len(f.pairings) + 1
			pr = &fakePairing{ID: fmt.Sprintf("pair_%d", n), Code: fmt.Sprintf("%06d", 123450+n), Key: key}
			f.pairings[pr.ID], f.pairByKey[key] = pr, pr
		}
		js(200, map[string]any{"pairing_id": pr.ID, "pairing_code": pr.Code, "expires_in": 600})
	case r.Method == "GET" && strings.HasPrefix(p, "/poslink/v1/epos/pairings/"):
		pr, ok := f.pairings[strings.TrimPrefix(p, "/poslink/v1/epos/pairings/")]
		if !ok {
			js(404, map[string]any{})
			return
		}
		switch {
		case f.pairExpired:
			js(200, map[string]any{"pairing_id": pr.ID, "status": "EXPIRED"})
		case f.pairTapped:
			// Teya returns the store credentials ONCE here; the broker seals them
			// and the plugin must never see them. The fake includes a canary.
			js(200, map[string]any{"pairing_id": pr.ID, "status": "COMPLETED", "terminal_id": "term_test_1",
				"client_id": "CANARY_CLIENT_ID", "client_secret": "CANARY_SECRET"})
		default:
			js(200, map[string]any{"pairing_id": pr.ID, "status": "PENDING"})
		}
	case r.Method == "POST" && p == "/poslink/v3/payment-requests":
		key := r.Header.Get("Idempotency-Key")
		if key == "" || len(key) > 64 {
			js(400, map[string]any{"error": "bad key"})
			return
		}
		if old, ok := f.byKey[key]; ok { // replay
			js(200, map[string]any{"payment_request_id": old.ID, "status": f.view(old).Status})
			return
		}
		var in struct {
			TerminalID string `json:"terminal_id"`
			Ref        string `json:"merchant_reference"`
			Amount     struct {
				Amount int64 `json:"amount"`
			} `json:"requested_amount"`
		}
		_ = json.Unmarshal(body, &in)
		if !f.terminals[in.TerminalID] {
			js(404, map[string]any{"error": "terminal"})
			return
		}
		if f.busy(in.TerminalID) {
			js(409, map[string]any{"error": "busy"})
			return
		}
		f.seq++
		nr := &fakeRequest{ID: fmt.Sprintf("pr_%d", f.seq), Terminal: in.TerminalID, Ref: in.Ref, Status: "IN_PROGRESS",
			Amount: in.Amount.Amount, Created: f.clk.now(), Key: key}
		f.reqs[nr.ID], f.byKey[key] = nr, nr
		if f.loseStart {
			f.loseStart = false
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			_ = c.Close()
			return
		}
		js(201, map[string]any{"payment_request_id": nr.ID, "status": nr.Status})
	case r.Method == "GET" && strings.HasPrefix(p, "/poslink/v3/payment-requests/"):
		rq := f.reqs[strings.TrimPrefix(p, "/poslink/v3/payment-requests/")]
		if rq == nil {
			js(404, map[string]any{})
			return
		}
		f.view(rq)
		js(200, map[string]any{"payment_request_id": rq.ID, "status": rq.Status, "status_reason": rq.Reason,
			"gateway_payment_id": "gw_" + rq.ID, "authorization_code": "A1B2C3", "amount": rq.Amount, "tip": rq.Tip})
	case r.Method == "GET" && p == "/poslink/v2/payment-requests":
		ref := r.URL.Query().Get("merchant_reference")
		for _, rq := range f.reqs {
			if rq.Ref == ref {
				f.view(rq)
				js(200, map[string]any{"items": []any{map[string]any{"payment_request_id": rq.ID, "status": rq.Status}}})
				return
			}
		}
		js(200, map[string]any{"items": []any{}})
	case r.Method == "PATCH" && strings.HasPrefix(p, "/poslink/v2/payment-requests/"):
		rq := f.reqs[strings.TrimPrefix(p, "/poslink/v2/payment-requests/")]
		if rq == nil {
			js(404, map[string]any{})
			return
		}
		if f.view(rq).Status == "IN_PROGRESS" {
			rq.Status = "CANCELLING"
		}
		js(200, map[string]any{"status": rq.Status})
	case r.Method == "GET" && strings.HasSuffix(p, "/terminals"):
		items := []any{}
		for id, on := range f.terminals {
			items = append(items, map[string]any{"terminal_id": id, "name": "Counter", "online": on, "serial_number": "SECRET-SERIAL"})
		}
		js(200, map[string]any{"items": items})
	case r.Method == "POST" && p == "/poslink/v2/refunds":
		var in struct {
			Ref    string `json:"gateway_payment_id"`
			Amount int64  `json:"amount"`
		}
		_ = json.Unmarshal(body, &in)
		key := r.Header.Get("Idempotency-Key")
		if id, ok := f.refunds[key]; ok {
			js(200, map[string]any{"refund_id": id, "status": "SUCCESSFUL"})
			return
		}
		if f.refundCode != 200 {
			js(f.refundCode, map[string]any{})
			return
		}
		id := fmt.Sprintf("rf_%d", len(f.refunds)+1)
		f.refunds[key] = id
		js(200, map[string]any{"refund_id": id, "status": "SUCCESSFUL"})
	default:
		js(404, map[string]any{})
	}
}

// fakeBroker is the ut-cloud broker's mapping, over the fake server.
// noKeepAlive: Go retries an idempotent-looking POST on a reused connection,
// which would hide a lost reply.
var noKeepAlive = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

type fakeBroker struct {
	f       *fakePOSLink
	down    bool // host cannot reach the broker at all
	connect bool
	leak    bool     // broker wrongly forwards credentials (plugin must drop them)
	log     []string // ops seen (no bodies)
	keys    []string // Idempotency-Key values sent to POSLink starts/refunds
}

func newBroker(f *fakePOSLink) *fakeBroker { return &fakeBroker{f: f, connect: true} }

func errBody(code string) []byte { return []byte(`{"error":{"code":"` + code + `"}}`) }

func (b *fakeBroker) http(method, path string, hdr map[string]string, body any) (int, []byte) {
	var rd io.Reader
	if body != nil {
		j, _ := json.Marshal(body)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, b.f.srv.URL+path, rd)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := noKeepAlive.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (b *fakeBroker) providerCall(provider, op string, in []byte) ([]byte, int32) {
	b.log = append(b.log, op)
	if b.down {
		return nil, -3
	}
	if provider != "teya" {
		return nil, -4
	}
	if !b.connect {
		return errBody("not_onboarded"), 12
	}
	var m map[string]any
	_ = json.Unmarshal(in, &m)
	str := func(k string) string { s, _ := m[k].(string); return s }
	num := func(k string) int64 { f, _ := m[k].(float64); return int64(f) }
	ret := func(v any) ([]byte, int32) { j, _ := json.Marshal(v); return j, int32(len(j)) }
	switch op {
	case opPaymentStart:
		b.keys = append(b.keys, str("idempotency_key"))
		st, out := b.http("POST", "/poslink/v3/payment-requests", map[string]string{"Idempotency-Key": str("idempotency_key")},
			map[string]any{"terminal_id": str("terminal_id"), "merchant_reference": str("merchant_reference"),
				"requested_amount": map[string]any{"amount": num("amount_minor"), "currency": str("currency"), "tip": 0}})
		switch {
		case st == 0 || st >= 500:
			return errBody("offline"), 20
		case st == 401 || st == 403:
			return errBody("unauthorized"), 12
		case st == 409:
			return errBody("terminal_busy"), 12
		case st == 404:
			return errBody("terminal_offline"), 12
		case st/100 != 2:
			return errBody("provider_unavailable"), 12
		}
		var r struct {
			ID string `json:"payment_request_id"`
		}
		_ = json.Unmarshal(out, &r)
		return ret(map[string]any{"id": r.ID, "status": "CREATED"})
	case opPaymentStatus:
		if ref := str("merchant_reference"); ref != "" {
			st, out := b.http("GET", "/poslink/v2/payment-requests?merchant_reference="+ref, nil, nil)
			if st == 0 {
				return errBody("offline"), 20
			}
			var l struct {
				Items []struct {
					ID string `json:"payment_request_id"`
				} `json:"items"`
			}
			_ = json.Unmarshal(out, &l)
			if len(l.Items) == 0 {
				return errBody("not_found"), 12
			}
			return ret(map[string]any{"id": l.Items[0].ID, "status": "IN_PROGRESS"})
		}
		st, out := b.http("GET", "/poslink/v3/payment-requests/"+str("id"), nil, nil)
		if st == 0 || st >= 500 {
			return errBody("offline"), 20
		}
		if st == 404 {
			return errBody("not_found"), 12
		}
		var r struct {
			ID, Status, Reason, GW, Auth string
			Amount, Tip                  int64
		}
		var raw map[string]any
		_ = json.Unmarshal(out, &raw)
		r.ID, _ = raw["payment_request_id"].(string)
		r.Status, _ = raw["status"].(string)
		r.Reason, _ = raw["status_reason"].(string)
		r.GW, _ = raw["gateway_payment_id"].(string)
		r.Auth, _ = raw["authorization_code"].(string)
		a, _ := raw["amount"].(float64)
		t, _ := raw["tip"].(float64)
		return ret(map[string]any{"id": r.ID, "status": r.Status, "status_reason": r.Reason, "transaction_ref": r.GW,
			"auth_code": r.Auth, "amount_minor": int64(a) + int64(t), "tip_minor": int64(t)})
	case opPaymentCancel:
		st, _ := b.http("PATCH", "/poslink/v2/payment-requests/"+str("id"), nil, map[string]any{"status": "CANCELLING"})
		if st == 0 {
			return errBody("offline"), 20
		}
		return ret(map[string]any{"status": "CANCELLING"})
	case opTerminalsList:
		_, out := b.http("GET", "/poslink/v2/stores/store_test_1/terminals", nil, nil)
		var l struct {
			Items []struct {
				ID     string `json:"terminal_id"`
				Name   string `json:"name"`
				Online bool   `json:"online"`
			} `json:"items"`
		}
		_ = json.Unmarshal(out, &l)
		rows := []map[string]any{}
		for _, t := range l.Items {
			rows = append(rows, map[string]any{"id": t.ID, "label": t.Name, "online": t.Online, "busy": b.f.busyLocked(t.ID)})
		}
		return ret(map[string]any{"terminals": rows})
	case opPairingStart:
		st, out := b.http("POST", "/poslink/v1/epos/pairings", map[string]string{"Idempotency-Key": str("idempotency_key")}, map[string]any{})
		switch {
		case st == 0 || st >= 500:
			return errBody("offline"), 20
		case st == 429:
			return errBody("rate_limited"), 12
		case st/100 != 2:
			return errBody("provider_unavailable"), 12
		}
		var r struct {
			ID, Code string
			Exp      int64
		}
		var raw map[string]any
		_ = json.Unmarshal(out, &raw)
		r.ID, _ = raw["pairing_id"].(string)
		r.Code, _ = raw["pairing_code"].(string)
		e, _ := raw["expires_in"].(float64)
		return ret(map[string]any{"pairing_id": r.ID, "pairing_code": r.Code, "expires_in": int64(e)})
	case opPairingStatus:
		st, out := b.http("GET", "/poslink/v1/epos/pairings/"+str("pairing_id"), nil, nil)
		if st == 0 || st >= 500 {
			return errBody("offline"), 20
		}
		if st == 404 {
			return errBody("not_found"), 12
		}
		var raw map[string]any
		_ = json.Unmarshal(out, &raw)
		// the broker answers a neutral view and never forwards credentials
		// ... except this fake can be told to leak, to prove the plugin filters.
		view := map[string]any{"state": map[string]string{"PENDING": "pending", "COMPLETED": "paired", "EXPIRED": "expired"}[raw["status"].(string)]}
		if view["state"] == "paired" {
			view["terminal_id"] = raw["terminal_id"]
			if b.leak {
				view["client_secret"] = raw["client_secret"]
			}
		}
		return ret(view)
	case opRefund:
		st, out := b.http("POST", "/poslink/v2/refunds", map[string]string{"Idempotency-Key": str("idempotency_key")},
			map[string]any{"gateway_payment_id": str("transaction_ref"), "amount": num("amount_minor")})
		switch {
		case st == 0 || st >= 500:
			return errBody("offline"), 20
		case st == 403:
			return errBody("refund_denied"), 12
		case st/100 != 2:
			return errBody("provider_unavailable"), 12
		}
		var r struct {
			ID     string `json:"refund_id"`
			Status string `json:"status"`
		}
		_ = json.Unmarshal(out, &r)
		return ret(map[string]any{"id": r.ID, "status": r.Status})
	}
	return errBody("unknown_op"), 12
}

func (f *fakePOSLink) busyLocked(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.busy(id)
}
