package main

// The pairing card in slot payments.providers (ADR-0261 s2 with the generic
// provider framework, owner rule 2026-12-16). Pure logic against a fake
// payment_connect. Replaces the tests of the old payment.teya.pairing hook.

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

const testNow = int64(1_800_000_000)

var enLocale = func() map[string]string {
	b, err := os.ReadFile("../locales/en.json")
	if err != nil {
		panic(err)
	}
	m := map[string]string{}
	if json.Unmarshal(b, &m) != nil {
		panic("bad locales/en.json")
	}
	return m
}()

// ---- scripted host ----

type connCall struct{ provider, op, body string }

type scriptHost struct {
	calls   []connCall
	answers map[string][]string
	rc      map[string]int32
	n       map[string]int
}

func newScript() *scriptHost {
	return &scriptHost{answers: map[string][]string{}, rc: map[string]int32{}, n: map[string]int{}}
}

func (h *scriptHost) say(op string, a ...string) *scriptHost { h.answers[op] = a; return h }

func (h *scriptHost) connect(provider, op string, req []byte) ([]byte, int32) {
	h.calls = append(h.calls, connCall{provider, op, string(req)})
	if rc := h.rc[op]; rc < 0 {
		return nil, rc
	}
	l := h.answers[op]
	if len(l) == 0 {
		return []byte(`{}`), 2
	}
	i := h.n[op]
	h.n[op]++
	if i >= len(l) {
		i = len(l) - 1
	}
	return []byte(l[i]), int32(len(l[i]))
}

func (h *scriptHost) count(op string) int {
	n := 0
	for _, c := range h.calls {
		if c.op == op {
			n++
		}
	}
	return n
}

func errAns(code string) string { return `{"error":{"code":"` + code + `"}}` }

func startAns(code string, ttl time.Duration) string {
	return fmt.Sprintf(`{"flow_id":"flow_1","user_code":%q,"expires_at":%q}`, code,
		time.Unix(testNow, 0).Add(ttl).UTC().Format(time.RFC3339))
}

const (
	statusNone   = `{"state":"none","credential_source":"none","health":{"held":false}}`
	statusWait   = `{"state":"waiting","credential_source":"none"}`
	statusPaired = `{"state":"none","credential_source":"app","account_suffix":"LWR4","health":{"held":false}}`
	statusLost   = `{"state":"none","credential_source":"app","health":{"held":false,"failure":"refused"}}`
	statusDone   = `{"state":"connected","credential_source":"app","terminal_id":"eEGSLWR4"}`
)

type pairRig struct {
	t   *testing.T
	h   connectHost
	s   *scriptHost
	kv  *memKV
	now int64
}

func newPairRig(t *testing.T) *pairRig {
	s := newScript()
	return &pairRig{t: t, h: s, s: s, kv: newKV(), now: testNow}
}

func (r *pairRig) ctx() *pairCtx {
	return &pairCtx{host: r.h, kv: r.kv, now: func() time.Time { return time.Unix(r.now, 0) }}
}

func (r *pairRig) view() viewDoc {
	r.t.Helper()
	return r.ask(`{"type":"ui.view.ask","payload":{"view":"` + pairView + `"}}`)
}

func (r *pairRig) act(action string, approved bool) viewDoc {
	r.t.Helper()
	ap := ""
	if approved {
		ap = `,"approved":{"by":"u_1","role":"manager"}`
	}
	return r.ask(`{"type":"ui.action.ask","payload":{"view":"` + pairView + `","action":"` + action + `"` + ap + `}}`)
}

func (r *pairRig) ask(raw string) viewDoc {
	r.t.Helper()
	out := r.ctx().answer(parseUIEvent([]byte(raw)))
	d := parseViewAnswer(r.t, out)
	validateViewDoc(r.t, d)
	return d
}

// ---- document model ----

type viewDoc struct {
	Raw        []byte
	Components []map[string]any
	Refresh    int
}

func parseViewAnswer(t *testing.T, out []byte) viewDoc {
	t.Helper()
	var a struct {
		Document struct {
			Components []map[string]any `json:"components"`
			Refresh    struct {
				EveryS int `json:"every_s"`
			} `json:"refresh"`
		} `json:"document"`
	}
	if err := json.Unmarshal(out, &a); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, out)
	}
	return viewDoc{Raw: out, Components: a.Document.Components, Refresh: a.Document.Refresh.EveryS}
}

func (d viewDoc) button(action string) map[string]any {
	for _, c := range d.Components {
		if c["type"] == "button" && c["action"] == action {
			return c
		}
	}
	return nil
}

func (d viewDoc) has(sub string) bool { return strings.Contains(string(d.Raw), sub) }

func (d viewDoc) keys() []string {
	var out []string
	for _, m := range regexp.MustCompile(`"key":"([^"]+)"`).FindAllStringSubmatch(string(d.Raw), -1) {
		out = append(out, m[1])
	}
	return out
}

func (d viewDoc) firstKey() string {
	if len(d.Components) == 0 {
		return ""
	}
	b, _ := json.Marshal(d.Components[0]["text"])
	var t struct{ Key string }
	_ = json.Unmarshal(b, &t)
	return t.Key
}

func validateViewDoc(t *testing.T, d viewDoc) {
	t.Helper()
	var raw struct {
		Document map[string]json.RawMessage `json:"document"`
	}
	_ = json.Unmarshal(d.Raw, &raw)
	for k := range raw.Document {
		switch k {
		case "version", "components", "refresh": // no "title": core draws the entry label
		default:
			t.Fatalf("unknown or forbidden document field %q (no repeated heading)", k)
		}
	}
	if d.Refresh != 0 && (d.Refresh < 3 || d.Refresh > 60) {
		t.Fatalf("refresh every_s %d outside 3..60", d.Refresh)
	}
	allowed := map[string][]string{
		"text":       {"type", "text"},
		"notice":     {"type", "level", "text"},
		"stat_tiles": {"type", "tiles"},
		"button":     {"type", "action", "label", "style", "approve", "approve_summary", "approve_context"},
	}
	checkText := func(where string, v any) {
		m, ok := v.(map[string]any)
		if !ok || len(m) != 1 {
			t.Fatalf("%s: TEXT must be exactly one of key/literal: %v", where, v)
		}
		if k, ok := m["key"].(string); ok && enLocale[k] == "" {
			t.Fatalf("%s: key %q has no text in locales/en.json", where, k)
		}
	}
	for i, c := range d.Components {
		typ, _ := c["type"].(string)
		al, ok := allowed[typ]
		if !ok {
			t.Fatalf("component %d: type %q not allowed here (a heading would repeat the card title)", i, typ)
		}
		for k := range c {
			found := false
			for _, a := range al {
				found = found || a == k
			}
			if !found {
				t.Fatalf("component %d (%s): unknown field %q", i, typ, k)
			}
		}
		switch typ {
		case "text", "notice":
			checkText(typ, c["text"])
		case "stat_tiles":
			for _, tl := range c["tiles"].([]any) {
				checkText("tile label", tl.(map[string]any)["label"])
			}
		case "button":
			checkText("button label", c["label"])
			if a, has := c["approve"]; has {
				if a != "manager" {
					t.Fatalf("approve must be manager: %v", a)
				}
				checkText("approve_summary", c["approve_summary"])
				if ctx, ok := c["approve_context"].([]any); ok {
					if len(ctx) > 2 {
						t.Fatalf("approve_context has %d entries", len(ctx))
					}
					for _, x := range ctx {
						checkText("approve_context", x)
					}
				}
			} else if c["approve_summary"] != nil || c["approve_context"] != nil {
				t.Fatalf("approve_summary/context without approve")
			}
		}
	}
	for _, k := range d.keys() {
		if enLocale[k] == "" {
			t.Fatalf("key %q has no text in locales/en.json", k)
		}
	}
}

// ---- idle ----

func TestIdleNotPaired_StartNeedsManagerPinAndStartsNothing(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", statusNone)
	d := r.view()
	b := d.button("start")
	if b == nil || b["approve"] != "manager" {
		t.Fatalf("start must exist and need the manager PIN: %s", d.Raw)
	}
	if r.s.count("start") != 0 || d.Refresh != 0 {
		t.Fatalf("an idle screen starts nothing and does not refresh: %v refresh %d", r.s.calls, d.Refresh)
	}
}

func TestStartWithoutApprovalIsRefusedAndNeverCallsTheHost(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", statusNone)
	d := r.act("start", false)
	if r.s.count("start") != 0 {
		t.Fatal("start ran without the manager PIN")
	}
	if !d.has("notice.not_approved") {
		t.Fatalf("want the not_approved notice: %s", d.Raw)
	}
	r.act("disconnect", false)
	if r.s.count("disconnect") != 0 {
		t.Fatal("disconnect ran without the manager PIN")
	}
	r.act("nonsense", true)
	if len(r.s.calls) != 0 && r.s.count("start")+r.s.count("disconnect") != 0 {
		t.Fatal("unknown action ran something")
	}
}

func TestProviderIsAlwaysTeyaAndOnlyGenericOpsAreUsed(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", statusNone, statusWait, statusDone, statusPaired).say("start", startAns("123456", 10*time.Minute))
	r.view()
	r.act("start", true)
	r.view()
	r.view()
	r.act("disconnect", true)
	r.act("start", true)
	r.act("cancel", false)
	ok := map[string]bool{"start": true, "status": true, "cancel": true, "disconnect": true}
	for _, c := range r.s.calls {
		if c.provider != "teya" || !ok[c.op] {
			t.Fatalf("call %+v: provider must be teya and op one of start/status/cancel/disconnect (no confirm: the code is typed on the shop's own machine)", c)
		}
	}
}

// ---- pairing ----

func startPairing(r *pairRig) viewDoc {
	r.s.say("status", statusWait).say("start", startAns("482913", 10*time.Minute))
	return r.act("start", true)
}

func TestPairingShowsTheSixDigitCodeBigWithMinutesLeftAndCancel(t *testing.T) {
	r := newPairRig(t)
	d := startPairing(r)
	if !d.has(`"value":"482913"`) {
		t.Fatalf("the code must be a stat tile value: %s", d.Raw)
	}
	if !d.has("pairing.minutes_left_10") {
		t.Fatalf("want 10 minutes left: %s", d.Raw)
	}
	if d.button("cancel") == nil || d.button("cancel")["approve"] != nil {
		t.Fatalf("cancel must exist and need no PIN: %s", d.Raw)
	}
	if d.button("start") != nil || d.Refresh != 3 {
		t.Fatalf("no start while pairing; refresh 3 s; got refresh %d", d.Refresh)
	}
	if r.s.last("start") != `{}` {
		t.Fatalf("start body %q", r.s.last("start"))
	}
}

func (h *scriptHost) last(op string) string {
	for i := len(h.calls) - 1; i >= 0; i-- {
		if h.calls[i].op == op {
			return h.calls[i].body
		}
	}
	return ""
}

func TestCountdownRoundsUpAndEveryKeyExists(t *testing.T) {
	cases := map[int64]string{0: "pairing.minutes_left_10", 60: "pairing.minutes_left_9", 61: "pairing.minutes_left_9",
		569: "pairing.less_than_a_minute", 540: "pairing.minutes_left_1", 570: "pairing.less_than_a_minute", 599: "pairing.less_than_a_minute"}
	for off, want := range cases {
		r := newPairRig(t)
		startPairing(r)
		r.now = testNow + off
		d := r.view()
		if !d.has(want) {
			t.Errorf("after %ds want %s: %s", off, want, d.Raw)
		}
	}
	for n := 1; n <= 15; n++ {
		if enLocale[fmt.Sprintf("payment_teya.pairing.minutes_left_%d", n)] == "" {
			t.Errorf("minutes_left_%d missing", n)
		}
	}
}

func TestDoubleStartKeepsTheOpenPairing(t *testing.T) {
	r := newPairRig(t)
	startPairing(r)
	d := r.act("start", true) // a second tap while a code is on screen
	if r.s.count("start") != 1 || !d.has("482913") {
		t.Fatalf("a second start must keep the first pairing: %d starts, %s", r.s.count("start"), d.Raw)
	}
}

func TestPairingBecomesPairedWithMaskedTerminal(t *testing.T) {
	r := newPairRig(t)
	startPairing(r)
	r.s.say("status", statusDone, statusPaired)
	d := r.view()
	if d.has("482913") || d.has("eEGSLWR4") || d.has("flow_1") {
		t.Fatalf("code, full terminal id or flow id still on screen: %s", d.Raw)
	}
	if !d.has("…LWR4") {
		t.Fatalf("masked terminal missing: %s", d.Raw)
	}
	u := d.button("disconnect")
	if u == nil || u["approve"] != "manager" {
		t.Fatalf("unpair needs the manager PIN: %s", d.Raw)
	}
	// kept after the flow: the next idle view still shows the mask.
	if again := r.view(); !again.has("…LWR4") {
		t.Fatalf("paired view lost the terminal: %s", again.Raw)
	}
}

func TestTerminalIDIsAlwaysMasked(t *testing.T) {
	for in, want := range map[string]string{"eEGSLWR4": "…LWR4", "abcdefghij": "…ghij", "ab12": "…12", "": ""} {
		if got := maskTerminal(in); got != want {
			t.Errorf("maskTerminal(%q) = %q want %q", in, got, want)
		}
	}
}

func TestPairedIdleShowsMaskFromStatusAndUnpair(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", statusPaired)
	d := r.view()
	if !d.has("…LWR4") || d.button("disconnect") == nil || d.button("start") != nil {
		t.Fatalf("%s", d.Raw)
	}
	if d.Refresh != 30 {
		t.Fatalf("paired refresh %d", d.Refresh)
	}
}

func TestLostPairingOffersPairAgainAndUnpair(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", statusLost)
	d := r.view()
	if d.firstKey() != "payment_teya.pairing.lost" || d.button("start") == nil || d.button("disconnect") == nil {
		t.Fatalf("%s", d.Raw)
	}
}

func TestRemoteExpiredCancelledFailedEndThePairingAndHideTheCode(t *testing.T) {
	for state, notice := range map[string]string{"expired": "expired", "cancelled": "expired", "failed": "failed",
		"not_connected": "failed", "mode_mismatch": "failed", "weird": "failed"} {
		r := newPairRig(t)
		startPairing(r)
		r.s.say("status", `{"state":"`+state+`","credential_source":"none"}`)
		d := r.view()
		if d.has("482913") || !d.has("notice."+notice) || d.button("start") == nil {
			t.Errorf("%s: %s", state, d.Raw)
		}
		if r.kv.get(pairStateKey) != "" && strings.Contains(r.kv.get(pairStateKey), "482913") {
			t.Errorf("%s: code still stored", state)
		}
	}
}

func TestCodeIsNotShownAfterItsExpiryAndFlowIsCancelled(t *testing.T) {
	r := newPairRig(t)
	startPairing(r)
	r.now = testNow + 601
	d := r.view()
	if d.has("482913") || !d.has("notice.expired") {
		t.Fatalf("%s", d.Raw)
	}
	if r.s.count("cancel") != 1 {
		t.Fatalf("the cloud flow must be ended once, got %d cancels", r.s.count("cancel"))
	}
}

func TestPairedAtTheLastSecondIsAdoptedNotExpired(t *testing.T) {
	r := newPairRig(t)
	startPairing(r)
	r.now = testNow + 650
	r.s.say("status", statusDone, statusPaired)
	d := r.view()
	if d.has("notice.expired") || d.button("disconnect") == nil || r.s.count("cancel") != 0 {
		t.Fatalf("a redeemed code must win over the clock: %s", d.Raw)
	}
}

func TestCancelNeedsNoPinEndsTheFlowAndDropsTheCode(t *testing.T) {
	r := newPairRig(t)
	startPairing(r)
	r.s.say("status", statusNone)
	d := r.act("cancel", false)
	if r.s.count("cancel") != 1 || !strings.Contains(r.s.last("cancel"), "flow_1") || d.has("482913") || d.button("start") == nil {
		t.Fatalf("%s calls %v", d.Raw, r.s.calls)
	}
	if strings.Contains(r.kv.get(pairStateKey), "482913") {
		t.Fatal("code stays in storage after cancel")
	}
}

func TestUnpairDisconnectsAndFailureKeepsPaired(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", statusPaired).say("disconnect", errAns("save_failed"))
	d := r.act("disconnect", true)
	if !d.has("notice.disconnect_failed") || d.button("disconnect") == nil {
		t.Fatalf("a failed unpair must say so and stay paired: %s", d.Raw)
	}
	r.s.say("disconnect", `{"credential_source":"none"}`).say("status", statusNone)
	d = r.act("disconnect", true)
	if d.button("start") == nil || d.has("…LWR4") {
		t.Fatalf("after unpair: %s", d.Raw)
	}
	if !strings.Contains(r.s.last("disconnect"), `"has_own_key":false`) {
		t.Fatalf("disconnect body %q", r.s.last("disconnect"))
	}
}

// ---- errors, offline ----

func TestStartErrorsBecomeNotices(t *testing.T) {
	cases := map[string]string{"rate_limited": "limit", "http_429": "limit", "offline": "offline", "not_enrolled": "not_enrolled",
		"not_supported": "not_supported", "not_configured": "not_configured", "http_403": "role", "device_role_forbidden": "role",
		"provider_unavailable": "offline", "http_503": "offline", "something_new": "failed", "save_failed": "failed"}
	for code, notice := range cases {
		r := newPairRig(t)
		r.s.say("status", statusNone).say("start", errAns(code))
		d := r.act("start", true)
		if !d.has("notice."+notice) || d.button("start") == nil {
			t.Errorf("%s: want notice %s: %s", code, notice, d.Raw)
		}
	}
}

// slotView asks the view as the Card readers page does (core adds "slot").
func (r *pairRig) slotView() viewDoc {
	r.t.Helper()
	return r.ask(`{"type":"ui.view.ask","payload":{"view":"` + pairView + `","params":{"slot":"payments.providers"}}}`)
}

// A refused connect call means the till has not allowed the plugin to connect
// yet (core asks this view only on a till that may hold the connection). In
// the Card readers slot core draws its own "Allow" card, so the plugin draws
// nothing there; on its OWN page (the menu tile) it must never be an empty
// page: one short line says what is missing and where to allow it.
func TestRefusedHostSaysWhatIsMissingOnItsOwnPageAndDrawsNothingInTheSlot(t *testing.T) {
	r := newPairRig(t)
	r.s.rc["status"] = -2
	if d := r.slotView(); len(d.Components) != 0 {
		t.Fatalf("in the slot core's Allow card stands in, the plugin draws no card: %s", d.Raw)
	}
	d := r.view()
	if len(d.Components) != 1 || d.Components[0]["type"] != "notice" || d.Components[0]["level"] != "warn" || !d.has("pairing.not_allowed") {
		t.Fatalf("the plugin's own page must say what is missing: %s", d.Raw)
	}
	if d.button("start") != nil {
		t.Fatalf("no Pair button that would be refused: %s", d.Raw)
	}
	if txt := enLocale["payment_teya.pairing.not_allowed"]; !strings.Contains(txt, "Card readers") || !strings.Contains(txt, "Allow") {
		t.Errorf("the line must say where to allow it: %q", txt)
	}
	r = newPairRig(t)
	r.s.rc["start"], r.s.rc["status"] = -2, -2
	if d := r.act("start", true); !d.has("notice.role") && !d.has("pairing.not_allowed") {
		t.Fatalf("%s", d.Raw)
	}
}

// The cloud can be slower than the screen's own deadline while the code is
// open (live till, 2026-12-22: the view timed out every few seconds). Core then
// answers the status look with "timeout" before that deadline. The card must
// keep the code and say it is waiting: never an error, never an empty card.
func TestSlowStatusWhilePairingKeepsTheCodeAndSaysWaiting(t *testing.T) {
	r := newPairRig(t)
	startPairing(r)
	r.s.say("status", errAns("timeout"))
	d := r.view()
	if !d.has("482913") || !d.has("pairing.waiting") || d.Refresh == 0 || d.button("cancel") == nil {
		t.Fatalf("a slow look must keep the code and say waiting: %s", d.Raw)
	}
	if d.has(`"level":"error"`) || d.has("offline_retry") || d.has("notice.failed") {
		t.Fatalf("a slow look is not an error and not offline: %s", d.Raw)
	}
	if txt := enLocale["payment_teya.pairing.waiting"]; !strings.Contains(txt, "Waiting for the card machine") {
		t.Errorf("waiting text = %q", txt)
	}
	// It keeps looking, and adopts the pairing the moment the cloud answers.
	r.s.say("status", statusDone, statusPaired)
	if d := r.view(); !d.has("pairing.paired") {
		t.Fatalf("the next good answer completes the pairing: %s", d.Raw)
	}
}

func TestSlowStatusWhenIdleIsACheckNotAnError(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", errAns("timeout"))
	d := r.view()
	if len(d.Components) != 1 || d.Components[0]["level"] != "info" || !d.has("pairing.checking") || d.Refresh == 0 {
		t.Fatalf("a slow look when idle says it is checking and looks again: %s", d.Raw)
	}
}

func TestBadCodeFromTheEngineIsRefusedAndNotEchoed(t *testing.T) {
	for _, code := range []string{"12", "12<script>", "1234567", "", "abcdef"} {
		r := newPairRig(t)
		r.s.say("status", statusNone).say("start", startAns(code, 10*time.Minute))
		d := r.act("start", true)
		if d.has("script") || d.has(code+`"`) && code != "" || !d.has("notice.failed") {
			t.Errorf("code %q: %s", code, d.Raw)
		}
		if r.s.count("cancel") != 1 {
			t.Errorf("code %q: the unusable flow must be cancelled", code)
		}
	}
}

func TestStartAnswerWithoutFlowIDIsRefused(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", statusNone).say("start", `{"user_code":"123456"}`)
	if d := r.act("start", true); d.has("123456") || !d.has("notice.failed") {
		t.Fatalf("%s", d.Raw)
	}
}

func TestExpiryFallsBackToTenMinutesAndIsClamped(t *testing.T) {
	for _, ans := range []string{`{"flow_id":"f","user_code":"123456"}`, `{"flow_id":"f","user_code":"123456","expires_in":0}`,
		`{"flow_id":"f","user_code":"123456","expires_in":999999}`, `{"flow_id":"f","user_code":"123456","expires_at":"garbage"}`} {
		r := newPairRig(t)
		r.s.say("status", statusWait).say("start", ans)
		d := r.act("start", true)
		if !d.has("minutes_left_10") {
			t.Errorf("%s: %s", ans, d.Raw)
		}
	}
	r := newPairRig(t)
	r.s.say("status", statusWait).say("start", `{"flow_id":"f","user_code":"123456","expires_in":120}`)
	if d := r.act("start", true); !d.has("minutes_left_2") {
		t.Fatalf("%s", d.Raw)
	}
}

func TestOfflineDuringPairingKeepsTheCodeAndKeepsPolling(t *testing.T) {
	r := newPairRig(t)
	startPairing(r)
	r.s.say("status", errAns("offline"))
	d := r.view()
	if !d.has("482913") || !d.has("pairing.offline_retry") || d.Refresh == 0 || d.button("cancel") == nil {
		t.Fatalf("%s", d.Raw)
	}
	r.s.rc["status"] = -3
	if d := r.view(); !d.has("482913") {
		t.Fatalf("a host error must not end the pairing: %s", d.Raw)
	}
}

func TestOfflineWhenIdleSaysSoFirstAndRetries(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", errAns("offline"))
	d := r.view()
	if len(d.Components) == 0 || d.Components[0]["type"] != "notice" || !d.has("notice.offline") || d.Refresh == 0 {
		t.Fatalf("%s", d.Raw)
	}
}

func TestStatusLineIsFirstInEveryState(t *testing.T) {
	ok := func(typ any) bool { return typ == "notice" || typ == "text" }
	docs := map[string]func() viewDoc{
		"not paired": func() viewDoc { r := newPairRig(t); r.s.say("status", statusNone); return r.view() },
		"paired":     func() viewDoc { r := newPairRig(t); r.s.say("status", statusPaired); return r.view() },
		"lost":       func() viewDoc { r := newPairRig(t); r.s.say("status", statusLost); return r.view() },
		"pairing":    func() viewDoc { return startPairing(newPairRig(t)) },
		"pairing offline": func() viewDoc {
			r := newPairRig(t)
			startPairing(r)
			r.s.say("status", errAns("offline"))
			return r.view()
		},
		"idle offline": func() viewDoc { r := newPairRig(t); r.s.say("status", errAns("offline")); return r.view() },
		"error": func() viewDoc {
			r := newPairRig(t)
			r.s.say("status", statusNone).say("start", errAns("rate_limited"))
			return r.act("start", true)
		},
	}
	for name, f := range docs {
		d := f()
		if len(d.Components) == 0 || !ok(d.Components[0]["type"]) {
			t.Errorf("%s: first component must be a notice or text (the collapsed card's status line): %s", name, d.Raw)
		}
		for _, c := range d.Components {
			if c["type"] == "heading" {
				t.Errorf("%s: a heading repeats the card title", name)
			}
		}
	}
}

func TestNoSecretOrIDInDocumentsStorageOrLogs(t *testing.T) {
	var logs []string
	logHook = func(m string) { logs = append(logs, m) }
	defer func() { logHook = nil }()
	r := newPairRig(t)
	r.s.say("status", statusNone, statusWait, `{"state":"connected","credential_source":"app","terminal_id":"eEGSLWR4","client_secret":"CANARY","access_token":"CANARY","api_key":"CANARY"}`, statusPaired).
		say("start", `{"flow_id":"flow_SECRETID9","user_code":"482913","expires_in":600,"client_secret":"CANARY","token":"CANARY"}`)
	r.act("start", true)
	r.view()
	d := r.view()
	r.act("disconnect", true)
	r.s.say("start", errAns("CANARY654321"))
	r.act("start", true)
	for _, s := range append(logs, string(d.Raw), r.kv.get(pairStateKey)) {
		for _, bad := range []string{"CANARY", "482913", "flow_SECRETID9", "eEGSLWR4"} {
			if strings.Contains(s, bad) {
				t.Fatalf("%q leaked into %q", bad, s)
			}
		}
	}
	if len(logs) == 0 {
		t.Fatal("expected fixed log lines")
	}
}

func TestOtherViewsAreHidden(t *testing.T) {
	r := newPairRig(t)
	out := r.ctx().answer(parseUIEvent([]byte(`{"type":"ui.view.ask","payload":{"view":"somebody.else"}}`)))
	if d := parseViewAnswer(t, out); len(d.Components) != 0 || len(r.s.calls) != 0 {
		t.Fatalf("%s", out)
	}
}

// ---- end to end over the fake POSLink, through a fake cloud engine ----

type engineHost struct {
	b      *fakeBroker
	paired bool
	down   bool
	leak   bool
	n      int
	calls  []string
}

func (e *engineHost) connect(provider, op string, req []byte) ([]byte, int32) {
	e.calls = append(e.calls, op)
	ret := func(v any) ([]byte, int32) { j, _ := json.Marshal(v); return j, int32(len(j)) }
	if provider != "teya" {
		return nil, -4
	}
	if e.down {
		return ret(map[string]any{"error": map[string]any{"code": "offline"}})
	}
	var in struct {
		FlowID string `json:"flow_id"`
	}
	_ = json.Unmarshal(req, &in)
	switch op {
	case "start":
		e.n++
		_, out := e.b.http("POST", "/poslink/v1/epos/pairings", map[string]string{"Idempotency-Key": fmt.Sprintf("engine-%d", e.n)}, map[string]any{})
		var p map[string]any
		_ = json.Unmarshal(out, &p)
		a := map[string]any{"flow_id": p["pairing_id"], "user_code": p["user_code"], "expires_at": p["expires_at"]}
		if e.leak {
			a["client_secret"] = "CANARY_SECRET"
		}
		return ret(a)
	case "status":
		if in.FlowID == "" {
			src := "none"
			if e.paired {
				src = "app"
			}
			return ret(map[string]any{"state": "none", "credential_source": src})
		}
		st, out := e.b.http("GET", "/poslink/v1/epos/pairings/"+in.FlowID, nil, nil)
		if st == 404 {
			return ret(map[string]any{"error": map[string]any{"code": "http_404"}})
		}
		var p map[string]any
		_ = json.Unmarshal(out, &p)
		a := map[string]any{"state": map[string]string{"PENDING": "waiting", "COMPLETED": "connected", "EXPIRED": "expired"}[p["status"].(string)]}
		if a["state"] == "connected" {
			e.paired = true
			a["credential_source"] = "app"
			a["terminal_id"] = p["terminal_id"]
			if e.leak {
				a["client_secret"], a["client_id"] = p["client_secret"], p["client_id"]
			}
		}
		return ret(a)
	case "cancel":
		return ret(map[string]any{})
	case "disconnect":
		e.paired = false
		return ret(map[string]any{"credential_source": "none"})
	}
	return ret(map[string]any{"error": map[string]any{"code": "bad_request"}})
}

func newEngineRig(t *testing.T) (*pairRig, *engineHost, *fakePOSLink) {
	clk := &fakeClock{t: time.Unix(testNow, 0)}
	f := newFake(t, clk)
	e := &engineHost{b: newBroker(f), leak: true}
	r := newPairRig(t)
	r.h = e
	return r, e, f
}

func TestEndToEndPairingOverTheFakePOSLink(t *testing.T) {
	r, e, f := newEngineRig(t)
	d := r.view()
	if d.button("start") == nil {
		t.Fatalf("%s", d.Raw)
	}
	d = r.act("start", true)
	if !d.has(`"value":"123451"`) || !d.has("minutes_left_10") {
		t.Fatalf("documented user_code/expires_at must reach the view: %s", d.Raw)
	}
	if d := r.view(); !d.has("123451") {
		t.Fatalf("code stays while waiting: %s", d.Raw)
	}
	f.pairTapped = true // the owner typed the code on the machine
	d = r.view()
	if d.has("CANARY") || d.has("123451") || !d.has("…0001") || d.button("disconnect") == nil {
		t.Fatalf("paired view wrong (leaking engine, masked terminal): %s", d.Raw)
	}
	if !e.paired {
		t.Fatal("engine not paired")
	}
	r.act("disconnect", true)
	if e.paired || r.view().button("start") == nil {
		t.Fatal("unpair did not return to not paired")
	}
}

func TestEndToEndExpiredAtTeya(t *testing.T) {
	r, _, f := newEngineRig(t)
	r.act("start", true)
	f.pairExpired = true
	d := r.view()
	if d.has("123451") || !d.has("notice.expired") {
		t.Fatalf("%s", d.Raw)
	}
}

func TestEndToEndEngineDownIsOfflineNotFailed(t *testing.T) {
	r, e, _ := newEngineRig(t)
	r.act("start", true)
	e.down = true
	d := r.view()
	if !d.has("123451") || !d.has("offline_retry") {
		t.Fatalf("%s", d.Raw)
	}
}

// ---- manifest ----

func readManifest(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestManifestDeclaresTheProviderSlotAndNoPairingHook(t *testing.T) {
	m := readManifest(t)
	if m["version"] != "0.4.5" || m["canonical_type"] != "payment" {
		t.Fatalf("version %v type %v", m["version"], m["canonical_type"])
	}
	perms := fmt.Sprint(m["permissions"])
	for _, p := range []string{"ui:page", "ui:slot:payments.providers", "net:payment_broker"} {
		if !strings.Contains(perms, p) {
			t.Errorf("permission %s missing", p)
		}
	}
	hooks := map[string]bool{}
	for _, h := range m["hooks"].([]any) {
		hooks[h.(map[string]any)["event"].(string)] = true
	}
	if hooks["payment.teya.pairing"] {
		t.Error("the old pairing hook must be gone: the slot view replaces it")
	}
	for _, e := range []string{"ui.view.ask", "ui.action.ask", "payment.teya.authorize", "payment.teya.refund", "payment.teya.readers", "payment.teya.requested"} {
		if !hooks[e] {
			t.Errorf("hook %s missing", e)
		}
	}
	var page, pay map[string]any
	for _, e := range m["entries"].([]any) {
		em := e.(map[string]any)
		if em["type"] == "page" {
			page = em
		}
		if em["type"] == "payment" {
			pay = em
		}
	}
	if page == nil || page["slot"] != "payments.providers" || page["view"] != pairView ||
		page["route"] != "/plugin/com.universaltill.payment-teya/setup" {
		t.Fatalf("page entry %v", page)
	}
	if enLocale[page["label"].(string)] == "" {
		t.Errorf("page label %v has no en.json text", page["label"])
	}
	cfg, _ := pay["config"].(map[string]any)
	conn, _ := cfg["connect"].(map[string]any)
	if conn["source_setting"] != "credential_source" {
		t.Fatalf("payment entry must declare config.connect.source_setting: %v", pay)
	}
}

func TestManifestCredentialSourceHasNoLegacyKey(t *testing.T) {
	m := readManifest(t)
	found := false
	for _, s := range m["settings"].([]any) {
		sm := s.(map[string]any)
		if sm["key"] == "credential_source" {
			found = true
			if sm["default_value"] != "none" {
				t.Errorf("default %v", sm["default_value"])
			}
			for _, k := range []string{"label", "help"} {
				if enLocale[sm[k].(string)] == "" {
					t.Errorf("%s key missing in en.json", k)
				}
			}
		}
		if sm["type"] == "secret" {
			t.Errorf("no secret setting on the till: %v", sm["key"])
		}
	}
	if !found {
		t.Fatal("credential_source setting missing")
	}
	b, _ := json.Marshal(m)
	if strings.Contains(string(b), "legacy_key") {
		t.Error("legacy_key is Stripe's; the contract gives Teya no typed key")
	}
}

func TestManifestConnectDescriptorDraft(t *testing.T) {
	m := readManifest(t)
	c, ok := m["connect"].(map[string]any)
	if !ok {
		t.Fatal("connect block missing")
	}
	if c["provider"] != "teya" || c["flow"] != "pairing_code" || c["custody"] != "relay" {
		t.Fatalf("%v", c)
	}
	b, _ := json.Marshal(c)
	s := string(b)
	for _, want := range []string{"https://api.teya.com", "/poslink/v1/epos/pairings", "https://id.teya.com/oauth/v2/oauth-token",
		"epos_pairing", "/pairing_id", "/user_code", "/status", "/terminal_id"} {
		if !strings.Contains(s, want) {
			t.Errorf("descriptor lacks %s", want)
		}
	}
	// Secrets by NAME only: no credential-looking value, nothing but https URLs.
	for _, u := range regexp.MustCompile(`"(\w+://[^"]*)"`).FindAllStringSubmatch(s, -1) {
		if !strings.HasPrefix(u[1], "https://") || strings.Contains(u[1], "@") {
			t.Errorf("url %s", u[1])
		}
	}
	for _, bad := range []string{"Bearer ", "Basic ", "sk_", "password"} {
		if strings.Contains(s, bad) {
			t.Errorf("descriptor contains %q", bad)
		}
	}
	// A value is a JSON pointer ("/x") or a {template} the cloud fills in at
	// call time (the revoke form: {pair:client_id}, {token}); never a literal.
	if regexp.MustCompile(`"(client_secret|client_id|token|password)":"[^/{]`).MatchString(s) ||
		regexp.MustCompile(`"(client_secret|client_id|token|password)":"\{[^}]*[^}\w:]`).MatchString(s) {
		t.Errorf("a credential-looking value in the descriptor (only JSON pointers or {templates} are allowed): %s", s)
	}
	sec := fmt.Sprint(c["partner_secrets"])
	if sec != "[client_secret]" || fmt.Sprint(c["partner_params"]) != "[client_id]" {
		t.Errorf("partner_secrets %s params %v", sec, c["partner_params"])
	}
	// Sandbox = teya.xyz (proven 2026-12-16 by scripts/sandbox-smoke.sh), live = teya.com.
	envs, _ := c["environments"].(map[string]any)
	if envs["test"] == nil || envs["live"] == nil {
		t.Fatalf("test and live environments needed: %v", envs)
	}
	for name, suffix := range map[string]string{"test": ".teya.xyz", "live": ".teya.com"} {
		e, _ := envs[name].(map[string]any)
		hosts := fmt.Sprint(e["hosts"])
		eb, _ := json.Marshal(e)
		for _, u := range regexp.MustCompile(`"https://([^/"]+)`).FindAllStringSubmatch(string(eb), -1) {
			if !strings.HasSuffix(u[1], suffix) || !strings.Contains(hosts, u[1]) {
				t.Errorf("%s: url host %s not a listed %s host (%s)", name, u[1], suffix, hosts)
			}
		}
	}
	// Money ops are bound by core and idempotent; refund is the main till's only.
	relay, _ := c["relay"].(map[string]any)
	for op, bind := range map[string]string{"payment_start": "authorize", "refund": "refund"} {
		o, _ := relay[op].(map[string]any)
		if o["binding"] != bind || o["idempotency_header"] != "Idempotency-Key" {
			t.Errorf("%s: %v", op, o)
		}
	}
	if r, _ := relay["refund"].(map[string]any); fmt.Sprint(r["roles"]) != "[main]" {
		t.Errorf("refund roles %v", r["roles"])
	}
	doc, err := os.ReadFile("../docs/connect-descriptor.md")
	if err != nil || !strings.Contains(string(doc), "UNVERIFIED") {
		t.Fatalf("docs/connect-descriptor.md must exist and mark the guesses UNVERIFIED: %v", err)
	}
}

func TestEveryLocaleKeyIsUsedOrDeclared(t *testing.T) {
	src, _ := os.ReadFile("pairview.go")
	mf, _ := os.ReadFile("../manifest.json")
	all := string(src) + string(mf)
	for k := range enLocale {
		short := strings.TrimPrefix(k, "payment_teya.pairing.")
		if strings.HasPrefix(short, "minutes_left_") || strings.HasPrefix(short, "notice.") {
			continue
		}
		if !strings.Contains(all, k) && !strings.Contains(all, `"`+short+`"`) {
			t.Errorf("locale key %s is unused", k)
		}
	}
}

// L1: the collapsed card's status line is the STATE; the notice follows it.
func TestStateLineComesBeforeTheNotice(t *testing.T) {
	r := newPairRig(t)
	r.s.say("status", statusNone).say("start", errAns("rate_limited"))
	d := r.act("start", true)
	if len(d.Components) < 2 || !strings.Contains(fmt.Sprint(d.Components[0]["text"]), "not_paired") || d.Components[1]["type"] != "notice" {
		t.Fatalf("state line must precede the notice: %s", d.Raw)
	}
	r = newPairRig(t)
	r.s.say("status", statusPaired).say("disconnect", errAns("offline"))
	d = r.act("disconnect", true)
	if len(d.Components) < 2 || !strings.Contains(fmt.Sprint(d.Components[0]["text"]), "paired") || d.Components[1]["type"] != "notice" {
		t.Fatalf("paired: state line must precede the notice: %s", d.Raw)
	}
}

// L2: a definite error ends the pairing view in every phase; transient ones keep polling.
func TestDefiniteErrorsEndAnOpenPairingTransientOnesDoNot(t *testing.T) {
	for code, notice := range map[string]string{"not_configured": "not_configured", "not_supported": "not_supported",
		"bad_request": "failed", "failed": "failed"} {
		r := newPairRig(t)
		startPairing(r)
		r.s.say("status", errAns(code), statusNone).n["status"] = 0
		d := r.view()
		if d.has("482913") || !d.has("notice."+notice) || d.button("start") == nil {
			t.Errorf("%s: %s", code, d.Raw)
		}
		if strings.Contains(r.kv.get(pairStateKey), "482913") {
			t.Errorf("%s: code still stored", code)
		}
	}
	for _, code := range []string{"offline", "http_503", "http_429", "save_failed"} {
		r := newPairRig(t)
		startPairing(r)
		r.s.say("status", errAns(code))
		if d := r.view(); !d.has("482913") {
			t.Errorf("%s must keep the pairing: %s", code, d.Raw)
		}
	}
}

// L5: expires_in wins over the absolute expires_at (a skewed till clock).
func TestExpiresInWinsOverExpiresAt(t *testing.T) {
	r := newPairRig(t)
	far := time.Unix(testNow, 0).Add(9 * time.Minute).UTC().Format(time.RFC3339)
	r.s.say("status", statusWait).say("start", `{"flow_id":"f","user_code":"123456","expires_in":120,"expires_at":"`+far+`"}`)
	if d := r.act("start", true); !d.has("minutes_left_2") {
		t.Fatalf("%s", d.Raw)
	}
}

// L6: raw cloud codes are never logged.
func TestRawCloudCodesAreNotLogged(t *testing.T) {
	var logs []string
	logHook = func(m string) { logs = append(logs, m) }
	defer func() { logHook = nil }()
	r := newPairRig(t)
	startPairing(r)
	r.s.say("cancel", errAns("RAWCODE_XYZ"))
	r.act("cancel", false)
	for _, l := range logs {
		if strings.Contains(l, "RAWCODE_XYZ") {
			t.Fatalf("raw code logged: %s", l)
		}
	}
}
