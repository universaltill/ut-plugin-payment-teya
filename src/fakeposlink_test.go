package main

// A fake POSLink server (loopback httptest, no real network) that follows the
// DOCUMENTED API (temp copy of Teya's OpenAPI, v3 payment requests, v2
// cancel/list/terminals/refunds) and what the sandbox run proved on
// 2026-12-16 (status words, refund words, gateway_payment_id as the refund
// reference). It is NOT a recording of Teya.
//
// fakeBroker plays core + the ut-cloud relay (ADR-0265 s1): it reads the REAL
// manifest.json connect.relay block and, for each relay op the plugin sends,
// checks it the way the cloud engine does (op allow-list, path params, query
// names, body cap, idempotency header, binding), fills {account} / the
// account field / the account query with the store id, sends it to the fake
// POSLink and answers {status, body}. So a test passing here proves the
// plugin's requests match its own descriptor.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// Test ids: made up, UUID-shaped like Teya's, never a real terminal or TID.
const (
	termUUID  = "00000000-0000-4000-8000-000000000001"
	termRef   = "tu_00000000000040008000000000000001"
	otherRef  = "tu_00000000000040008000000000000099" // a machine the store does not have
	storeTest = "00000000-0000-4000-8000-00000000aaaa"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time        { return c.t }
func (c *fakeClock) sleep(d time.Duration) { c.t = c.t.Add(d) }

type memKV struct {
	m        map[string]string
	refuse   bool
	broken   bool // every read fails (not "no such key")
	puts     int
	refuseK  string           // only this key is refused
	forget   bool             // put says yes and keeps nothing
	afterPut func(key string) // another plugin call writing in between
	onRead   func(key string) // the same, just before a read
	maxKeys  int
}

func newKV() *memKV { return &memKV{m: map[string]string{}} }
func (k *memKV) get(key string) string {
	v, _ := k.read(key)
	return v
}
func (k *memKV) read(key string) (string, error) {
	if k.onRead != nil {
		k.onRead(key)
	}
	if k.broken {
		return "", fmt.Errorf("unreadable")
	}
	return k.m[key], nil
}
func (k *memKV) put(key string, v []byte) error {
	if k.refuse || key == k.refuseK && key != "" {
		return fmt.Errorf("refused")
	}
	if len(v) > 64<<10 {
		return fmt.Errorf("value over the host's 64 KiB")
	}
	k.puts++
	if k.forget {
		return nil
	}
	k.m[key] = string(v)
	if k.afterPut != nil {
		k.afterPut(key)
	}
	return nil
}

type fakeRequest struct {
	ID, Terminal, Ref, Status, Reason string
	Amount, Tip, ReqTip               int64
	Type                              string
	Created                           time.Time
	Key                               string
	Body                              string // the body the key was first used with
}

type fakePOSLink struct {
	mu        sync.Mutex
	clk       *fakeClock
	srv       *httptest.Server
	reqs      map[string]*fakeRequest
	byKey     map[string]*fakeRequest
	terminals map[string]string // terminal id -> the shop's name for it
	refunds   map[string]string
	refundN   map[string]int // calls per refund key
	seq       int
	// behaviour
	tapAfter     time.Duration // customer taps this long after creation (0 = never)
	outcome      string        // final status after tapAfter: SUCCESSFUL | FAILED
	reason       string
	tip          int64
	status401    bool
	refundCode   int
	refundErr    string // the code in a refused refund's body ("" = FORBIDDEN, "-" = no readable body)
	refundStatus string // the refund answer's status word (default SUCCESS)
	refundPend   int    // the first n answers of a refund key say PENDING
	calls        []string
	cancelWins   bool // a requested cancel ends the request CANCELLED
	// pairing: POST /poslink/v1/epos/pairings answers the DOCUMENTED shape
	// (pairing_id, user_code, expires_in; Teya dropped expires_at in 2026-12). Teya documents an SSE events stream,
	// not a poll: the GET /pairings/{id} poll and PENDING/COMPLETED/EXPIRED here
	// stand in for what the cloud engine makes of it (ASSUMED)
	pairings    map[string]*fakePairing
	pairByKey   map[string]*fakePairing
	pairTapped  bool // the owner typed the code on the machine
	pairExpired bool
	extras      *fakeExtras
	// cannotCancelHTTP: the HTTP status of a cancel on an ended request (the spec
	// lists the CANNOT_CANCEL_* body among the 200 examples; 409 is also possible).
	cannotCancelHTTP int
	reusedCode       string // the code of a 409 for a key reused with another body
	ignoreRef        bool   // the list ignores merchant_reference
}

type fakePairing struct{ ID, Code, Key string }

func newFake(t *testing.T, clk *fakeClock) *fakePOSLink {
	f := &fakePOSLink{clk: clk, reqs: map[string]*fakeRequest{}, byKey: map[string]*fakeRequest{},
		terminals: map[string]string{termUUID: "Counter"}, refunds: map[string]string{}, refundN: map[string]int{},
		tapAfter: 3 * time.Second, outcome: "SUCCESSFUL", cannotCancelHTTP: 200, refundCode: 201, refundStatus: "SUCCESS", reusedCode: "IDEMPOTENCY_KEY_REUSED"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

// view applies the script to a request lazily, by the fake clock.
func (f *fakePOSLink) view(r *fakeRequest) *fakeRequest {
	if r.Status == "CANCELLING" && f.cancelWins {
		r.Status, r.Reason = "CANCELLED", "CANCELLED_BY_EPOS"
	}
	if (r.Status == "NEW" || r.Status == "IN_PROGRESS" || r.Status == "CANCELLING") && f.tapAfter > 0 && f.clk.now().Sub(r.Created) >= f.tapAfter {
		r.Status, r.Reason, r.Tip = f.outcome, f.reason, f.tip
		if r.Tip == 0 {
			r.Tip = r.ReqTip
		}
		if f.outcome != "SUCCESSFUL" {
			r.Tip = 0
		}
	}
	return r
}

func active(st string) bool { return st == "NEW" || st == "IN_PROGRESS" || st == "CANCELLING" }

func (f *fakePOSLink) busy(term string) bool {
	for _, r := range f.reqs {
		f.view(r)
		if r.Terminal == term && active(r.Status) {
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
		http.Error(w, `{"code":"UNAUTHORIZED"}`, 401)
		return
	}
	if f.handleExtra(w, r, body) {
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
		js(201, map[string]any{"pairing_id": pr.ID, "user_code": pr.Code,
			"expires_in": 300})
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
			js(200, map[string]any{"pairing_id": pr.ID, "status": "COMPLETED", "terminal_id": termUUID,
				"client_id": "CANARY_CLIENT_ID", "client_secret": "CANARY_SECRET"})
		default:
			js(200, map[string]any{"pairing_id": pr.ID, "status": "PENDING"})
		}
	case r.Method == "POST" && p == "/poslink/v3/payment-requests":
		key := r.Header.Get("Idempotency-Key")
		if key == "" || len(key) > 64 {
			js(400, map[string]any{"code": "BAD_REQUEST"})
			return
		}
		if old, ok := f.byKey[key]; ok && old.Body != string(body) {
			js(409, map[string]any{"code": f.reusedCode}) // spec createPaymentV3, 409 examples
			return
		} else if ok { // replay: the same answer
			js(201, map[string]any{"payment_request_id": old.ID, "status": f.view(old).Status})
			return
		}
		var in struct {
			StoreID    string `json:"store_id"`
			TerminalID string `json:"terminal_id"`
			Ref        string `json:"merchant_reference"`
			Type       string `json:"transaction_type"`
			Amount     struct {
				Amount   int64  `json:"amount"`
				Currency string `json:"currency"`
				Tip      int64  `json:"tip"`
			} `json:"requested_amount"`
		}
		_ = json.Unmarshal(body, &in)
		if in.StoreID != storeTest || (in.Type != "SALE" && in.Type != "REFUND") || in.Amount.Tip < 0 || in.Ref == "" || len(in.Ref) > 100 || in.Amount.Amount < 1 || len(in.Amount.Currency) != 3 {
			js(400, map[string]any{"code": "BAD_REQUEST"})
			return
		}
		if _, ok := f.terminals[in.TerminalID]; !ok {
			js(404, map[string]any{"code": "TERMINAL_NOT_FOUND"})
			return
		}
		if f.busy(in.TerminalID) {
			js(409, map[string]any{"code": "CONFLICT"})
			return
		}
		f.seq++
		nr := &fakeRequest{ID: fmt.Sprintf("pr_%d", f.seq), Terminal: in.TerminalID, Ref: in.Ref, Status: "NEW",
			Amount: in.Amount.Amount, ReqTip: in.Amount.Tip, Type: in.Type, Created: f.clk.now(), Key: key, Body: string(body)}
		f.reqs[nr.ID], f.byKey[key] = nr, nr
		js(201, map[string]any{"payment_request_id": nr.ID, "status": nr.Status, "transaction_type": in.Type,
			"requested_amount": map[string]any{"amount": nr.Amount, "currency": in.Amount.Currency, "tip": nr.ReqTip}})
	case r.Method == "GET" && strings.HasPrefix(p, "/poslink/v3/payment-requests/"):
		rq := f.reqs[strings.TrimPrefix(p, "/poslink/v3/payment-requests/")]
		if rq == nil {
			js(404, map[string]any{"code": "NOT_FOUND"})
			return
		}
		f.view(rq)
		out := map[string]any{"payment_request_id": rq.ID, "status": rq.Status, "transaction_type": rq.Type,
			"requested_amount": map[string]any{"amount": rq.Amount, "currency": "GBP", "tip": rq.Tip}}
		if rq.Reason != "" {
			out["status_reason"] = rq.Reason
		}
		if rq.Status == "SUCCESSFUL" {
			out["gateway_payment_id"] = "gw_" + rq.ID
			out["metadata"] = map[string]any{"payment_method_details": map[string]any{
				"authorisation_code": "A1B2C3", "card": map[string]any{"brand": "MASTERCARD", "last4": "0037"}}}
		}
		js(200, out)
	case r.Method == "GET" && p == "/poslink/v2/payment-requests":
		q := r.URL.Query()
		if q.Get("store_id") != storeTest {
			js(400, map[string]any{"code": "BAD_REQUEST"}) // store_id is required (sandbox-proven)
			return
		}
		items := []any{}
		for _, rq := range f.reqs {
			f.view(rq)
			if (q.Get("status") == "" || q.Get("status") == rq.Status) && (q.Get("terminal_id") == "" || q.Get("terminal_id") == rq.Terminal) &&
				(f.ignoreRef || q.Get("merchant_reference") == "" || q.Get("merchant_reference") == rq.Ref) { // exact match (docs, 2026-12)
				items = append(items, map[string]any{"payment_request_id": rq.ID, "status": rq.Status, "terminal_id": rq.Terminal, "merchant_reference": rq.Ref})
			}
		}
		js(200, map[string]any{"payment_requests": items})
	case r.Method == "PATCH" && strings.HasPrefix(p, "/poslink/v2/payment-requests/"):
		rq := f.reqs[strings.TrimPrefix(p, "/poslink/v2/payment-requests/")]
		var in struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(body, &in)
		if rq == nil || in.Status != "CANCELLING" {
			js(404, map[string]any{"code": "NOT_FOUND"})
			return
		}
		if st := f.view(rq).Status; st == "NEW" || st == "IN_PROGRESS" {
			rq.Status = "CANCELLING"
		} else if st == "SUCCESSFUL" || st == "FAILED" || st == "CANCELLED" { // already ended (spec: CANNOT_CANCEL_*)
			js(f.cannotCancelHTTP, map[string]any{"code": "CANNOT_CANCEL_" + st + "_PAYMENT_REQUEST", "description": "already ended"})
			return
		}
		js(200, map[string]any{"payment_request_id": rq.ID, "status": rq.Status})
	case r.Method == "GET" && p == "/poslink/v2/stores/"+storeTest+"/terminals":
		items := []any{}
		for id, name := range f.terminals {
			items = append(items, map[string]any{"terminal_id": id, "terminal_name": name, "device_model": "PAX_A920", "serial_number": "SECRET-SERIAL"})
		}
		js(200, map[string]any{"terminals": items})
	case r.Method == "POST" && p == "/poslink/v2/refunds":
		var in struct {
			TransactionID string `json:"transaction_id"`
			Amount        int64  `json:"amount"`
			Ref           string `json:"merchant_reference"`
		}
		_ = json.Unmarshal(body, &in)
		if in.TransactionID == "" || in.Amount < 1 || len(in.Ref) > 30 {
			js(400, map[string]any{"code": "BAD_REQUEST"})
			return
		}
		if in.TransactionID == "gw_missing" {
			js(404, map[string]any{"code": "TRANSACTION_NOT_FOUND"})
			return
		}
		if f.refundCode != 201 {
			switch f.refundErr {
			case "-":
				js(f.refundCode, map[string]any{})
			case "":
				js(f.refundCode, map[string]any{"code": "FORBIDDEN"})
			default:
				js(f.refundCode, map[string]any{"code": f.refundErr})
			}
			return
		}
		key := r.Header.Get("Idempotency-Key")
		f.refundN[key]++
		status := f.refundStatus
		if f.refundN[key] <= f.refundPend {
			status = "PENDING"
		}
		id, ok := f.refunds[key]
		if !ok {
			id = fmt.Sprintf("rf_%d", len(f.refunds)+1)
			f.refunds[key] = id
		}
		js(201, map[string]any{"transaction_id": id, "status": status, "transaction_type": "REFUND",
			"refund_amount": map[string]any{"amount": in.Amount, "currency": "GBP"}})
	default:
		js(404, map[string]any{})
	}
}

// ---- the relay (core + cloud), driven by the real manifest ----

// noKeepAlive: Go retries an idempotent-looking POST on a reused connection,
// which would hide a lost reply.
var noKeepAlive = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

type relayOpSpec struct {
	Method       string   `json:"method"`
	Path         string   `json:"path"`
	Query        []string `json:"query"`
	BodyMax      int      `json:"body_max"`
	Idempotency  string   `json:"idempotency_header"`
	Binding      string   `json:"binding"`
	Amount       string   `json:"amount"`
	Currency     string   `json:"currency"`
	AccountField string   `json:"account_field"`
	AccountQuery string   `json:"account_query"`
	Roles        []string `json:"roles"`
	BodyFields   []string `json:"body_fields"`
}

func manifestRelay(t *testing.T) map[string]relayOpSpec {
	t.Helper()
	raw, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Connect struct {
			Relay map[string]relayOpSpec `json:"relay"`
		} `json:"connect"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || len(m.Connect.Relay) == 0 {
		t.Fatalf("manifest connect.relay: %v", err)
	}
	return m.Connect.Relay
}

// unseededRelay are the relay ops of hooks core does not call yet (display,
// print, config, store, tab, the unreferenced card refund). They are NOT in
// the manifest: its connect block must equal the cloud's reviewed Teya seed
// (connectseed_test.go), which does not allow them. Kept here so the code
// behind those hooks stays tested; adding one to the manifest needs a reviewed
// change of the cloud seed first.
func unseededRelay(t *testing.T) map[string]relayOpSpec {
	t.Helper()
	raw, err := os.ReadFile("testdata/relay-unseeded.json")
	if err != nil {
		t.Fatal(err)
	}
	var ops map[string]relayOpSpec
	if err := json.Unmarshal(raw, &ops); err != nil || len(ops) == 0 {
		t.Fatalf("testdata/relay-unseeded.json: %v", err)
	}
	return ops
}

// testRelay is what the fake cloud allows in tests: the seed plus the
// unseeded ops above.
func testRelay(t *testing.T) map[string]relayOpSpec {
	ops := manifestRelay(t)
	for k, v := range unseededRelay(t) {
		if _, dup := ops[k]; dup {
			t.Fatalf("op %s is both in the manifest and in the unseeded list", k)
		}
		ops[k] = v
	}
	return ops
}

type fakeBroker struct {
	f       *fakePOSLink
	ops     map[string]relayOpSpec
	down    bool // host cannot reach the broker at all
	connect bool
	lose    string // relay op whose reply is lost once AFTER the request reached Teya
	// refusals: relay codes the cloud answers BEFORE sending anything, one per
	// call of the op, in order ("" lets that call through).
	refusals map[string][]string
	// bind is core's binding for this dispatch (nil = none): the cloud checks
	// the start's amount and the refund ceiling against it.
	bind *struct {
		amount, maxRefund int64
		currency          string
	}
	log  []string // ops seen (no bodies)
	keys []string // Idempotency-Key values sent with starts and refunds
	sent []string // request bodies as sent to POSLink (for assertions)
}

func newBroker(f *fakePOSLink) *fakeBroker { return &fakeBroker{f: f, connect: true} }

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

var (
	relayValRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	fakeCursorRe = regexp.MustCompile(`^[A-Za-z0-9_=-]{1,200}$`)
	paramRe      = regexp.MustCompile(`\{param:([a-z_]+)\}`)
)

func (b *fakeBroker) refuse(code string) ([]byte, int32) {
	j := errBody(code)
	return j, int32(len(j))
}

// ptr reads a JSON pointer of a decoded object.
func ptr(m map[string]any, p string) any {
	var cur any = m
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		mm, _ := cur.(map[string]any)
		cur = mm[part]
	}
	return cur
}

func (b *fakeBroker) providerCall(provider, op string, in []byte) ([]byte, int32) {
	b.log = append(b.log, op)
	if b.down {
		return nil, -3
	}
	if provider != "teya" {
		return nil, -4
	}
	if q := b.refusals[op]; len(q) > 0 {
		b.refusals[op] = q[1:]
		if q[0] != "" {
			return b.refuse(q[0])
		}
	}
	if b.ops == nil {
		return b.refuse("not_supported")
	}
	spec, ok := b.ops[op]
	if !ok {
		return b.refuse("op_not_allowed")
	}
	if !b.connect {
		return b.refuse("not_connected")
	}
	var env struct {
		Params         map[string]string `json:"params"`
		Query          map[string]string `json:"query"`
		Body           map[string]any    `json:"body"`
		IdempotencyKey string            `json:"idempotency_key"`
	}
	dec := json.NewDecoder(bytes.NewReader(in))
	dec.DisallowUnknownFields() // core refuses any other key (the binding is core's)
	if dec.Decode(&env) != nil {
		return b.refuse("invalid_request")
	}
	path := spec.Path
	names := paramRe.FindAllStringSubmatch(path, -1)
	if len(names) != len(env.Params) {
		return b.refuse("invalid_request")
	}
	for _, n := range names {
		v := env.Params[n[1]]
		if !relayValRe.MatchString(v) {
			return b.refuse("invalid_request")
		}
		path = strings.ReplaceAll(path, n[0], v)
	}
	path = strings.ReplaceAll(path, "{account}", storeTest)
	q := url.Values{}
	for k, v := range env.Query {
		if !contains(spec.Query, k) || !(relayValRe.MatchString(v) || ((k == "after" || k == "before") && fakeCursorRe.MatchString(v))) {
			return b.refuse("invalid_request")
		}
		q.Set(k, v)
	}
	if spec.AccountQuery != "" {
		q.Set(spec.AccountQuery, storeTest)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var body any
	if env.Body != nil {
		j, _ := json.Marshal(env.Body)
		if spec.BodyMax == 0 || len(j) > spec.BodyMax {
			return b.refuse("invalid_request")
		}
		if spec.AccountField != "" {
			env.Body[spec.AccountField] = storeTest
		}
		body = env.Body
		j, _ = json.Marshal(env.Body)
		b.sent = append(b.sent, op+" "+string(j))
	}
	if (spec.Idempotency != "") != (env.IdempotencyKey != "") {
		return b.refuse("invalid_request")
	}
	if spec.Binding != "" {
		if b.bind == nil || env.Body == nil {
			return b.refuse("binding_mismatch")
		}
		amt, _ := ptr(env.Body, spec.Amount).(float64)
		switch spec.Binding {
		case "authorize":
			cur, _ := ptr(env.Body, spec.Currency).(string)
			if int64(amt) != b.bind.amount || !strings.EqualFold(cur, b.bind.currency) {
				return b.refuse("binding_mismatch")
			}
		case "refund":
			if int64(amt) < 1 || int64(amt) > b.bind.maxRefund {
				return b.refuse("binding_mismatch")
			}
		}
	}
	hdr := map[string]string{}
	if spec.Idempotency != "" {
		hdr[spec.Idempotency] = env.IdempotencyKey
		b.keys = append(b.keys, env.IdempotencyKey)
	}
	st, out := b.http(spec.Method, path, hdr, body)
	if st == 0 || b.lose == op {
		b.lose = ""
		return b.refuse("provider_unavailable") // the cloud's "outcome unknown"
	}
	ans := map[string]any{"status": st, "body": json.RawMessage("null")}
	if json.Valid(bytes.TrimSpace(out)) && len(bytes.TrimSpace(out)) > 0 {
		ans["body"] = json.RawMessage(bytes.TrimSpace(out))
	}
	j, _ := json.Marshal(ans)
	return j, int32(len(j))
}

func (b *fakeBroker) bindAuthorize(amount int64, currency string) {
	b.bind = &struct {
		amount, maxRefund int64
		currency          string
	}{amount: amount, currency: currency}
}

func (b *fakeBroker) bindRefund(max int64) {
	b.bind = &struct {
		amount, maxRefund int64
		currency          string
	}{maxRefund: max}
}
