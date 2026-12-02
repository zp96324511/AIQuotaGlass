package providers

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"testing"
	"time"

	"aiquotaglass/internal/config"
)

// Fixtures mirror the real portal responses (2026-12-02 capture).

// teleagentPointsFixture is a trimmed copy of
// /meter/super-agent/user/portal/points/detail: the aggregated 积分福利社
// roll-up (9200 = 100+3000+3000+3000 from the subItems) plus the first-day
// daily pool that was already being consumed.
const teleagentPointsFixture = `{
	"code": 200, "message": "success",
	"data": {
		"pointsBalance": 9170.89, "userRole": "INDIVIDUAL",
		"groups": [{
			"type": "campaign", "typeName": "积分福利社",
			"active": [{
				"name": "积分福利社", "status": "consuming",
				"totalQuota": 9200, "usedQuota": 29.11, "balance": 9170.89, "usedRate": 0.32,
				"effectiveStart": "2026-12-01 19:07:33", "effectiveEnd": "2026-12-30 23:59:59",
				"isAggregated": true,
				"subItems": [
					{"name": "每日登录积分", "status": "consuming", "totalQuota": 100, "usedQuota": 27.64, "balance": 72.36, "effectiveEnd": "2026-12-30 23:59:59", "isAggregated": false, "isExpired": false, "planCode": "bp_sys_daily_login"},
					{"name": "【邀新活动】首次使用", "status": "active", "totalQuota": 3000, "usedQuota": 0, "balance": 3000, "effectiveEnd": "2026-12-31 20:00:29", "isAggregated": false, "isExpired": false},
					{"name": "月度积分赠礼", "status": "active", "totalQuota": 3000, "usedQuota": 1.47, "balance": 2998.53, "effectiveEnd": "2026-12-31 23:59:59", "isAggregated": false, "isExpired": false},
					{"name": "首登即赠积分礼", "status": "active", "totalQuota": 3000, "usedQuota": 0, "balance": 3000, "effectiveEnd": "2027-03-01 19:06:16", "isAggregated": false, "isExpired": false}
				],
				"isExpired": false
			}],
			"invalid": []
		}]
	}
}`

func TestParseTeleagentPoints(t *testing.T) {
	data, err := decodeTeleagentEnvelope([]byte(teleagentPointsFixture))
	if err != nil {
		t.Fatalf("envelope: %v", err)
	}
	payload, err := parseTeleagentPoints(data)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if payload.PointsBalance != 9170.89 || payload.UserRole != "INDIVIDUAL" {
		t.Fatalf("balance/role = %v/%q, want 9170.89/INDIVIDUAL", payload.PointsBalance, payload.UserRole)
	}
	if len(payload.Groups) != 1 || payload.Groups[0].TypeName != "积分福利社" {
		t.Fatalf("groups = %+v", payload.Groups)
	}
}

func TestTeleagentAggregate(t *testing.T) {
	data, _ := decodeTeleagentEnvelope([]byte(teleagentPointsFixture))
	payload, _ := parseTeleagentPoints(data)
	// Only top-level active items count: the aggregated roll-up already sums
	// its subItems (9200 = 100+3000+3000+3000).
	total, used, earliest := teleagentAggregate(payload.Groups)
	if total != 9200 || used != 29.11 {
		t.Fatalf("total/used = %v/%v, want 9200/29.11", total, used)
	}
	want := time.Date(2026, 12, 30, 23, 59, 59, 0, time.Local)
	if !earliest.Equal(want) {
		t.Fatalf("earliest = %v, want %v", earliest, want)
	}
}

func TestTeleagentAggregateMultiGroupAndExpired(t *testing.T) {
	// A second group with a non-aggregated top-level pool (e.g. a paid-plan
	// pool) joins the sum; isExpired pools and invalid[] are excluded.
	data, _ := decodeTeleagentEnvelope([]byte(teleagentPointsFixture))
	payload, _ := parseTeleagentPoints(data)
	payload.Groups = append(payload.Groups, teleagentGroup{
		Type: "package", TypeName: "套餐",
		Active: []teleagentPool{
			{Name: "套餐积分", TotalQuota: 500, UsedQuota: 100, EffectiveEnd: "2026-12-10 12:00:00"},
			{Name: "已过期加油包", TotalQuota: 1000, UsedQuota: 0, EffectiveEnd: "2026-11-01 00:00:00", IsExpired: true},
		},
		Invalid: []teleagentPool{{Name: "失效池", TotalQuota: 999}},
	})
	total, used, earliest := teleagentAggregate(payload.Groups)
	if total != 9700 || used != 129.11 {
		t.Fatalf("total/used = %v/%v, want 9700/129.11", total, used)
	}
	want := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	if !earliest.Equal(want) {
		t.Fatalf("earliest = %v, want %v (package pool expires first)", earliest, want)
	}
}

func TestTeleagentWindows(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)
	// With pool totals the window is a real quota window: Percent keeps the
	// real consumption ratio, Used carries the AVAILABLE points (the label is
	// "可用积分") and Unit marks points so the tooltip never shows "$".
	ws := teleagentWindows(5000, 10000, now)
	if len(ws) != 1 {
		t.Fatalf("windows = %+v", ws)
	}
	w := ws[0]
	if w.Key != "balance" || w.Label != "可用积分" || w.Percent != 50 || w.Used != 5000 || w.Total != 10000 || w.Unit != "积分" || w.ResetInSec != -1 || w.Status != "ok" {
		t.Fatalf("window = %+v, want balance/50/remaining 5000/total 10000/unit 积分", w)
	}
	// The tooltip value must be the remaining points, not the spent ones: with
	// 9100 pooled and 548.66 spent it shows 8551.34 remaining at 6.03%.
	w = teleagentWindows(8551.34, 9100, now)[0]
	if math.Abs(w.Used-8551.34) > 1e-6 || math.Abs(w.Percent-6.02923) > 1e-4 {
		t.Fatalf("tooltip window = %+v, want remaining 8551.34 at ~6.03%%", w)
	}
	// Without pool totals it falls back to the 10000-point reference.
	ws = teleagentWindows(9170.89, 0, now)
	if len(ws) != 1 {
		t.Fatalf("windows = %+v", ws)
	}
	w = ws[0]
	if w.Total != 0 || w.Unit != "积分" {
		t.Fatalf("fallback window = %+v, want Total=0/Unit=积分", w)
	}
	if math.Abs(w.Percent-8.2911) > 1e-6 {
		t.Fatalf("fallback percent = %v, want ~8.2911", w.Percent)
	}
	// Zero pools and zero balance reads as depleted.
	if ws := teleagentWindows(0, 0, now); ws[0].Percent != 100 {
		t.Fatalf("depleted percent = %v, want 100", ws[0].Percent)
	}
}

func TestDecodeTeleagentEnvelope(t *testing.T) {
	data, err := decodeTeleagentEnvelope([]byte(`{"code":200,"message":"success","data":{"pointsBalance":1}}`))
	if err != nil {
		t.Fatalf("success envelope: %v", err)
	}
	var probe struct {
		PointsBalance float64 `json:"pointsBalance"`
	}
	if err := json.Unmarshal(data, &probe); err != nil || probe.PointsBalance != 1 {
		t.Fatalf("data roundtrip: %v %+v", err, probe)
	}
	// Error envelopes carry string codes ("4001" on the 401 auth failure).
	if _, err := decodeTeleagentEnvelope([]byte(`{"code":"4001","message":"当前令牌是否存在","data":null}`)); err == nil {
		t.Fatal("want error for string code 4001")
	}
	if _, err := decodeTeleagentEnvelope([]byte(`{"code":500,"message":"internal error","data":null}`)); err == nil {
		t.Fatal("want error for numeric code 500")
	}
	if _, err := decodeTeleagentEnvelope([]byte(`{"message":"no code"}`)); err == nil {
		t.Fatal("want error for missing code")
	}
}

func TestParseTeleagentUsageSummary(t *testing.T) {
	body := []byte(`{"code":200,"data":{"todayTaskCount":1,"todayCallCount":1,"todayPointsUsed":15.53,"todayPointsAdded":100},"message":"success"}`)
	data, err := decodeTeleagentEnvelope(body)
	if err != nil {
		t.Fatalf("envelope: %v", err)
	}
	var payload struct {
		TodayPointsUsed float64 `json:"todayPointsUsed"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.TodayPointsUsed != 15.53 {
		t.Fatalf("todayPointsUsed/err = %v/%v, want 15.53/nil", payload.TodayPointsUsed, err)
	}
}

func TestTeleagentRoleName(t *testing.T) {
	cases := map[string]string{
		"INDIVIDUAL": "个人版",
		"ENTERPRISE": "企业版",
		"":           "",
		"OTHER":      "OTHER",
	}
	for in, want := range cases {
		if got := teleagentRoleName(in); got != want {
			t.Fatalf("roleName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTeleagentToken(t *testing.T) {
	if got := teleagentToken("  Em9xR4:eyJ.foo \n"); got != "Em9xR4:eyJ.foo" {
		t.Fatalf("trim = %q", got)
	}
	if got := teleagentToken("Bearer Em9xR4:eyJ.foo"); got != "Em9xR4:eyJ.foo" {
		t.Fatalf("bearer strip = %q", got)
	}
	if got := teleagentToken(""); got != "" {
		t.Fatalf("empty = %q", got)
	}
}

func TestTeleagentAESECBEncrypt(t *testing.T) {
	// Cross-checked against the browser probe (CryptoJS AES-ECB-PKCS7 with a
	// Utf8-parsed 16-byte key): {"x":160,"y":5} under key "xvW37h0dUT1ZjHf4".
	enc, err := teleagentAESECBEncrypt([]byte("xvW37h0dUT1ZjHf4"), []byte(`{"x":160,"y":5}`))
	if err != nil {
		t.Fatal(err)
	}
	if enc == "" || len(enc)%4 != 0 {
		t.Fatalf("ciphertext = %q (want base64)", enc)
	}
	// Deterministic: same input → same output (ECB has no IV).
	enc2, _ := teleagentAESECBEncrypt([]byte("xvW37h0dUT1ZjHf4"), []byte(`{"x":160,"y":5}`))
	if enc != enc2 {
		t.Fatalf("ECB not deterministic")
	}
	// Different key → different ciphertext.
	enc3, _ := teleagentAESECBEncrypt([]byte("AAAAAAAAAAAAAAAA"), []byte(`{"x":160,"y":5}`))
	if enc3 == enc {
		t.Fatalf("different key gave same ciphertext")
	}
}

func TestTeleagentLocateGap(t *testing.T) {
	// Build a synthetic background with a white patch at x=100..145 and a
	// jigsaw mask covering that region: the locator must pin the gap edge.
	bg := image.NewNRGBA(image.Rect(0, 0, 310, 155))
	for y := 0; y < 155; y++ {
		for x := 0; x < 310; x++ {
			// Noisy dark background.
			v := uint8(40 + (x*7+y*13)%30)
			bg.SetNRGBA(x, y, color.NRGBA{R: v, G: v, B: v + 10, A: 255})
		}
	}
	for y := 20; y < 120; y++ {
		for x := 100; x < 145; x++ {
			bg.SetNRGBA(x, y, color.NRGBA{R: 240, G: 240, B: 245, A: 255})
		}
	}
	jig := image.NewNRGBA(image.Rect(0, 0, 47, 155))
	// Mask shape: a blob whose left edge starts at jig x=10 (the piece's
	// punched-out part), so the gap's left edge in background coords is 100.
	for y := 22; y < 118; y++ {
		for x := 10; x < 42; x++ {
			jig.SetNRGBA(x, y, color.NRGBA{R: 235, G: 235, B: 240, A: 255})
		}
	}
	got := teleagentLocateGap(bg, jig)
	if got < 96 || got > 104 {
		t.Fatalf("gap x = %d, want ~100", got)
	}
}

func TestTeleagentLoginBodyMarshalsObjectCaptcha(t *testing.T) {
	// Regression for the 10980005 mystery: captchaCheckResult must serialize
	// as the OBJECT {"captchaVerification": ...} — the backend fails the JSON
	// bind on a bare string and returns the generic 500.
	b, err := json.Marshal(teleagentLoginBody{
		LoginName:          "u",
		CaptchaCheckResult: &teleagentCaptchaCheckResult{CaptchaVerification: "CIPH"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var probe map[string]any
	if err := json.Unmarshal(b, &probe); err != nil {
		t.Fatal(err)
	}
	obj, ok := probe["captchaCheckResult"].(map[string]any)
	if !ok {
		t.Fatalf("captchaCheckResult = %T (%s), want object", probe["captchaCheckResult"], b)
	}
	if obj["captchaVerification"] != "CIPH" {
		t.Fatalf("captchaVerification = %v", obj["captchaVerification"])
	}
}

func TestTeleagentUPMSCode(t *testing.T) {
	code, msg, err := teleagentUPMSCode([]byte(`{"code":"10980001","message":"success","data":{}}`))
	if err != nil || code != "10980001" {
		t.Fatalf("code=%q err=%v, want 10980001/nil", code, err)
	}
	if msg != "success" {
		t.Fatalf("msg = %q", msg)
	}
	if _, _, err := teleagentUPMSCode([]byte(`not json`)); err == nil {
		t.Fatal("want error for non-JSON body")
	}
}

func TestTeleagentTokenFromJar(t *testing.T) {
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse("https://agent.teleai.com.cn/")
	jar.SetCookies(u, []*http.Cookie{
		{Name: "other", Value: "x"},
		{Name: "operationToken", Value: "Em9xR4:eyJ.JWT"},
	})
	if got := teleagentTokenFromJar(jar); got != "Em9xR4:eyJ.JWT" {
		t.Fatalf("token = %q", got)
	}
	// Missing token → "".
	jar2, _ := cookiejar.New(nil)
	if got := teleagentTokenFromJar(jar2); got != "" {
		t.Fatalf("empty jar token = %q", got)
	}
}

func TestTeleagentPortalTokenModes(t *testing.T) {
	// Token mode: workspace empty → the cookie slot is the token.
	p := &teleagent{cfg: config.ProviderConfig{ID: "t1", Cookie: "Em9xR4:tok"}}
	tok, err := p.portalToken(context.Background(), false)
	if err != nil || tok != "Em9xR4:tok" {
		t.Fatalf("token mode = %q/%v", tok, err)
	}
	// Auto-login mode without password → clear error.
	p2 := &teleagent{cfg: config.ProviderConfig{ID: "t2", Workspace: "user"}}
	if _, err := p2.portalToken(context.Background(), false); err == nil {
		t.Fatal("want error for missing password")
	}
	// Neither → error.
	p3 := &teleagent{cfg: config.ProviderConfig{ID: "t3"}}
	if _, err := p3.portalToken(context.Background(), false); err == nil {
		t.Fatal("want error for missing token")
	}
	// autoLogin flag.
	if !p2.autoLogin() || p.autoLogin() {
		t.Fatal("autoLogin flag wrong")
	}
}
