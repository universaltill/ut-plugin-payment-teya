package main

// The plugin's only route to Teya: core's payment_provider_call through the
// Universal Till cloud relay (ADR-0261, ADR-0265 s1, card 8548). The plugin
// holds no Teya credential and builds no Teya URL: it sends POSLink's own
// request bodies as relay ops the manifest's connect.relay block lists, and
// the cloud adds the store's credential and the store id. Core adds the
// payment binding (the amount it is charging, the most a tender can refund);
// the plugin never does.
//
// This file is the translation layer: the payment flow (authorize.go,
// refund.go, readers.go) speaks small semantic ops; call() turns each one into
// a relay request {params, query, body, idempotency_key} and maps POSLink's
// answer {status, body} back. Untagged so `go test` covers it; main.go
// (wasip1) wires the host.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// brokerAPI is the host function: rc < 0 is a host code (-2 not permitted,
// -3 internal/oversize, -4 bad args); otherwise the body is core's answer,
// the cloud relay's {status, body} or {"error":{"code":"..."}}.
type brokerAPI interface {
	providerCall(provider, op string, body []byte) ([]byte, int32)
}

type clock interface {
	now() time.Time
	sleep(time.Duration)
}

// Semantic ops, each the name of a relay op in manifest.json connect.relay.
// Pairing is NOT a payment op: it goes through payment_connect (pairview.go).
const (
	opTerminalsList = "terminals_list"
	opPaymentStart  = "payment_start"
	opPaymentStatus = "payment_status"
	opPaymentCancel = "payment_cancel"
	opPaymentList   = "payment_list"
	opRefund        = "refund"

	// Beyond the sale (matrix card #8547). Each is a relay op in manifest.json
	// connect.relay; extras.go builds their requests.
	opRefundCard    = "refund_card" // an unreferenced refund: the card is tapped on the machine
	opReceiptText   = "receipt_text"
	opDisplayStart  = "display_start"
	opDisplayUpdate = "display_update"
	opDisplayGet    = "display_get"
	opDisplayClear  = "display_clear"
	opReceiptPrint  = "receipt_print"
	opReceiptStatus = "receipt_status"
	opConfigSet     = "config_set"
	opStoreGet      = "store_get"
	opTabCreate     = "tab_create"
	opTabList       = "tab_list"
	opTabGet        = "tab_get"
	opTabUpdate     = "tab_update"
	opTabClose      = "tab_close"
	opTabBill       = "tab_bill"
	opTabError      = "tab_error"
)

// eposInstanceID names this till software to Teya (documented field, max 100).
const eposInstanceID = "universal-till"

type brokerError struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

// errCode is the code of a failure answer, "" for none.
func errCode(raw []byte) string {
	var e brokerError
	if json.Unmarshal(raw, &e) != nil {
		return ""
	}
	return e.Error.Code
}

// errKeyReused: Teya already holds a request under our Idempotency-Key with
// another body (or for another payment). A request of this sale exists.
const errKeyReused = "key_reused"

func errBody(code string) []byte { return []byte(`{"error":{"code":"` + code + `"}}`) }

// call runs one semantic op through the relay. ok=false: no answer at all (a
// host code or an empty or unreadable reply), so the outcome is unknown. An
// answer that proves a refusal is ok=true with the code in errCode(raw).
func call(b brokerAPI, op string, in any) (raw []byte, ok bool) {
	j, err := json.Marshal(in)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	_ = json.Unmarshal(j, &m)
	env, bad := toRelay(op, m)
	if bad != "" {
		return errBody(bad), true // refused here: nothing was sent
	}
	req, err := json.Marshal(env)
	if err != nil {
		return nil, false
	}
	out, rc := b.providerCall("teya", op, req)
	if rc == -2 || rc == -4 {
		// Core refused before it sent anything (not permitted, or unreadable
		// arguments): a clean refusal, never a lost reply (review P2).
		return errBody("not_configured"), true
	}
	if rc < 0 || len(out) == 0 {
		return nil, false
	}
	if code := errCode(out); code != "" {
		return errBody(relayCode(code)), true
	}
	var a struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	if json.Unmarshal(out, &a) != nil || a.Status == 0 {
		return nil, false
	}
	return fromRelay(op, a.Status, a.Body), true
}

// relayCode maps a refusal by core or the cloud relay (never Teya's) to the
// semantic code the flow reads. Only a code that proves nothing was sent may
// become a decline; the rest is "offline" (a lost reply: outcome unknown).
func relayCode(code string) string {
	switch code {
	case "provider_unavailable", "internal_error":
		return "offline" // the request may have reached Teya
	case "token_unavailable", "rate_limited", "invalid_request":
		return "provider_unavailable" // refused before anything was sent
	case "binding_mismatch":
		return "invalid_amount"
	case "not_connected", "needs_reconnect", "not_supported", "op_not_allowed", "mode_unknown", "not_enrolled":
		return "not_configured"
	}
	return code // core's own (offline, foreign_payment, ...) and the role refusals
}

// relayEnv is the request core forwards to the cloud relay.
type relayEnv struct {
	Params         map[string]string `json:"params,omitempty"`
	Query          map[string]string `json:"query,omitempty"`
	Body           map[string]any    `json:"body,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }
func num(m map[string]any, k string) int64  { f, _ := m[k].(float64); return int64(f) }

// toRelay builds the POSLink request of a semantic op. bad != "" refuses it
// before any call.
func toRelay(op string, m map[string]any) (relayEnv, string) {
	switch op {
	case opPaymentStart, opRefundCard:
		term, ok := teyaTerminal(str(m, "terminal_id"))
		if !ok {
			return relayEnv{}, "invalid_reader"
		}
		tip, kind := num(m, "tip_minor"), "SALE"
		if op == opRefundCard {
			tip, kind = 0, "REFUND" // an unreferenced refund has no tip
		}
		if tip < 0 {
			return relayEnv{}, "invalid_amount"
		}
		if unsupportedCurrency(str(m, "currency")) {
			return relayEnv{}, "currency_unsupported" // never sent (host.go teyaCurrencies)
		}
		return relayEnv{IdempotencyKey: str(m, "idempotency_key"), Body: map[string]any{
			"terminal_id": term,
			"requested_amount": map[string]any{
				"amount": num(m, "amount_minor"), "currency": upperCode(str(m, "currency")), "tip": tip,
			},
			"transaction_type":   kind,
			"merchant_reference": str(m, "merchant_reference"),
			"epos_instance_id":   eposInstanceID,
		}}, ""
	case opPaymentStatus:
		return relayEnv{Params: map[string]string{"id": str(m, "id")}}, ""
	case opPaymentCancel:
		return relayEnv{Params: map[string]string{"id": str(m, "id")}, Body: map[string]any{"status": "CANCELLING"}}, ""
	case opPaymentList:
		q := map[string]string{}
		for _, k := range []string{"status", "transaction_type", "merchant_reference", "limit"} {
			if v := str(m, k); v != "" {
				q[k] = v
			}
		}
		if ref := str(m, "terminal_id"); ref != "" {
			term, ok := teyaTerminal(ref)
			if !ok {
				return relayEnv{}, "invalid_reader"
			}
			q["terminal_id"] = term
		}
		return relayEnv{Query: q}, ""
	case opTerminalsList:
		return relayEnv{}, ""
	case opRefund:
		body := map[string]any{
			"transaction_id":     str(m, "transaction_ref"), // the payment's gateway_payment_id
			"amount":             num(m, "amount_minor"),
			"merchant_reference": str(m, "merchant_reference"),
		}
		if c := upperCode(str(m, "currency")); c != "" {
			if unsupportedCurrency(c) {
				return relayEnv{}, "currency_unsupported" // never sent (host.go teyaCurrencies)
			}
			body["currency"] = c
		}
		return relayEnv{IdempotencyKey: str(m, "idempotency_key"), Body: body}, ""
	case opReceiptText, opDisplayStart, opDisplayUpdate, opDisplayGet, opDisplayClear, opReceiptPrint, opReceiptStatus,
		opConfigSet, opStoreGet, opTabCreate, opTabList, opTabGet, opTabUpdate, opTabClose, opTabBill, opTabError:
		return passthrough(m), "" // extras.go validated and built the request
	}
	return relayEnv{}, "op_not_allowed"
}

// passthrough reads the relay envelope extras.go built.
func passthrough(m map[string]any) relayEnv {
	env := relayEnv{IdempotencyKey: str(m, "idempotency_key")}
	if p, ok := m["params"].(map[string]any); ok {
		env.Params = map[string]string{}
		for k, v := range p {
			env.Params[k], _ = v.(string)
		}
	}
	if q, ok := m["query"].(map[string]any); ok {
		env.Query = map[string]string{}
		for k, v := range q {
			env.Query[k], _ = v.(string)
		}
	}
	env.Body, _ = m["body"].(map[string]any)
	return env
}

// teyaFail maps a non-2xx POSLink answer: refused (nothing done) or lost.
func teyaFail(op string, status int, body json.RawMessage) []byte {
	var e struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &e)
	if op == opRefund {
		return refundFail(status, e.Code)
	}
	switch {
	case op == opPaymentCancel && cannotCancel(body):
		return errBody("already_final")
	case status == 401 || status == 403:
		return errBody("unauthorized")
	case status == 409 && (op == opPaymentStart || op == opRefundCard) && keyReused(e.Code):
		return errBody(errKeyReused) // never "busy": the request may be paid
	case status == 409 && (op == opPaymentStart || op == opRefundCard):
		return errBody("terminal_busy")
	case status == 409 && e.Code == "REQUEST_IN_PROGRESS":
		return errBody("in_progress") // the same key is still being processed: repeat it
	case status == 409 && e.Code == "BASKET_REFERENCE_MISMATCH":
		return errBody("basket_replaced") // another sale's basket is held: do not post this one again
	case status == 409:
		return errBody("conflict")
	case status == 404 && e.Code == "DISPLAY_NOT_FOUND":
		return errBody("basket_not_found")
	case status == 404 && (op == opPaymentStart || op == opRefundCard):
		return errBody("terminal_offline") // no such machine: nothing created
	case status == 404:
		return errBody("not_found")
	case status == 400 && strings.Contains(e.Code, "CURRENCY"):
		return errBody("currency_unsupported")
	case status == 400 || status == 422 || status == 429:
		return errBody("provider_unavailable") // refused: nothing created
	}
	return errBody("offline") // 5xx, 408, anything else: the outcome is unknown
}

// refundFail maps Teya's non-2xx answer to a referenced refund (createRefundV2).
// "refund_denied" only for a definite refusal: this call moved no money. Any
// doubt is "offline" (outcome unknown).
func refundFail(status int, code string) []byte {
	switch {
	case status == 400 && code == "UNKNOWN":
		// Teya: a refund with the same key may still be processing. Repeat it.
		return []byte(`{"status":"PENDING"}`)
	case status == 400 && (code == "BAD_REQUEST" || code == "TRANSACTION_NOT_ALLOWED"),
		status == 401, status == 403, status == 404, status == 422, status == 429:
		return errBody("refund_denied")
	}
	// 5xx, 408, a 400 whose code is missing or not in Teya's list, and every 409:
	// CONFLICT can mean "already refunded", and that may have been us.
	return errBody("offline")
}

// fromRelay maps POSLink's answer to the semantic answer the flow reads.
func fromRelay(op string, status int, body json.RawMessage) []byte {
	if op == opPaymentCancel && cannotCancel(body) {
		// The spec lists CANNOT_CANCEL_* among the 200 examples; some answers
		// may come as 4xx. Either way the request already ended: read its status.
		return errBody("already_final")
	}
	if status < 200 || status > 299 {
		return teyaFail(op, status, body)
	}
	if op == opDisplayClear { // always 204, with or without a basket held
		return []byte(`{"cleared":true}`)
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil || m == nil {
		return []byte(`{}`) // no readable answer: the flow treats it as unknown
	}
	out := map[string]any{}
	switch op {
	case opReceiptText:
		out["text"] = cleanSlip(str(m, "receipt_text"))
	case opDisplayStart, opDisplayUpdate, opDisplayGet:
		out["basket_reference"], out["revision"] = truncate(str(m, "basket_reference"), 100), num(m, "revision")
	case opReceiptPrint, opReceiptStatus:
		out["receipt_id"], out["status"] = truncate(str(m, "receipt_id"), 64), truncate(str(m, "status"), 24)
		out["status_reason"] = truncate(str(m, "status_reason"), 24)
	case opConfigSet:
		out["key"], out["value"] = truncate(str(m, "key"), 32), truncate(str(m, "value"), 8)
	case opStoreGet:
		out["name"] = storeName(m)
	case opTabCreate, opTabGet, opTabUpdate:
		out = tabOut(m)
	case opTabList:
		tabs := []map[string]any{}
		list, _ := m["tabs"].([]any)
		for _, it := range list {
			if t, _ := it.(map[string]any); t != nil && len(tabs) < 300 {
				tabs = append(tabs, tabOut(t))
			}
		}
		out["tabs"], out["next"] = tabs, ""
		if pg, ok := m["paging"].(map[string]any); ok {
			if cu, ok := pg["cursors"].(map[string]any); ok {
				out["next"] = truncate(str(cu, "after"), 200)
			}
		}
	case opTabClose, opTabBill, opTabError:
		out["tab_id"], out["status"] = truncate(str(m, "tab_id"), 64), truncate(str(m, "status"), 16)
	case opPaymentStart, opRefundCard:
		out["id"], out["status"] = str(m, "payment_request_id"), str(m, "status")
	case opPaymentStatus:
		out["id"], out["status"] = str(m, "payment_request_id"), str(m, "status")
		out["status_reason"], out["progress_status"] = str(m, "status_reason"), str(m, "progress_status")
		out["transaction_ref"] = str(m, "gateway_payment_id") // the refund reference
		if ra, ok := m["requested_amount"].(map[string]any); ok {
			tip := num(ra, "tip")
			// Teya's amount is inclusive of the tip (poslink-openapi.yaml).
			out["amount_minor"], out["tip_minor"] = num(ra, "amount"), tip
		}
		if md, ok := m["metadata"].(map[string]any); ok {
			if pd, ok := md["payment_method_details"].(map[string]any); ok {
				out["auth_code"] = truncate(str(pd, "authorisation_code"), 16)
				if c, ok := pd["card"].(map[string]any); ok {
					out["card_brand"], out["last4"] = truncate(str(c, "brand"), 24), truncate(str(c, "last4"), 4)
				}
			}
		}
	case opPaymentCancel:
		out["status"] = str(m, "status")
	case opPaymentList:
		items := []map[string]any{}
		list, isList := m["payment_requests"].([]any)
		for _, it := range list {
			r, _ := it.(map[string]any)
			if r == nil || len(items) >= maxReaders*4 {
				continue
			}
			ref, ok := readerRef(str(r, "terminal_id"))
			if !ok {
				continue
			}
			items = append(items, map[string]any{"terminal_id": ref, "status": str(r, "status"),
				"id": str(r, "payment_request_id"), "merchant_reference": str(r, "merchant_reference")})
		}
		out["items"] = items
		out["empty"] = isList && len(list) == 0 // Teya listed nothing (not: nothing we could read)
	case opTerminalsList:
		rows := []map[string]any{}
		list, _ := m["terminals"].([]any)
		for _, it := range list {
			t, _ := it.(map[string]any)
			if t == nil {
				continue
			}
			// Only the id and the shop's own name for it: never the serial
			// number, the device model or anything else.
			ref, ok := readerRef(str(t, "terminal_id"))
			if !ok {
				continue
			}
			rows = append(rows, map[string]any{"id": ref, "label": truncate(str(t, "terminal_name"), 80)})
		}
		out["terminals"] = rows
	case opRefund:
		out["id"], out["status"] = str(m, "transaction_id"), str(m, "status")
		out["status_reason"], out["transaction_type"] = str(m, "status_reason"), str(m, "transaction_type")
	}
	j, _ := json.Marshal(out)
	return j
}

// ---- reader ids ----
//
// Core's card reader registry keeps a reader id of the shape
// <prefix>_<letters and digits> (cardreaders.IsReaderID). Teya's terminal ids
// are UUIDs (documented) and may be other short strings, so they are carried
// reversibly: a UUID as "tu_" + its 32 hex digits, a plain alphanumeric id as
// "tr_" + the id. Any other id cannot be carried and is not listed.

var (
	uuidRe  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	alnumRe = regexp.MustCompile(`^[A-Za-z0-9]{1,61}$`)
	hex32Re = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// readerRef is the registry id of a Teya terminal id.
func readerRef(terminalID string) (string, bool) {
	switch {
	case uuidRe.MatchString(terminalID):
		return "tu_" + strings.ToLower(strings.ReplaceAll(terminalID, "-", "")), true
	case alnumRe.MatchString(terminalID):
		return "tr_" + terminalID, true
	}
	return "", false
}

// teyaTerminal is the Teya terminal id of a registry id (readerRef reversed).
func teyaTerminal(ref string) (string, bool) {
	switch {
	case strings.HasPrefix(ref, "tu_") && hex32Re.MatchString(ref[3:]):
		h := ref[3:]
		return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], true
	case strings.HasPrefix(ref, "tr_") && alnumRe.MatchString(ref[3:]):
		return ref[3:], true
	}
	return "", false
}

// idemKey makes a Teya Idempotency-Key (max 64 chars) from any id: the event
// id is ~65 chars and contains ':' for a reversal, so it is hashed, never
// truncated (payment contract, reversal ids).
func idemKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return "ut-" + hex.EncodeToString(h.Sum(nil))[:40]
}

// shortRef is a refund's merchant_reference (Teya: at most 30 characters).
func shortRef(parts ...string) string {
	return "ur-" + idemKey(parts...)[3:27]
}

// cannotCancel: Teya's CANNOT_CANCEL_{SUCCESSFUL,FAILED,CANCELLED}_PAYMENT_REQUEST
// answer, the request had already ended.
func cannotCancel(body json.RawMessage) bool {
	var e struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(body, &e) == nil && strings.HasPrefix(e.Code, "CANNOT_CANCEL_")
}

// keyReused: the documented 409 codes of a start whose Idempotency-Key is taken
// (spec createPaymentV3; the guide "Use of Idempotency Key" names the longer one).
func keyReused(code string) bool {
	switch code {
	case "IDEMPOTENCY_KEY_REUSED", "DIFFERENT_REQUEST_BODY_FOR_THE_SAME_IDEMPOTENCY_KEY", "LOCAL_PAYMENT_REQUEST_MISMATCH":
		return true
	}
	return false
}
