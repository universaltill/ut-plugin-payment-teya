package main

// Everything Teya offers beyond sale, refund, readers and pairing (matrix card
// #8547, owner 2026-12-16): the customer display, printing on the machine, the
// store's Pay at Table switch, the store name and Pay at Table tabs. Each is a
// relay op in manifest.json connect.relay; this file validates the till's
// request against POSLink's DOCUMENTED limits BEFORE any call, builds the
// relay envelope and maps the answer to {ok, ...} or {ok:false, error}.
//
// Rules shared with the rest of the plugin: no Teya URL or token (the cloud
// adds the store and the credential), a basket line, receipt text, tab name or
// id is never logged, only whitelisted fields are forwarded (a customer name
// in the till's basket never leaves), an answer that cannot be read is
// "offline" (outcome unknown), and a request with no Idempotency-Key (print,
// bill) is never repeated by the plugin.
//
// NOT here (needs core or cloud, see the report): the hooks core must call,
// the tab events stream and any settlement or report.

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxDisplayLines = 200 // CustomerDisplayBasket.lines
	maxPrintRows    = 150 // PrintDocument.rows
	maxRowText      = 200 // our own bound; Teya states none
	maxTabItems     = 100 // UpdateTabRequest.tab_item_data
	maxMoney        = int64(1) << 50
	// maxRelayBody is the most the cloud's connect block lets one relayed body
	// be (manifest.json body_max; the cloud parser caps it at 16384). A basket,
	// receipt or tab update that would marshal larger is refused here, before
	// any call, so nothing is sent that the cloud would refuse anyway.
	maxRelayBody = 16384
)

var (
	idRe     = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	wordRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	cursorRe = regexp.MustCompile(`^[A-Za-z0-9_=-]{1,200}$`)
	curRe    = regexp.MustCompile(`^[A-Z]{3}$`)
)

// patKey is the only store config the plugin sets (Pay at Table switch).
const patKey = "PAT_ENABLED"

func fail(code string) []byte { return []byte(`{"ok":false,"error":"` + code + `"}`) }

func okAnswer(m map[string]any) []byte {
	if m == nil {
		m = map[string]any{}
	}
	m["ok"] = true
	j, _ := json.Marshal(m)
	return j
}

// run sends one built request. A refusal that proves nothing was sent keeps its
// code; no answer at all is "offline" (unknown).
func run(b brokerAPI, op string, env relayEnv) (map[string]any, string) {
	if env.Body != nil {
		if j, err := json.Marshal(env.Body); err != nil || len(j) > maxRelayBody {
			return nil, "too_large" // refused before any call: nothing was sent
		}
	}
	in := map[string]any{"params": env.Params, "query": env.Query, "body": env.Body, "idempotency_key": env.IdempotencyKey}
	raw, ok := call(b, op, in)
	if !ok {
		return nil, "offline"
	}
	if c := errCode(raw); c != "" {
		return nil, c
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, "offline"
	}
	return m, ""
}

// extraAnswer is the stdout JSON of an extras hook. kind: display | print |
// config | store | tab. Never logs a request field.
func extraAnswer(b brokerAPI, kind string, p map[string]any) []byte {
	switch kind {
	case "display":
		return displayFlow(b, p)
	case "print":
		return printFlow(b, p)
	case "config":
		return configFlow(b, p)
	case "store":
		m, code := run(b, opStoreGet, relayEnv{})
		if code != "" {
			return fail(code)
		}
		return okAnswer(map[string]any{"name": m["name"]})
	case "tab":
		return tabFlow(b, p)
	}
	return fail("unsupported_op")
}

// ---- value helpers (all from decoded JSON) ----

func sv(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// money reads a non-negative whole number of minor units.
func money(m map[string]any, k string, required bool) (int64, bool) {
	v, present := m[k]
	if !present || v == nil {
		return 0, !required
	}
	f, ok := v.(float64)
	if !ok || f < 0 || f != float64(int64(f)) || int64(f) > maxMoney {
		return 0, false
	}
	return int64(f), true
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func currency(m map[string]any) (string, bool) {
	c := strings.ToUpper(sv(m, "currency"))
	return c, curRe.MatchString(c) && !unsupportedCurrency(c)
}

func terminalOf(p map[string]any) (string, bool) { return teyaTerminal(sv(p, "reader_id")) }

// ---- customer display ----

func cleanBasket(v any) (map[string]any, bool) {
	m, _ := v.(map[string]any)
	if m == nil {
		return nil, false
	}
	cur, ok := currency(m)
	if !ok {
		return nil, false
	}
	total, ok := money(m, "total_amount", true)
	if !ok {
		return nil, false
	}
	out := map[string]any{"currency": cur, "total_amount": total}
	for _, k := range []string{"subtotal_amount", "total_discount_amount", "total_tax_amount"} {
		if _, has := m[k]; has {
			n, ok := money(m, k, false)
			if !ok {
				return nil, false
			}
			out[k] = n
		}
	}
	lines, _ := m["lines"].([]any)
	if len(lines) > maxDisplayLines {
		return nil, false
	}
	cl := []any{}
	for _, it := range lines {
		l, _ := it.(map[string]any)
		name := cut(strings.TrimSpace(sv(l, "name")), 100)
		qty, qok := money(l, "quantity", true)
		unit, uok := money(l, "unit_gross_price_amount", true)
		lt, lok := money(l, "line_total_amount", true)
		if l == nil || name == "" || !qok || !uok || !lok || qty < 1 || qty > 9999 {
			return nil, false
		}
		line := map[string]any{"name": name, "quantity": qty, "unit_gross_price_amount": unit, "line_total_amount": lt}
		mods := []any{}
		ms, _ := l["modifiers"].([]any)
		if len(ms) > 20 {
			return nil, false
		}
		for _, mi := range ms {
			mm, _ := mi.(map[string]any)
			mn := cut(strings.TrimSpace(sv(mm, "name")), 100)
			mp, pok := money(mm, "unit_gross_price_amount", false)
			if mm == nil || mn == "" || !pok {
				return nil, false
			}
			mods = append(mods, map[string]any{"name": mn, "unit_gross_price_amount": mp})
		}
		line["modifiers"] = mods
		ds, ok := cleanDiscounts(l["discounts"], 5)
		if !ok {
			return nil, false
		}
		line["discounts"] = ds
		cl = append(cl, line)
	}
	out["lines"] = cl
	ds, ok := cleanDiscounts(m["discounts"], 10)
	if !ok {
		return nil, false
	}
	out["discounts"] = ds
	return out, true
}

func cleanDiscounts(v any, max int) ([]any, bool) {
	list, _ := v.([]any)
	if len(list) > max {
		return nil, false
	}
	out := []any{}
	for _, it := range list {
		d, _ := it.(map[string]any)
		a, ok := money(d, "amount", true)
		if d == nil || !ok {
			return nil, false
		}
		out = append(out, map[string]any{"amount": a})
	}
	return out, true
}

func displayFlow(b brokerAPI, p map[string]any) []byte {
	op := sv(p, "op")
	var rop string
	switch op {
	case "start":
		rop = opDisplayStart
	case "update":
		rop = opDisplayUpdate
	case "get":
		rop = opDisplayGet
	case "clear":
		rop = opDisplayClear
	default:
		return fail("unsupported_op")
	}
	term, ok := terminalOf(p)
	if !ok {
		return fail(declineInvalidReader)
	}
	env := relayEnv{Params: map[string]string{"terminal": term}}
	if op == "start" || op == "update" {
		ref := sv(p, "basket_reference")
		basket, ok := cleanBasket(p["basket"])
		if ref == "" || len(ref) > 100 || !ok {
			return fail("invalid_basket")
		}
		env.Body = map[string]any{"basket_reference": ref, "epos_instance_id": eposInstanceID, "basket": basket}
		j, _ := json.Marshal(env.Body) // map keys marshal sorted: the same basket, the same key
		env.IdempotencyKey = idemKey("display", rop, term, string(j))
	}
	m, code := run(b, rop, env)
	if code != "" {
		return fail(code)
	}
	return okAnswer(m)
}

// ---- print on the machine (also the body of a tab bill) ----

func cleanRows(v any) ([]any, bool) {
	list, _ := v.([]any)
	if len(list) < 1 || len(list) > maxPrintRows {
		return nil, false
	}
	rows := []any{}
	for _, it := range list {
		r, _ := it.(map[string]any)
		switch strings.ToLower(sv(r, "kind")) {
		case "divider":
			rows = append(rows, map[string]any{"type": "Divider"})
		case "spacer":
			rows = append(rows, map[string]any{"type": "Spacer"})
		case "text":
			text := cut(sv(r, "text"), maxRowText)
			if strings.TrimSpace(text) == "" {
				return nil, false
			}
			align := strings.ToUpper(sv(r, "align"))
			if align == "" {
				align = "LEFT"
			}
			if align != "LEFT" && align != "RIGHT" && align != "CENTER" {
				return nil, false
			}
			bold, _ := r["bold"].(bool)
			rows = append(rows, map[string]any{"type": "Items", "items": []any{
				map[string]any{"type": "Text", "text": text, "align": align, "bold": bold}}})
		default:
			return nil, false
		}
	}
	return rows, true
}

func printFlow(b brokerAPI, p map[string]any) []byte {
	switch sv(p, "op") {
	case "print":
		term, ok := terminalOf(p)
		if !ok {
			return fail(declineInvalidReader)
		}
		rows, ok := cleanRows(p["rows"])
		if !ok {
			return fail("invalid_receipt")
		}
		// No Idempotency-Key exists on this endpoint: a lost reply is
		// "offline" and is NOT repeated here (a repeat could print twice).
		m, code := run(b, opReceiptPrint, relayEnv{Body: map[string]any{
			"terminal_id": term, "print_model": map[string]any{"rows": rows}}})
		if code != "" {
			return fail(code)
		}
		return okAnswer(m)
	case "status":
		id := sv(p, "receipt_id")
		if !wordRe.MatchString(id) {
			return fail("invalid_receipt")
		}
		m, code := run(b, opReceiptStatus, relayEnv{Params: map[string]string{"id": id}})
		if code != "" {
			return fail(code)
		}
		return okAnswer(m)
	}
	return fail("unsupported_op")
}

// ---- store config: the Pay at Table switch only ----

func configFlow(b brokerAPI, p map[string]any) []byte {
	if sv(p, "key") != patKey {
		return fail("unsupported_op")
	}
	var val string
	switch v := p["value"].(type) {
	case bool:
		val = strconv.FormatBool(v)
	case string:
		val = v
	}
	if val != "true" && val != "false" {
		return fail("invalid_value")
	}
	m, code := run(b, opConfigSet, relayEnv{Params: map[string]string{"key": patKey}, Body: map[string]any{"value": val}})
	if code != "" {
		return fail(code)
	}
	return okAnswer(m)
}

// storeName is the shop's own name for the store, nothing else of the answer
// (no address, no company id). A list with several stores gives no name: the
// plugin cannot know which one is this till's.
func storeName(m map[string]any) string {
	if list, ok := m["stores"].([]any); ok {
		if len(list) != 1 {
			return ""
		}
		one, _ := list[0].(map[string]any)
		return cut(sv(one, "name"), 80)
	}
	return cut(sv(m, "name"), 80)
}

// ---- Pay at Table tabs ----

var tabErrorCodes = map[string]bool{"TABLE_NOT_FOUND": true, "BILL_ALREADY_SETTLED": true, "EPOS_ERROR": true, "REQUEST_REJECTED": true}

func tabOut(m map[string]any) map[string]any {
	out := map[string]any{"tab_id": truncate(str(m, "tab_id"), 64), "name": cut(str(m, "tab_name"), 100),
		"reference": cut(str(m, "merchant_reference"), 100), "status": truncate(str(m, "status"), 16),
		"paid": num(m, "total_paid"), "remaining": num(m, "remaining")}
	if ta, ok := m["total_amount"].(map[string]any); ok {
		out["total"], out["currency"] = num(ta, "amount"), truncate(str(ta, "currency"), 3)
	}
	return out
}

func cleanItems(v any) ([]any, bool) {
	list, _ := v.([]any)
	if len(list) > maxTabItems {
		return nil, false
	}
	out := []any{}
	for _, it := range list {
		m, _ := it.(map[string]any)
		name := cut(strings.TrimSpace(sv(m, "name")), 100)
		q, qok := money(m, "quantity", true)
		a, aok := money(m, "amount", true)
		if m == nil || name == "" || !qok || !aok || q < 1 || q > 999 || a < 1 {
			return nil, false
		}
		out = append(out, map[string]any{"name": name, "quantity": q, "amount": a})
	}
	return out, true
}

func tabAmount(p map[string]any) (map[string]any, bool) {
	cur, cok := currency(p)
	t, tok := money(p, "total", true)
	if !cok || !tok {
		return nil, false
	}
	return map[string]any{"amount": t, "currency": cur}, true
}

func tabFlow(b brokerAPI, p map[string]any) []byte {
	op := sv(p, "op")
	id := sv(p, "tab_id")
	needID := func() bool { return idRe.MatchString(id) }
	var rop string
	env := relayEnv{}
	switch op {
	case "create":
		ref, name := cut(strings.TrimSpace(sv(p, "reference")), 100), cut(strings.TrimSpace(sv(p, "name")), 100)
		cur, cok := currency(p)
		if ref == "" || name == "" || !cok {
			return fail("invalid_tab")
		}
		rop = opTabCreate
		env.Body = map[string]any{"tab_name": name, "merchant_reference": ref, "currency_code": cur, "epos_instance_id": eposInstanceID}
		env.IdempotencyKey = idemKey("tab", ref, name, cur) // one tab per sale reference
	case "list":
		rop = opTabList
		env.Query = map[string]string{}
		if s := sv(p, "status"); s != "" {
			if !wordRe.MatchString(s) {
				return fail("invalid_tab")
			}
			env.Query["status"] = s
		}
		if s := sv(p, "reference"); s != "" {
			if !wordRe.MatchString(s) {
				return fail("invalid_tab")
			}
			env.Query["merchant_reference"] = s
		}
		for _, k := range []string{"after", "before"} {
			if s := sv(p, k); s != "" {
				if !cursorRe.MatchString(s) {
					return fail("invalid_tab")
				}
				env.Query[k] = s
			}
		}
		if l, has := p["limit"]; has {
			f, ok := l.(float64)
			if !ok || f < 1 || f > 300 {
				return fail("invalid_tab")
			}
			env.Query["limit"] = strconv.Itoa(int(f))
		}
	case "get", "close":
		if !needID() {
			return fail("invalid_tab")
		}
		rop = map[string]string{"get": opTabGet, "close": opTabClose}[op]
		env.Params = map[string]string{"id": id}
	case "update":
		amt, ok := tabAmount(p)
		items, iok := cleanItems(p["items"])
		if !needID() || !ok || !iok {
			return fail("invalid_tab")
		}
		rop = opTabUpdate
		env.Params = map[string]string{"id": id}
		env.Body = map[string]any{"total_amount": amt, "tab_item_data": items}
		if n := cut(strings.TrimSpace(sv(p, "name")), 100); n != "" {
			env.Body["tab_name"] = n
		}
	case "bill":
		term, tok := terminalOf(p)
		amt, ok := tabAmount(p)
		if !needID() || !tok || !ok {
			return fail("invalid_tab")
		}
		body := map[string]any{"terminal_id": term, "total_amount": amt}
		if _, has := p["rows"]; has {
			rows, rok := cleanRows(p["rows"])
			if !rok {
				return fail("invalid_receipt")
			}
			body["print_model"] = map[string]any{"rows": rows}
		}
		if _, has := p["items"]; has {
			items, iok := cleanItems(p["items"])
			if !iok {
				return fail("invalid_tab")
			}
			body["tab_item_data"] = items
		}
		rop = opTabBill // no Idempotency-Key exists: never repeated here
		env.Params = map[string]string{"id": id}
		env.Body = body
	case "error":
		term, tok := terminalOf(p)
		code, msg := sv(p, "code"), cut(sv(p, "message"), 200)
		if !needID() || !tok || !tabErrorCodes[code] || strings.TrimSpace(msg) == "" {
			return fail("invalid_tab")
		}
		rop = opTabError
		env.Params = map[string]string{"id": id}
		env.Body = map[string]any{"terminal_id": term, "error_code": code, "message": msg}
	default:
		return fail("unsupported_op")
	}
	m, code := run(b, rop, env)
	if code != "" {
		if code == "conflict" && rop == opTabClose {
			code = "tab_state" // a PAYING or already CLOSED tab cannot be closed
		}
		return fail(code)
	}
	return okAnswer(m)
}
