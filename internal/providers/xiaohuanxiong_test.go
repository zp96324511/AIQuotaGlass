package providers

import (
	"testing"
	"time"
)

// Fixtures mirror the real console responses (2026-11-19 capture).

func TestParseXiaohuanxiongBalance(t *testing.T) {
	body := []byte(`{
		"code": 0, "message": "success",
		"data": {
			"available_points": 21104, "daily_points": 1104, "monthly_points": 10000,
			"reward_points": 10000, "topup_points": 0, "enterprise_topup_points": 0,
			"total_chargeable_points": 21104, "enterprise_reserved": false,
			"topup_frozen": false, "owner_type": "users", "owner_id": 2364121
		}
	}`)
	points, ownerType, err := parseXiaohuanxiongBalance(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if points != 21104 || ownerType != "users" {
		t.Fatalf("points/owner = %v/%q, want 21104/users", points, ownerType)
	}
}

func TestParseXiaohuanxiongBalanceNumericString(t *testing.T) {
	body := []byte(`{"code":0,"message":"success","data":{"available_points":"1234","owner_type":"users"}}`)
	points, _, err := parseXiaohuanxiongBalance(body)
	if err != nil || points != 1234 {
		t.Fatalf("points/err = %v/%v, want 1234/nil", points, err)
	}
}

func TestParseXiaohuanxiongBalanceAPIError(t *testing.T) {
	body := []byte(`{"code":100002,"message":"params_invalid_error","data":null}`)
	if _, _, err := parseXiaohuanxiongBalance(body); err == nil {
		t.Fatal("want error for non-zero code")
	}
}

func TestXiaohuanxiongBalanceWindowScale(t *testing.T) {
	// The points window maps against the 10000-point reference, not the
	// 100-unit currency scale.
	cases := []struct {
		remaining float64
		percent   float64
	}{
		{21104, 0}, // above reference: full
		{10000, 0}, // exactly the reference: full
		{5000, 50}, // half left
		{2000, 80}, // default 80% alert threshold fires here
		{0, 100},   // depleted
	}
	for _, c := range cases {
		w := balanceWindowRef(c.remaining, "积分", "可用积分", xiaohuanxiongPointsRef)
		if w.Percent != c.percent {
			t.Fatalf("remaining %.0f: percent = %v, want %v", c.remaining, w.Percent, c.percent)
		}
		if w.Key != "balance" || w.Used != c.remaining || w.Total != 0 || w.ResetInSec != -1 || w.Unit != "积分" {
			t.Fatalf("window = %+v, want balance/remaining/0/-1/积分", w)
		}
	}
}

func TestParseXiaohuanxiongEntitlement(t *testing.T) {
	body := []byte(`{
		"code": 0, "message": "success",
		"data": {
			"office": {
				"pro_enable": true,
				"pro_expired_time": "2026-12-14T21:06:55.394626+08:00",
				"active_plan": {"type": "one_time_purchase", "auto_renew_status": false}
			},
			"code": {"pro_enable": false}
		}
	}`)
	now := time.Date(2026, 11, 19, 11, 0, 0, 0, time.FixedZone("CST", 8*3600))
	tier, expiresAt, expiresInSec, err := parseXiaohuanxiongEntitlement(body, now)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if tier != "升级版" || expiresAt != "2026-12-14" {
		t.Fatalf("tier/expiresAt = %q/%q, want 升级版/2026-12-14", tier, expiresAt)
	}
	if expiresInSec <= 0 || expiresInSec > 26*86400 {
		t.Fatalf("expiresInSec = %d, want ~25 days", expiresInSec)
	}
}

func TestParseXiaohuanxiongEntitlementFree(t *testing.T) {
	body := []byte(`{"code":0,"message":"success","data":{"office":{"pro_enable":false,"pro_expired_time":""}}}`)
	tier, expiresAt, expiresInSec, err := parseXiaohuanxiongEntitlement(body, time.Now())
	if err != nil || tier != "免费版" || expiresAt != "" || expiresInSec != 0 {
		t.Fatalf("got %q/%q/%d/%v, want 免费版/empty/0/nil", tier, expiresAt, expiresInSec, err)
	}
}

func TestParseXiaohuanxiongBills(t *testing.T) {
	body := []byte(`{
		"code": 0, "message": "success",
		"data": {
			"items": [
				{"bill_id": "bill_1", "points": -6, "created_at": "2026-11-19T09:54:03+08:00", "event_name": "桌面端 LLM 对话消耗"},
				{"bill_id": "bill_2", "points": -3, "created_at": "2026-11-19T09:51:27+08:00", "event_name": "桌面端 LLM 对话消耗"}
			],
			"has_more": true, "next_cursor": "eyJvd25lcl90eXBlIjoidXNlcnMifQ"
		}
	}`)
	items, hasMore, next, err := parseXiaohuanxiongBills(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(items) != 2 || items[0].Points != -6 || !hasMore || next == "" {
		t.Fatalf("items/hasMore/next = %+v/%v/%q", items, hasMore, next)
	}
}

func TestSumXiaohuanxiongTodayConsume(t *testing.T) {
	now := time.Date(2026, 11, 19, 11, 0, 0, 0, time.FixedZone("CST", 8*3600))
	items := []xiaohuanxiongBill{
		{Points: -6, CreatedAt: "2026-11-19T09:54:03+08:00"},
		{Points: -3, CreatedAt: "2026-11-19T09:51:27+08:00"},
		{Points: -21, CreatedAt: "2026-11-19T00:10:00+08:00"},
		{Points: 500, CreatedAt: "2026-11-19T00:00:01+08:00"},  // grant: ignored
		{Points: -100, CreatedAt: "2026-11-18T23:59:59+08:00"}, // yesterday: stops pagination
		{Points: -999, CreatedAt: "not-a-time"},                // unparseable: skipped
	}
	sum, reachedOlder := sumXiaohuanxiongTodayConsume(items, now)
	if sum != 30 {
		t.Fatalf("sum = %v, want 30 (6+3+21, grant and yesterday excluded)", sum)
	}
	if !reachedOlder {
		t.Fatal("reachedOlder = false, want true (yesterday entry present)")
	}
}

func TestSumXiaohuanxiongTodayConsumeAllToday(t *testing.T) {
	now := time.Date(2026, 11, 19, 11, 0, 0, 0, time.FixedZone("CST", 8*3600))
	items := []xiaohuanxiongBill{
		{Points: -6, CreatedAt: "2026-11-19T09:54:03+08:00"},
		{Points: -3, CreatedAt: "2026-11-19T08:00:00+08:00"},
	}
	sum, reachedOlder := sumXiaohuanxiongTodayConsume(items, now)
	if sum != 9 || reachedOlder {
		t.Fatalf("sum/reachedOlder = %v/%v, want 9/false (keep paginating)", sum, reachedOlder)
	}
}

func TestXiaohuanxiongTokenNormalization(t *testing.T) {
	cases := map[string]string{
		"eyJabc":          "eyJabc",
		"  eyJabc  ":      "eyJabc",
		"Bearer eyJabc":   "eyJabc",
		"bearer  eyJabc ": "eyJabc",
		"":                "",
	}
	for in, want := range cases {
		if got := xiaohuanxiongToken(in); got != want {
			t.Fatalf("token(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestXiaohuanxiongPlanName(t *testing.T) {
	cases := []struct{ owner, tier, want string }{
		{"users", "升级版", "个人升级版"},
		{"users", "免费版", "个人免费版"},
		{"", "升级版", "升级版"},
		{"orgs", "升级版", "企业升级版"},
	}
	for _, c := range cases {
		if got := xiaohuanxiongPlanName(c.owner, c.tier); got != c.want {
			t.Fatalf("planName(%q,%q) = %q, want %q", c.owner, c.tier, got, c.want)
		}
	}
}
