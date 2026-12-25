package main

// Pairing card for slot payments.providers (Settings > Payments > Card
// readers). ADR-0261 s2 with the generic provider framework (owner rule
// 2026-12-16: no provider code in core, one protocol): the plugin answers
// ui.view.ask / ui.action.ask with a view document and talks to the cloud only
// through the host function payment_connect("teya", op, json). It replaces the
// old payment.teya.pairing hook (removed in 0.3.0).
//
// Contract with core: temp/core-provider-slot-build-1215.md. Pairing maps to
// the generic ops the contract defines:
//
//	start      (approve:manager)  {}                  -> {flow_id, user_code, expires_at|expires_in}   ASSUMED answer
//	status                        {flow_id}           -> {state, terminal_id|account_suffix, ...}      ASSUMED extras
//	cancel                        {flow_id}           -> {}
//	disconnect (approve:manager)  {has_own_key:false} -> {credential_source}
//
// There is no `confirm`: the code is typed on the shop's own card machine, so
// there is no login-CSRF step (design-provider-connection-framework s3,
// flow (b)). `user_code` and `expires_in` are Teya's DOCUMENTED field names
// (POSLink CreateEposPairingResponse, docs.teya.com/apis/poslink/openapi.yaml
// and /poslink/authenticate.md, saved 2026-12-25 as
// records/teya/poslink-openapi-2026-12-25.yaml and auth-2026-12-25.md):
// `expires_in` is "Seconds left to redeem the code, counted from when the
// response is sent. 0 when the code has already expired.", example 300 (the
// docs give 300 only as the example, not as a fixed life). Older copies of
// the docs named `expires_at` (ISO 8601), still read as a fallback. That the
// engine forwards them as-is, the extra
// `terminal_id` on status and the state words are ASSUMED until the cloud's
// pairing_code engine exists (it answers 501 not_supported today).
//
// The code is shown only while the pairing is open (never after expires_at),
// kept only in plugin storage for the redraw, and never logged. Only a
// whitelist of fields is read from an answer: a credential from a leaking
// engine is dropped. Teya store credentials never reach the till (custody
// relay: the cloud seals them).

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

const (
	pairView     = "com.universaltill.payment-teya.setup" // the entry's view: <plugin-id>.setup
	pairProvider = "teya"
	pairStateKey = "pair_flow" // ONE bounded storage key (host cap 1,024 keys, no delete)

	pairTTL        = 10 * time.Minute // ADR-0261 s2; the default when the answer has none
	pairMaxTTL     = time.Hour
	noticeTTLs     = int64(60)
	maxMinutesKey  = 15
	pairRefreshS   = 3
	offlineRefresh = 10
	pairedRefresh  = 30
)

var userCodeRe = regexp.MustCompile(`^[0-9]{6}$`)

// noticeCodes: each has payment_teya.pairing.notice.<code>.
var noticeCodes = []string{"expired", "failed", "role", "limit", "offline", "not_enrolled",
	"not_approved", "disconnect_failed", "not_supported", "not_configured"}

// pairHost is the plugin's route to core: payment_connect.
type pairHost interface {
	// connect is payment_connect(provider, op, json). A negative rc is a host
	// code (-2 refused, -3 internal, -4 bad args).
	connect(provider, op string, req []byte) ([]byte, int32)
}

// connectHost is kept as the name the tests and main.go use for the seam.
type connectHost = pairHost

type pairCtx struct {
	host connectHost
	kv   kvStore
	now  func() time.Time
	// inSlot: this ask draws the card in core's slot, not the plugin's own page.
	inSlot bool
}

type uiEvent struct {
	Type     string
	View     string
	Action   string
	Approved bool // core's manager-PIN approval rode on this action
	// InSlot: core asks for the card on Settings > Payments > Card readers
	// (it adds params.slot); false on the plugin's own page (the menu tile).
	InSlot bool
}

func parseUIEvent(raw []byte) uiEvent {
	var e struct {
		Type    string `json:"type"`
		Payload struct {
			View   string `json:"view"`
			Action string `json:"action"`
			Params struct {
				Slot string `json:"slot"`
			} `json:"params"`
			Approved *struct {
				By string `json:"by"`
			} `json:"approved"`
		} `json:"payload"`
	}
	_ = json.Unmarshal(raw, &e)
	return uiEvent{Type: e.Type, View: e.Payload.View, Action: e.Payload.Action,
		Approved: e.Payload.Approved != nil && e.Payload.Approved.By != "", InSlot: e.Payload.Params.Slot != ""}
}

// pairState is the one stored record: flow id, the code while it is valid
// (needed to redraw it), the masked terminal, a message. No credential.
type pairState struct {
	FlowID    string `json:"flow_id,omitempty"`
	Code      string `json:"code,omitempty"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Suffix    string `json:"suffix,omitempty"` // masked terminal, "…1234"
	Notice    string `json:"notice,omitempty"`
	NoticeAt  int64  `json:"notice_at,omitempty"`
}

func (c *pairCtx) load() pairState {
	var s pairState
	_ = json.Unmarshal([]byte(c.kv.get(pairStateKey)), &s)
	return s
}

func (c *pairCtx) save(s pairState) {
	b, _ := json.Marshal(s)
	if err := c.kv.put(pairStateKey, b); err != nil {
		logf("pairing: could not keep the state: %v", err)
	}
}

// pairAnswer is the whitelist of what an op answer may carry into the view.
type pairAnswer struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
	FlowID           string `json:"flow_id"`
	UserCode         string `json:"user_code"`
	ExpiresAt        string `json:"expires_at"`
	ExpiresIn        int64  `json:"expires_in"`
	State            string `json:"state"`
	TerminalID       string `json:"terminal_id"`    // ASSUMED extra of status
	AccountSuffix    string `json:"account_suffix"` // already masked by the engine
	CredentialSource string `json:"credential_source"`
	Health           struct {
		Failure string `json:"failure"`
	} `json:"health"`
}

// call runs one op. code is "" on success, "refused" for a host refusal,
// "host_error" for any other host code, else the error code of the answer.
func (c *pairCtx) call(op string, req map[string]any) (a pairAnswer, code string) {
	body, _ := json.Marshal(req)
	out, rc := c.host.connect(pairProvider, op, body)
	switch {
	case rc == -2:
		return a, "refused"
	case rc < 0:
		return a, "host_error" // transient for an open pairing; noticeFor maps it to "failed"
	}
	if json.Unmarshal(out, &a) != nil {
		return pairAnswer{}, "host_error"
	}
	return a, a.Error.Code
}

// noticeFor maps a cloud/broker failure code to a notice code.
func noticeFor(code string) string {
	switch code {
	case "refused", "device_role_forbidden", "device_role_unrecorded", "device_role_unconfirmed", "http_403":
		return "role"
	case "http_429", "rate_limited":
		return "limit"
	case "offline", "provider_unavailable":
		return "offline"
	case "not_enrolled":
		return "not_enrolled"
	case "not_supported", "http_501":
		return "not_supported"
	case "not_configured":
		return "not_configured"
	case "http_404", "http_410":
		return "expired"
	}
	if strings.HasPrefix(code, "http_5") {
		return "offline" // the cloud is in trouble: same advice as unreachable
	}
	return "failed"
}

// maskTerminal shows only the tail of a terminal id: "…LWR4".
func maskTerminal(id string) string {
	r := []rune(strings.TrimSpace(id))
	n := 4
	if len(r) < 8 {
		n = 2
	}
	if len(r) == 0 || len(r) < n {
		return ""
	}
	return "…" + string(r[len(r)-n:])
}

func (a pairAnswer) suffix() string {
	if a.TerminalID != "" {
		return maskTerminal(a.TerminalID)
	}
	if s := []rune(strings.TrimSpace(a.AccountSuffix)); len(s) > 0 {
		if len(s) > 8 {
			s = s[len(s)-8:]
		}
		return "…" + string(s)
	}
	return ""
}

// ---- document building ----

type component = map[string]any

func tKey(k string) map[string]string { return map[string]string{"key": "payment_teya.pairing." + k} }
func tLit(s string) map[string]string { return map[string]string{"literal": s} }

func btn(action, label, style string) component {
	return component{"type": "button", "action": action, "label": tKey(label), "style": style}
}

func withApproval(b component, summary string, ctx ...string) component {
	b["approve"] = "manager"
	b["approve_summary"] = tKey(summary)
	if len(ctx) > 0 {
		var l []map[string]string
		for _, s := range ctx {
			l = append(l, tLit(s))
		}
		b["approve_context"] = l
	}
	return b
}

func tiles(label, value string) component {
	return component{"type": "stat_tiles", "tiles": []map[string]any{{"label": tKey(label), "value": value}}}
}

// docJSON encodes {"document": {...}}; no components = an empty list, which
// hides the card. No title: core draws the entry label as the card heading.
func docJSON(comps []component, refresh int) []byte {
	if comps == nil {
		comps = []component{}
	}
	d := map[string]any{"version": 1, "components": comps}
	if refresh > 0 && len(comps) > 0 {
		d["refresh"] = map[string]int{"every_s": refresh}
	}
	b, _ := json.Marshal(map[string]any{"document": d})
	return b
}

func (c *pairCtx) noticeComp(st pairState) []component {
	if st.Notice == "" || c.now().Unix()-st.NoticeAt > noticeTTLs {
		return nil
	}
	return []component{{"type": "notice", "level": "error", "text": tKey("notice." + st.Notice)}}
}

func (c *pairCtx) freshNotice(st pairState) string {
	if len(c.noticeComp(st)) == 0 {
		return ""
	}
	return st.Notice
}

// ---- answering ----

func (c *pairCtx) answer(ev uiEvent) []byte {
	if ev.View != pairView {
		return docJSON(nil, 0)
	}
	c.inSlot = ev.InSlot
	st := c.load()
	if ev.Type == "ui.action.ask" {
		st = c.action(st, ev)
	}
	if st.FlowID != "" {
		return c.renderFlow(st)
	}
	return c.renderIdle(st)
}

func (c *pairCtx) say(s *pairState, code string) { s.Notice, s.NoticeAt = code, c.now().Unix() }

// action performs one button and returns the state to draw.
func (c *pairCtx) action(st pairState, ev uiEvent) pairState {
	switch ev.Action {
	case "start", "disconnect":
		if !ev.Approved {
			c.say(&st, "not_approved")
			c.save(st)
			return st
		}
	case "cancel":
	default:
		c.say(&st, "failed")
		c.save(st)
		return st
	}
	switch ev.Action {
	case "start":
		if st.FlowID != "" {
			return st // a second tap: keep the open pairing, never start another
		}
		st = pairState{Suffix: st.Suffix}
		st = c.start(st)
	case "cancel":
		if st.FlowID != "" {
			if _, code := c.call("cancel", map[string]any{"flow_id": st.FlowID}); code != "" {
				logf("pairing: cancel in the cloud failed: %s", noticeFor(code))
			}
		}
		st = pairState{Suffix: st.Suffix}
	case "disconnect":
		if _, code := c.call("disconnect", map[string]any{"has_own_key": false}); code != "" {
			n := noticeFor(code)
			if n == "failed" || n == "expired" {
				n = "disconnect_failed"
			}
			logf("pairing: unpair failed: %s", n)
			c.say(&st, n)
			break
		}
		st = pairState{}
	}
	c.save(st)
	return st
}

// start asks for a pairing and keeps only a valid answer.
func (c *pairCtx) start(st pairState) pairState {
	a, code := c.call("start", map[string]any{})
	if code != "" {
		c.say(&st, noticeFor(code))
		return st
	}
	if a.FlowID == "" || len(a.FlowID) > 128 || strings.ContainsAny(a.FlowID, " \t\r\n") || !userCodeRe.MatchString(a.UserCode) {
		logf("pairing: refused an unusable start answer")
		if a.FlowID != "" && len(a.FlowID) <= 128 {
			c.call("cancel", map[string]any{"flow_id": a.FlowID}) // a pairing may exist at Teya: end ours
		}
		c.say(&st, "failed")
		return st
	}
	now := c.now()
	ttl := pairTTL
	// expires_in is relative, so a skewed till clock cannot distort it (L5).
	if a.ExpiresIn > 0 {
		ttl = time.Duration(a.ExpiresIn) * time.Second
	} else if t, err := time.Parse(time.RFC3339, a.ExpiresAt); err == nil {
		ttl = t.Sub(now)
	}
	if ttl <= 0 || ttl > pairMaxTTL {
		ttl = pairTTL
	}
	logf("pairing: started") // fixed text: no part of the id or code is logged
	return pairState{FlowID: a.FlowID, Code: a.UserCode, ExpiresAt: now.Add(ttl).Unix(), Suffix: st.Suffix}
}

// ---- idle: not paired / paired / lost / error ----

func (c *pairCtx) renderIdle(st pairState) []byte {
	a, code := c.call("status", map[string]any{})
	if code == "refused" {
		// The till has not allowed this plugin to connect (net:payment_broker
		// is granted by a manager; core asks this view only on a till that may
		// hold the connection). On Card readers core draws its own "Allow" card
		// above, so nothing here; on the plugin's own page never an empty page.
		if c.inSlot {
			return docJSON(nil, 0)
		}
		return docJSON([]component{{"type": "notice", "level": "warn", "text": tKey("not_allowed")}}, 0)
	}
	notice := c.noticeComp(st)
	if code == codeSlow {
		// The look did not finish in time: nothing is wrong yet. Say so, look again.
		return docJSON([]component{{"type": "notice", "level": "info", "text": tKey("checking")}}, offlineRefresh)
	}
	if code != "" {
		if len(notice) == 0 {
			notice = []component{{"type": "notice", "level": "error", "text": tKey("notice." + noticeFor(code))}}
		}
		return docJSON(notice, offlineRefresh) // could not look: say so, retry
	}
	if a.CredentialSource == "app" {
		return c.pairedDoc(notice, st, a)
	}
	if st.Suffix != "" { // not paired any more: drop the stale mask
		st.Suffix = ""
		c.save(st)
	}
	comps := []component{{"type": "text", "text": tKey("not_paired")}} // the status line comes first (L1)
	comps = append(comps, notice...)
	comps = append(comps,
		component{"type": "text", "text": tKey("intro")},
		withApproval(btn("start", "start", "primary"), "approve_start"))
	return docJSON(comps, 0)
}

func (c *pairCtx) pairedDoc(notice []component, st pairState, a pairAnswer) []byte {
	suffix := a.suffix()
	if suffix == "" {
		suffix = st.Suffix
	}
	lost := a.Health.Failure == "refused" // the cloud no longer accepts this pairing
	line := "paired"
	if lost {
		line = "lost"
	}
	comps := []component{{"type": "text", "text": tKey(line)}} // the status line, then any notice (L1)
	comps = append(comps, notice...)
	if suffix != "" {
		comps = append(comps, tiles("terminal", suffix))
	}
	if lost {
		comps = append(comps, withApproval(btn("start", "pair_again", "secondary"), "approve_start"))
	}
	var ctx []string
	if suffix != "" {
		ctx = []string{suffix}
	}
	comps = append(comps,
		withApproval(btn("disconnect", "unpair", "danger"), "approve_unpair", ctx...),
		component{"type": "text", "text": tKey("unpair_help")})
	return docJSON(comps, pairedRefresh)
}

// ---- an open pairing ----

func (c *pairCtx) endFlow(st pairState, notice string, cancelInCloud bool) pairState {
	if cancelInCloud {
		if _, code := c.call("cancel", map[string]any{"flow_id": st.FlowID}); code != "" {
			logf("pairing: cancel in the cloud failed: %s", noticeFor(code))
		}
	}
	n := pairState{Suffix: st.Suffix}
	if notice != "" {
		c.say(&n, notice)
	}
	c.save(n)
	return n
}

func (c *pairCtx) renderFlow(st pairState) []byte {
	now := c.now().Unix()
	a, code := c.call("status", map[string]any{"flow_id": st.FlowID})
	if code != "" {
		n := noticeFor(code)
		if n == "role" {
			return c.renderIdle(c.endFlow(st, "role", false))
		}
		if n == "expired" { // the cloud no longer knows the flow
			return c.renderIdle(c.endFlow(st, "expired", false))
		}
		switch code { // definite answers: the pairing cannot go on, say why (L2)
		case "not_configured", "not_supported", "bad_request", "failed":
			return c.renderIdle(c.endFlow(st, n, false))
		}
		if now >= st.ExpiresAt {
			return c.renderIdle(c.endFlow(st, "expired", true))
		}
		if code == codeSlow {
			return c.flowDoc(st, flowWaiting) // the cloud is slow: keep the code, say waiting
		}
		return c.flowDoc(st, flowOffline) // offline: keep the code, keep polling
	}
	switch a.State {
	case "connected":
		// The code was redeemed (the clock never wins over this).
		n := pairState{Suffix: a.suffix()}
		c.save(n)
		logf("pairing: completed")
		return c.renderIdle(n)
	case "expired", "cancelled":
		return c.renderIdle(c.endFlow(st, "expired", false))
	case "waiting", "exchanging", "pending_confirm":
		if now >= st.ExpiresAt {
			return c.renderIdle(c.endFlow(st, "expired", true))
		}
		return c.flowDoc(st, flowOK)
	}
	return c.renderIdle(c.endFlow(st, "failed", false)) // failed, not_connected, mode_mismatch, none, unknown
}

func minutesKey(remaining int64) string {
	if remaining < 60 {
		return "less_than_a_minute"
	}
	n := (remaining + 59) / 60
	if n > maxMinutesKey {
		n = maxMinutesKey
	}
	return "minutes_left_" + itoa(n)
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// codeSlow is core's answer when the status look did not finish inside the
// screen's own deadline (payment_connect answers {"error":{"code":"timeout"}}
// before it): not a failure, the next look may well succeed.
const codeSlow = "timeout"

const (
	flowOK      = iota
	flowOffline // the till cannot reach the cloud
	flowWaiting // the look was slow
)

func (c *pairCtx) flowDoc(st pairState, how int) []byte {
	comps := []component{{"type": "text", "text": tKey("pairing")}} // the status line first (L1)
	comps = append(comps, c.noticeComp(st)...)
	comps = append(comps,
		tiles("code", st.Code),
		component{"type": "text", "text": tKey(minutesKey(st.ExpiresAt - c.now().Unix()))},
		component{"type": "text", "text": tKey("instructions")})
	switch how {
	case flowOffline:
		comps = append(comps, component{"type": "text", "text": tKey("offline_retry")})
	case flowWaiting:
		comps = append(comps, component{"type": "text", "text": tKey("waiting")})
	}
	comps = append(comps, btn("cancel", "cancel", "secondary"))
	return docJSON(comps, pairRefreshS)
}
