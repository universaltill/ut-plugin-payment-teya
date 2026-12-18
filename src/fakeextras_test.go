package main

// The extra POSLink endpoints of the fake (customer display, print on the
// machine, store config, store read, receipt text, Pay at Table tabs). Shapes
// follow the DOCUMENTED API (temp/teya/poslink-openapi.yaml); behaviour the
// spec does not state is marked [U]. None of it is a recording of Teya, and
// none of it has run against the sandbox.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type fakeDisplay struct {
	Ref  string
	Body map[string]any
	Rev  int
}

type fakeTab struct {
	ID, Name, Ref, Status, Currency string
	Total, Paid                     int64
	Bill                            map[string]any
	LastErr                         string
}

type fakeExtras struct {
	displays map[string]*fakeDisplay // terminal -> basket
	dispKeys map[string]string       // idempotency key -> body JSON
	prints   []map[string]any
	configs  map[string]string
	tabs     map[string]*fakeTab
	tabOrder []string
	tabByKey map[string]*fakeTab
	storeRaw any // answer of GET /stores/{id}; nil = a Store object
	// behaviours
	displayBusy bool // 409 REQUEST_IN_PROGRESS
	printStatus string
}

func (f *fakePOSLink) ex() *fakeExtras {
	if f.extras == nil {
		f.extras = &fakeExtras{displays: map[string]*fakeDisplay{}, dispKeys: map[string]string{}, configs: map[string]string{},
			tabs: map[string]*fakeTab{}, tabByKey: map[string]*fakeTab{}, printStatus: "PRINTED"}
	}
	return f.extras
}

func okDoc(m map[string]any) bool {
	rows, _ := m["rows"].([]any)
	if len(rows) < 1 || len(rows) > 150 {
		return false
	}
	for _, r := range rows {
		row, _ := r.(map[string]any)
		switch row["type"] {
		case "Divider", "Spacer":
		case "Items":
			items, _ := row["items"].([]any)
			if len(items) < 1 || len(items) > 10 {
				return false
			}
			for _, it := range items {
				e, _ := it.(map[string]any)
				if e["type"] != "Text" || e["text"] == "" || e["text"] == nil {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

func (f *fakePOSLink) handleExtra(w http.ResponseWriter, r *http.Request, raw []byte) bool {
	p := r.URL.Path
	pre := "/poslink/v1/stores/" + storeTest
	js := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	x := f.ex()
	switch {
	case r.Method == "GET" && strings.HasPrefix(p, "/poslink/v3/payment-requests/") && strings.HasSuffix(p, "/receipt-text"):
		rq := f.reqs[strings.TrimSuffix(strings.TrimPrefix(p, "/poslink/v3/payment-requests/"), "/receipt-text")]
		if rq == nil || f.view(rq).Status != "SUCCESSFUL" {
			js(404, map[string]any{"code": "NOT_FOUND"})
			return true
		}
		js(200, map[string]any{"receipt_text": "MERCHANT COPY\nSALE 10.00 GBP\nCARD ****0037\n"})
		return true
	case strings.HasPrefix(p, pre+"/terminals/") && strings.HasSuffix(p, "/customer-display"):
		term := strings.TrimSuffix(strings.TrimPrefix(p, pre+"/terminals/"), "/customer-display")
		if _, ok := f.terminals[term]; !ok {
			js(403, map[string]any{"code": "FORBIDDEN"})
			return true
		}
		switch r.Method {
		case "POST", "PUT":
			key := r.Header.Get("Idempotency-Key")
			bref, _ := body["basket_reference"].(string)
			bk, _ := body["basket"].(map[string]any)
			lines, _ := bk["lines"].([]any)
			cur, _ := bk["currency"].(string)
			if key == "" || len(key) > 64 || bref == "" || len(bref) > 100 || bk == nil || bk["lines"] == nil || len(lines) > 200 || len(cur) != 3 || bk["total_amount"] == nil {
				js(400, map[string]any{"code": "BAD_REQUEST"})
				return true
			}
			if x.displayBusy {
				js(409, map[string]any{"code": "REQUEST_IN_PROGRESS"})
				return true
			}
			j, _ := json.Marshal(body)
			if old, ok := x.dispKeys[key]; ok && old != string(j) {
				js(409, map[string]any{"code": "IDEMPOTENCY_KEY_REUSED"})
				return true
			}
			x.dispKeys[key] = string(j)
			cur2 := x.displays[term]
			if r.Method == "PUT" {
				if cur2 == nil {
					js(404, map[string]any{"code": "DISPLAY_NOT_FOUND"})
					return true
				}
				if cur2.Ref != bref {
					js(409, map[string]any{"code": "BASKET_REFERENCE_MISMATCH"})
					return true
				}
			}
			rev := 1
			if cur2 != nil {
				rev = cur2.Rev + 1
			}
			x.displays[term] = &fakeDisplay{Ref: bref, Body: body, Rev: rev}
			code := 201
			if r.Method == "PUT" {
				code = 200
			}
			js(code, map[string]any{"store_id": storeTest, "terminal_id": term, "status": "ACTIVE", "basket_reference": bref, "revision": rev})
		case "GET":
			d := x.displays[term]
			if d == nil {
				js(404, map[string]any{"code": "DISPLAY_NOT_FOUND"})
				return true
			}
			js(200, map[string]any{"store_id": storeTest, "terminal_id": term, "status": "ACTIVE", "basket_reference": d.Ref, "revision": d.Rev, "basket": d.Body["basket"]})
		case "DELETE":
			delete(x.displays, term)
			js(204, nil)
		}
		return true
	case r.Method == "POST" && p == "/poslink/v1/receipt-requests":
		pm, _ := body["print_model"].(map[string]any)
		tid, _ := body["terminal_id"].(string)
		if body["store_id"] != storeTest || f.terminals[tid] == "" || pm == nil || !okDoc(pm) {
			js(400, map[string]any{"code": "BAD_REQUEST"})
			return true
		}
		x.prints = append(x.prints, body)
		js(201, map[string]any{"receipt_id": fmt.Sprintf("rcpt_%d", len(x.prints)), "status": "NOT_PRINTED"})
		return true
	case r.Method == "GET" && strings.HasPrefix(p, "/poslink/v1/receipt-requests/") && strings.HasSuffix(p, "/status"):
		js(200, map[string]any{"receipt_id": "rcpt_1", "status": x.printStatus, "status_reason": nil})
		return true
	case r.Method == "PUT" && strings.HasPrefix(p, pre+"/configs/"):
		key := strings.TrimPrefix(p, pre+"/configs/")
		v, _ := body["value"].(string)
		if key != "PAT_ENABLED" || (v != "true" && v != "false") {
			js(400, map[string]any{"code": "BAD_REQUEST"})
			return true
		}
		x.configs[key] = v
		js(200, map[string]any{"key": key, "value": v})
		return true
	case r.Method == "GET" && p == pre:
		if x.storeRaw != nil {
			js(200, x.storeRaw)
			return true
		}
		js(200, map[string]any{"id": storeTest, "name": "Test Store",
			"address": map[string]any{"city": "Leeds", "street_address_line_1": "1 Test Street"}})
		return true
	case p == "/poslink/v1/tabs" && r.Method == "POST":
		key := r.Header.Get("Idempotency-Key")
		if key == "" || len(key) > 64 {
			js(400, map[string]any{"code": "BAD_REQUEST"})
			return true
		}
		if old, ok := x.tabByKey[key]; ok {
			js(201, tabJSON(old))
			return true
		}
		name, _ := body["tab_name"].(string)
		ref, _ := body["merchant_reference"].(string)
		cur, _ := body["currency_code"].(string)
		if body["store_id"] != storeTest || name == "" || len(name) > 100 || ref == "" || len(ref) > 100 || len(cur) != 3 {
			js(400, map[string]any{"code": "BAD_REQUEST"})
			return true
		}
		t := &fakeTab{ID: fmt.Sprintf("00000000-0000-4000-8000-0000000b%04d", len(x.tabs)+1), Name: name, Ref: ref, Currency: cur, Status: "OPEN"}
		x.tabs[t.ID], x.tabByKey[key] = t, t
		x.tabOrder = append(x.tabOrder, t.ID)
		js(201, tabJSON(t))
		return true
	case p == "/poslink/v1/tabs" && r.Method == "GET":
		q := r.URL.Query()
		if q.Get("store_id") != storeTest {
			js(400, map[string]any{"code": "BAD_REQUEST"})
			return true
		}
		items := []any{}
		for _, id := range x.tabOrder {
			t := x.tabs[id]
			if (q.Get("status") == "" || q.Get("status") == t.Status) && (q.Get("merchant_reference") == "" || q.Get("merchant_reference") == t.Ref) {
				items = append(items, tabJSON(t))
			}
		}
		js(200, map[string]any{"tabs": items, "paging": map[string]any{"cursors": map[string]any{"after": "MTY1NTMxMDI0MDAwMHxkZmM0"}}})
		return true
	case strings.HasPrefix(p, "/poslink/v1/tabs/"):
		rest := strings.TrimPrefix(p, "/poslink/v1/tabs/")
		id, sub, _ := strings.Cut(rest, "/")
		t := x.tabs[id]
		if t == nil {
			js(404, map[string]any{"code": "TAB_NOT_FOUND"})
			return true
		}
		switch {
		case sub == "" && r.Method == "GET":
			js(200, tabJSON(t))
		case sub == "" && r.Method == "PATCH":
			if ta, ok := body["total_amount"].(map[string]any); ok {
				t.Total = int64(ta["amount"].(float64))
			}
			if n, ok := body["tab_name"].(string); ok {
				t.Name = n
			}
			js(200, tabJSON(t))
		case sub == "" && r.Method == "DELETE":
			if t.Status == "PAYING" || t.Status == "CLOSED" {
				js(409, map[string]any{"code": "INVALID_STATE"})
				return true
			}
			t.Status = "CLOSED"
			js(200, map[string]any{"tab_id": t.ID, "status": "CLOSED", "closed_at": "2026-12-17T10:00:00Z"})
		case sub == "bill" && r.Method == "POST":
			ta, _ := body["total_amount"].(map[string]any)
			pm, _ := body["print_model"].(map[string]any)
			tid, _ := body["terminal_id"].(string)
			if ta == nil || tid == "" || (pm != nil && !okDoc(pm)) {
				js(400, map[string]any{"code": "BAD_REQUEST"})
				return true
			}
			t.Bill = body
			js(200, map[string]any{"tab_id": t.ID, "status": t.Status, "showing_bill_terminal_id": tid})
		case sub == "errors" && r.Method == "POST":
			code, _ := body["error_code"].(string)
			msg, _ := body["message"].(string)
			switch code {
			case "TABLE_NOT_FOUND", "BILL_ALREADY_SETTLED", "EPOS_ERROR", "REQUEST_REJECTED":
			default:
				js(400, map[string]any{"code": "BAD_REQUEST"})
				return true
			}
			if msg == "" || body["terminal_id"] == nil {
				js(400, map[string]any{"code": "BAD_REQUEST"})
				return true
			}
			t.LastErr = code
			js(200, map[string]any{"tab_id": t.ID, "error_code": code})
		default:
			js(404, map[string]any{})
		}
		return true
	}
	return false
}

func tabJSON(t *fakeTab) map[string]any {
	return map[string]any{"tab_id": t.ID, "store_id": storeTest, "tab_name": t.Name, "merchant_reference": t.Ref, "status": t.Status,
		"total_amount": map[string]any{"amount": t.Total, "currency": t.Currency}, "total_paid": t.Paid, "remaining": t.Total - t.Paid,
		"payment_requests": []any{}}
}
